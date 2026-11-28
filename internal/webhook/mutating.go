package webhook

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Timtech4u/kubeguard-runtime/api/v1alpha1"
)

// AdmissionReview mirrors admission.k8s.io/v1 AdmissionReview.
type AdmissionReview struct {
	APIVersion string             `json:"apiVersion"`
	Kind       string             `json:"kind"`
	Request    *AdmissionRequest  `json:"request,omitempty"`
	Response   *AdmissionResponse `json:"response,omitempty"`
}

type AdmissionRequest struct {
	UID       string          `json:"uid"`
	Kind      GroupVersionKind `json:"kind"`
	Namespace string          `json:"namespace"`
	Name      string          `json:"name"`
	Operation string          `json:"operation"`
	Object    json.RawMessage `json:"object"`
}

type GroupVersionKind struct {
	Group   string `json:"group"`
	Version string `json:"version"`
	Kind    string `json:"kind"`
}

type AdmissionResponse struct {
	UID       string  `json:"uid"`
	Allowed   bool    `json:"allowed"`
	PatchType *string `json:"patchType,omitempty"`
	Patch     []byte  `json:"patch,omitempty"`
	Result    *Status `json:"status,omitempty"`
}

type Status struct {
	Code    int    `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// JSONPatchOp represents an RFC 6902 JSON Patch operation.
type JSONPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// Minimal Kubernetes Deployment schema needed for resource & label mutations.
type Deployment struct {
	APIVersion string              `json:"apiVersion,omitempty"`
	Kind       string              `json:"kind,omitempty"`
	Metadata   v1alpha1.ObjectMeta `json:"metadata"`
	Spec       DeploymentSpec      `json:"spec"`
}

type DeploymentSpec struct {
	Replicas *int32          `json:"replicas,omitempty"`
	Template PodTemplateSpec `json:"template"`
}

type PodTemplateSpec struct {
	Metadata v1alpha1.ObjectMeta `json:"metadata,omitempty"`
	Spec     PodSpec             `json:"spec"`
}

type PodSpec struct {
	Containers []Container `json:"containers"`
}

type Container struct {
	Name      string               `json:"name"`
	Image     string               `json:"image,omitempty"`
	Resources ResourceRequirements `json:"resources,omitempty"`
}

type ResourceRequirements struct {
	Requests map[string]string `json:"requests,omitempty"`
	Limits   map[string]string `json:"limits,omitempty"`
}

// PolicyStore holds active ResourcePolicies in memory (synced from CRD watch in-cluster).
type PolicyStore struct {
	mu       sync.RWMutex
	policies []*v1alpha1.ResourcePolicy
}

func NewPolicyStore(initial ...*v1alpha1.ResourcePolicy) *PolicyStore {
	cp := make([]*v1alpha1.ResourcePolicy, len(initial))
	copy(cp, initial)
	return &PolicyStore{policies: cp}
}

func (s *PolicyStore) List() []*v1alpha1.ResourcePolicy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*v1alpha1.ResourcePolicy, len(s.policies))
	copy(out, s.policies)
	return out
}

func (s *PolicyStore) Upsert(p *v1alpha1.ResourcePolicy) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, cur := range s.policies {
		if cur.Metadata.Namespace == p.Metadata.Namespace && cur.Metadata.Name == p.Metadata.Name {
			s.policies[i] = p
			return
		}
	}
	s.policies = append(s.policies, p)
}

// MutatingHandler intercepts Kubernetes Deployment admission requests and injects
// persistent overrides via RFC 6902 JSONPatch.
type MutatingHandler struct {
	Store           *PolicyStore
	AdmissionsTotal atomic.Uint64
	MutationsTotal  atomic.Uint64
}

func NewMutatingHandler(store *PolicyStore) *MutatingHandler {
	return &MutatingHandler{Store: store}
}

func (h *MutatingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		http.Error(w, "failed reading body", http.StatusBadRequest)
		return
	}

	var review AdmissionReview
	if err := json.Unmarshal(body, &review); err != nil || review.Request == nil {
		http.Error(w, "invalid AdmissionReview payload", http.StatusBadRequest)
		return
	}

	h.AdmissionsTotal.Add(1)
	resp := h.handleAdmission(review.Request)
	out := AdmissionReview{
		APIVersion: "admission.k8s.io/v1",
		Kind:       "AdmissionReview",
		Response:   resp,
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (h *MutatingHandler) handleAdmission(req *AdmissionRequest) *AdmissionResponse {
	resp := &AdmissionResponse{UID: req.UID, Allowed: true}
	if req.Kind.Kind != "Deployment" {
		return resp
	}

	var deploy Deployment
	if err := json.Unmarshal(req.Object, &deploy); err != nil {
		resp.Allowed = false
		resp.Result = &Status{Code: http.StatusBadRequest, Message: fmt.Sprintf("unable to decode Deployment: %v", err)}
		return resp
	}

	ns := req.Namespace
	if ns == "" {
		ns = deploy.Metadata.Namespace
	}

	patches := BuildDeploymentPatches(&deploy, ns, h.Store.List())
	if len(patches) == 0 {
		return resp
	}

	patchBytes, err := json.Marshal(patches)
	if err != nil {
		resp.Allowed = false
		resp.Result = &Status{Code: http.StatusInternalServerError, Message: fmt.Sprintf("marshal patch: %v", err)}
		return resp
	}

	pt := "JSONPatch"
	resp.PatchType = &pt
	resp.Patch = patchBytes
	h.MutationsTotal.Add(1)
	return resp
}

// BuildDeploymentPatches calculates minimal RFC 6902 JSONPatch operations for all matching ResourcePolicies.
func BuildDeploymentPatches(deploy *Deployment, namespace string, policies []*v1alpha1.ResourcePolicy) []JSONPatchOp {
	var ops []JSONPatchOp
	labelsCreated := deploy.Metadata.Labels != nil
	tplLabelsCreated := deploy.Spec.Template.Metadata.Labels != nil

	for _, pol := range policies {
		if !pol.Matches(namespace, deploy.Metadata.Labels) {
			continue
		}

		// 1. Enforce minimum replica floor.
		if pol.Spec.MinReplicas != nil {
			cur := int32(1)
			if deploy.Spec.Replicas != nil {
				cur = *deploy.Spec.Replicas
			}
			if cur < *pol.Spec.MinReplicas {
				op := "replace"
				if deploy.Spec.Replicas == nil {
					op = "add"
				}
				ops = append(ops, JSONPatchOp{
					Op:    op,
					Path:  "/spec/replicas",
					Value: *pol.Spec.MinReplicas,
				})
			}
		}

		// 2. Enforce mandatory labels without clobbering existing user labels.
		if len(pol.Spec.MandatoryLabels) > 0 {
			if !labelsCreated {
				ops = append(ops, JSONPatchOp{Op: "add", Path: "/metadata/labels", Value: map[string]string{}})
				labelsCreated = true
			}
			if !tplLabelsCreated {
				ops = append(ops, JSONPatchOp{Op: "add", Path: "/spec/template/metadata/labels", Value: map[string]string{}})
				tplLabelsCreated = true
			}
			for k, v := range pol.Spec.MandatoryLabels {
				esc := escapeJSONPointer(k)
				if deploy.Metadata.Labels[k] != v {
					ops = append(ops, JSONPatchOp{Op: "add", Path: "/metadata/labels/" + esc, Value: v})
				}
				if deploy.Spec.Template.Metadata.Labels[k] != v {
					ops = append(ops, JSONPatchOp{Op: "add", Path: "/spec/template/metadata/labels/" + esc, Value: v})
				}
			}
		}

		// 3. Enforce container CPU/memory requests & limits overrides.
		for idx, c := range deploy.Spec.Template.Spec.Containers {
			override, ok := pol.Spec.ContainerOverrides[c.Name]
			if !ok {
				override, ok = pol.Spec.ContainerOverrides["*"]
			}
			if !ok {
				continue
			}

			base := fmt.Sprintf("/spec/template/spec/containers/%d/resources", idx)
			if c.Resources.Requests == nil && c.Resources.Limits == nil {
				ops = append(ops, JSONPatchOp{Op: "add", Path: base, Value: map[string]any{}})
			}
			if override.Requests.CPU != "" || override.Requests.Memory != "" {
				if c.Resources.Requests == nil {
					ops = append(ops, JSONPatchOp{Op: "add", Path: base + "/requests", Value: map[string]string{}})
				}
				if override.Requests.CPU != "" && c.Resources.Requests["cpu"] != override.Requests.CPU {
					ops = append(ops, JSONPatchOp{Op: "add", Path: base + "/requests/cpu", Value: override.Requests.CPU})
				}
				if override.Requests.Memory != "" && c.Resources.Requests["memory"] != override.Requests.Memory {
					ops = append(ops, JSONPatchOp{Op: "add", Path: base + "/requests/memory", Value: override.Requests.Memory})
				}
			}
			if override.Limits.CPU != "" || override.Limits.Memory != "" {
				if c.Resources.Limits == nil {
					ops = append(ops, JSONPatchOp{Op: "add", Path: base + "/limits", Value: map[string]string{}})
				}
				if override.Limits.CPU != "" && c.Resources.Limits["cpu"] != override.Limits.CPU {
					ops = append(ops, JSONPatchOp{Op: "add", Path: base + "/limits/cpu", Value: override.Limits.CPU})
				}
				if override.Limits.Memory != "" && c.Resources.Limits["memory"] != override.Limits.Memory {
					ops = append(ops, JSONPatchOp{Op: "add", Path: base + "/limits/memory", Value: override.Limits.Memory})
				}
			}
		}
	}
	return ops
}

func escapeJSONPointer(token string) string {
	token = strings.ReplaceAll(token, "~", "~0")
	return strings.ReplaceAll(token, "/", "~1")
}
