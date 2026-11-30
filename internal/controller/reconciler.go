package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync/atomic"

	"github.com/Timtech4u/kubeguard-runtime/api/v1alpha1"
	"github.com/Timtech4u/kubeguard-runtime/internal/quantity"
	"github.com/Timtech4u/kubeguard-runtime/internal/webhook"
)

const (
	// FieldManager claims exclusive Server-Side Apply ownership of policy-enforced fields
	// without taking ownership of user-managed fields (images, env vars, annotations).
	FieldManager = "kubeguard-controller"
)

// ApplyPatchClient applies minimal Server-Side Apply patches to Kubernetes Deployments.
type ApplyPatchClient struct {
	BaseURL     string
	BearerToken string
	HTTPClient  *http.Client
}

// Reconciler enforces ResourcePolicy overrides via Server-Side Apply so that drift
// introduced outside admission (e.g., manual edits, outdated controllers, or skipped webhooks)
// is automatically reconciled while preserving unrelated Deployment fields.
type Reconciler struct {
	Client               *ApplyPatchClient
	ReconciliationsTotal atomic.Uint64
	DriftCorrections     atomic.Uint64
}

// BuildSSAPayload constructs a strictly scoped Server-Side Apply configuration
// containing ONLY the fields owned by kubeguard-controller.
func BuildSSAPayload(deploy *webhook.Deployment, pol *v1alpha1.ResourcePolicy) (map[string]any, bool) {
	if !pol.Matches(deploy.Metadata.Namespace, deploy.Metadata.Labels) {
		return nil, false
	}

	changed := false
	spec := map[string]any{}

	if pol.Spec.MinReplicas != nil {
		cur := int32(1)
		if deploy.Spec.Replicas != nil {
			cur = *deploy.Spec.Replicas
		}
		if cur < *pol.Spec.MinReplicas {
			spec["replicas"] = *pol.Spec.MinReplicas
			changed = true
		}
	}

	var containerPatches []map[string]any
	for _, c := range deploy.Spec.Template.Spec.Containers {
		override, ok := pol.Spec.ContainerOverrides[c.Name]
		if !ok {
			override, ok = pol.Spec.ContainerOverrides["*"]
		}
		if !ok {
			continue
		}

		res := map[string]any{}
		reqs := map[string]string{}
		lims := map[string]string{}

		if override.Requests.CPU != "" && !quantity.Equal(c.Resources.Requests["cpu"], override.Requests.CPU) {
			reqs["cpu"] = override.Requests.CPU
		}
		if override.Requests.Memory != "" && !quantity.Equal(c.Resources.Requests["memory"], override.Requests.Memory) {
			reqs["memory"] = override.Requests.Memory
		}
		if override.Limits.CPU != "" && !quantity.Equal(c.Resources.Limits["cpu"], override.Limits.CPU) {
			lims["cpu"] = override.Limits.CPU
		}
		if override.Limits.Memory != "" && !quantity.Equal(c.Resources.Limits["memory"], override.Limits.Memory) {
			lims["memory"] = override.Limits.Memory
		}

		if len(reqs) > 0 {
			res["requests"] = reqs
		}
		if len(lims) > 0 {
			res["limits"] = lims
		}
		if len(res) > 0 {
			containerPatches = append(containerPatches, map[string]any{
				"name":      c.Name,
				"resources": res,
			})
			changed = true
		}
	}

	meta := map[string]any{
		"name":      deploy.Metadata.Name,
		"namespace": deploy.Metadata.Namespace,
	}

	tpl := map[string]any{}
	if len(pol.Spec.MandatoryLabels) > 0 {
		deployLbls := map[string]string{}
		tplLbls := map[string]string{}
		for k, v := range pol.Spec.MandatoryLabels {
			if deploy.Metadata.Labels[k] != v {
				deployLbls[k] = v
				changed = true
			}
			if deploy.Spec.Template.Metadata.Labels[k] != v {
				tplLbls[k] = v
				changed = true
			}
		}
		if len(deployLbls) > 0 {
			meta["labels"] = deployLbls
		}
		if len(tplLbls) > 0 {
			tpl["metadata"] = map[string]any{"labels": tplLbls}
		}
	}

	if len(containerPatches) > 0 {
		tpl["spec"] = map[string]any{"containers": containerPatches}
	}
	if len(tpl) > 0 {
		spec["template"] = tpl
	}

	if !changed {
		return nil, false
	}

	payload := map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   meta,
		"spec":       spec,
	}
	return payload, true
}

// ReconcileDeployment checks a Deployment against a ResourcePolicy and issues a
// forced Server-Side Apply patch under kubeguard-controller only if drift is detected.
func (r *Reconciler) ReconcileDeployment(ctx context.Context, deploy *webhook.Deployment, pol *v1alpha1.ResourcePolicy) (bool, error) {
	r.ReconciliationsTotal.Add(1)
	payload, needsApply := BuildSSAPayload(deploy, pol)
	if !needsApply {
		return false, nil
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return false, fmt.Errorf("marshal SSA payload: %w", err)
	}

	endpoint := fmt.Sprintf(
		"%s/apis/apps/v1/namespaces/%s/deployments/%s?fieldManager=%s&force=true",
		r.Client.BaseURL,
		url.PathEscape(deploy.Metadata.Namespace),
		url.PathEscape(deploy.Metadata.Name),
		url.QueryEscape(FieldManager),
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("build SSA request: %w", err)
	}
	// Kubernetes Server-Side Apply requires application/apply-patch+yaml (JSON is valid YAML 1.2).
	req.Header.Set("Content-Type", "application/apply-patch+yaml")
	if r.Client.BearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+r.Client.BearerToken)
	}

	httpClient := r.Client.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("execute SSA patch: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return false, fmt.Errorf("SSA patch failed (%d): %s", resp.StatusCode, string(msg))
	}

	r.DriftCorrections.Add(1)
	return true, nil
}
