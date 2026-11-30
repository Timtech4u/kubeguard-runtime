package webhook_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Timtech4u/kubeguard-runtime/api/v1alpha1"
	"github.com/Timtech4u/kubeguard-runtime/internal/controller"
	"github.com/Timtech4u/kubeguard-runtime/internal/webhook"
)

func samplePolicy() *v1alpha1.ResourcePolicy {
	minRep := int32(3)
	return &v1alpha1.ResourcePolicy{
		APIVersion: "policy.timtech4u.dev/v1alpha1",
		Kind:       "ResourcePolicy",
		Metadata:   v1alpha1.ObjectMeta{Name: "payments-guardrails", Namespace: "prod"},
		Spec: v1alpha1.ResourcePolicySpec{
			TargetNamespace: "prod",
			MatchLabels:     map[string]string{"tier": "payments"},
			MinReplicas:     &minRep,
			MandatoryLabels: map[string]string{"policy.timtech4u.dev/managed": "true"},
			ContainerOverrides: map[string]v1alpha1.ContainerResourceOverride{
				"api": {
					Requests: v1alpha1.ResourceList{CPU: "500m", Memory: "512Mi"},
					Limits:   v1alpha1.ResourceList{CPU: "2000m", Memory: "2Gi"},
				},
			},
		},
	}
}

func TestMutatingWebhookEnforcesPersistentOverrides(t *testing.T) {
	store := webhook.NewPolicyStore(samplePolicy())
	handler := webhook.NewMutatingHandler(store)

	userReplicas := int32(1)
	deploy := webhook.Deployment{
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		Metadata: v1alpha1.ObjectMeta{
			Name:      "ledger-api",
			Namespace: "prod",
			Labels:    map[string]string{"tier": "payments", "app": "ledger"},
		},
		Spec: webhook.DeploymentSpec{
			Replicas: &userReplicas,
			Template: webhook.PodTemplateSpec{
				Metadata: v1alpha1.ObjectMeta{Labels: map[string]string{"app": "ledger"}},
				Spec: webhook.PodSpec{
					Containers: []webhook.Container{
						{
							Name:  "api",
							Image: "gcr.io/org/ledger:v1.2.3",
							Resources: webhook.ResourceRequirements{
								Requests: map[string]string{"cpu": "100m", "memory": "128Mi"},
							},
						},
					},
				},
			},
		},
	}

	rawObj, _ := json.Marshal(deploy)
	review := webhook.AdmissionReview{
		APIVersion: "admission.k8s.io/v1",
		Kind:       "AdmissionReview",
		Request: &webhook.AdmissionRequest{
			UID:       "req-001",
			Kind:      webhook.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
			Namespace: "prod",
			Name:      "ledger-api",
			Operation: "UPDATE",
			Object:    rawObj,
		},
	}

	body, _ := json.Marshal(review)
	req := httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var out webhook.AdmissionReview
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if out.Response == nil || !out.Response.Allowed {
		t.Fatalf("expected Allowed=true")
	}
	if out.Response.PatchType == nil || *out.Response.PatchType != "JSONPatch" {
		t.Fatalf("expected JSONPatch patchType")
	}

	var patches []webhook.JSONPatchOp
	if err := json.Unmarshal(out.Response.Patch, &patches); err != nil {
		t.Fatalf("unmarshal patch ops: %v", err)
	}

	seenPaths := map[string]any{}
	for _, p := range patches {
		seenPaths[p.Path] = p.Value
	}
	if seenPaths["/spec/replicas"] != float64(3) {
		t.Errorf("expected /spec/replicas=3, got %v", seenPaths["/spec/replicas"])
	}
	if seenPaths["/spec/template/spec/containers/0/resources/requests/cpu"] != "500m" {
		t.Errorf("expected cpu request 500m, got %v", seenPaths["/spec/template/spec/containers/0/resources/requests/cpu"])
	}
	if seenPaths["/spec/template/spec/containers/0/resources/limits/memory"] != "2Gi" {
		t.Errorf("expected memory limit 2Gi, got %v", seenPaths["/spec/template/spec/containers/0/resources/limits/memory"])
	}
	if seenPaths["/metadata/labels/policy.timtech4u.dev~1managed"] != "true" {
		t.Errorf("expected escaped mandatory label patch, got %v", seenPaths)
	}
	if handler.MutationsTotal.Load() != 1 {
		t.Errorf("expected MutationsTotal=1, got %d", handler.MutationsTotal.Load())
	}
}

func TestServerSideApplyReconcilerPreservesUserFields(t *testing.T) {
	var capturedMethod, capturedPath, capturedQuery, capturedCT string
	var capturedBody map[string]any

	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		capturedQuery = r.URL.RawQuery
		capturedCT = r.Header.Get("Content-Type")
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		w.WriteHeader(http.StatusOK)
	}))
	defer mockAPI.Close()

	reconciler := &controller.Reconciler{
		Client: &controller.ApplyPatchClient{
			BaseURL:     mockAPI.URL,
			BearerToken: "test-token",
			HTTPClient:  mockAPI.Client(),
		},
	}

	userReplicas := int32(1)
	driftedDeploy := &webhook.Deployment{
		Metadata: v1alpha1.ObjectMeta{
			Name:        "ledger-api",
			Namespace:   "prod",
			Labels:      map[string]string{"tier": "payments"},
			Annotations: map[string]string{"user.example.com/keep": "yes"},
		},
		Spec: webhook.DeploymentSpec{
			Replicas: &userReplicas,
			Template: webhook.PodTemplateSpec{
				Spec: webhook.PodSpec{
					Containers: []webhook.Container{
						{Name: "api", Image: "gcr.io/org/ledger:v2.0.0"},
					},
				},
			},
		},
	}

	applied, err := reconciler.ReconcileDeployment(context.Background(), driftedDeploy, samplePolicy())
	if err != nil {
		t.Fatalf("ReconcileDeployment error: %v", err)
	}
	if !applied {
		t.Fatalf("expected drift correction to apply SSA patch")
	}
	if capturedMethod != http.MethodPatch {
		t.Errorf("expected PATCH, got %s", capturedMethod)
	}
	if capturedPath != "/apis/apps/v1/namespaces/prod/deployments/ledger-api" {
		t.Errorf("unexpected path: %s", capturedPath)
	}
	if capturedQuery != "fieldManager=kubeguard-controller&force=true" {
		t.Errorf("unexpected SSA query: %s", capturedQuery)
	}
	if capturedCT != "application/apply-patch+yaml" {
		t.Errorf("unexpected Content-Type: %s", capturedCT)
	}

	// Ensure user-owned fields (annotations, image) are NOT present in the SSA payload.
	meta := capturedBody["metadata"].(map[string]any)
	if _, hasAnn := meta["annotations"]; hasAnn {
		t.Errorf("SSA payload must not claim user annotations")
	}
	spec := capturedBody["spec"].(map[string]any)
	tpl := spec["template"].(map[string]any)
	containers := tpl["spec"].(map[string]any)["containers"].([]any)
	c0 := containers[0].(map[string]any)
	if _, hasImg := c0["image"]; hasImg {
		t.Errorf("SSA payload must not claim user container image")
	}
}
