package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Timtech4u/kubeguard-runtime/api/v1alpha1"
	"github.com/Timtech4u/kubeguard-runtime/internal/webhook"
)

func int32Ptr(v int32) *int32 { return &v }

func TestBuildSSAPayloadNoOpWhenCompliant(t *testing.T) {
	pol := &v1alpha1.ResourcePolicy{
		Spec: v1alpha1.ResourcePolicySpec{
			TargetNamespace: "prod",
			MatchLabels:     map[string]string{"app": "billing"},
			MinReplicas:     int32Ptr(3),
			MandatoryLabels: map[string]string{"cost-center": "infra"},
			ContainerOverrides: map[string]v1alpha1.ContainerResourceOverride{
				"api": {
					Requests: v1alpha1.ResourceList{CPU: "500m", Memory: "512Mi"},
					Limits:   v1alpha1.ResourceList{CPU: "1", Memory: "1Gi"},
				},
			},
		},
	}

	deploy := &webhook.Deployment{
		Metadata: v1alpha1.ObjectMeta{
			Name:      "billing-api",
			Namespace: "prod",
			Labels:    map[string]string{"app": "billing", "cost-center": "infra"},
		},
		Spec: webhook.DeploymentSpec{
			Replicas: int32Ptr(4),
			Template: webhook.PodTemplateSpec{
				Metadata: v1alpha1.ObjectMeta{
					Labels: map[string]string{"app": "billing", "cost-center": "infra"},
				},
				Spec: webhook.PodSpec{
					Containers: []webhook.Container{
						{
							Name: "api",
							Resources: webhook.ResourceRequirements{
								Requests: map[string]string{"cpu": "500m", "memory": "512Mi"},
								Limits:   map[string]string{"cpu": "1", "memory": "1Gi"},
							},
						},
					},
				},
			},
		},
	}

	payload, changed := BuildSSAPayload(deploy, pol)
	if changed || payload != nil {
		t.Fatalf("expected no SSA drift payload for compliant Deployment, got changed=%v payload=%v", changed, payload)
	}
}

func TestReconcileDeploymentAppliesForcedSSAAndHandlesErrors(t *testing.T) {
	var receivedCT, receivedFM, receivedForce, receivedAuth string
	var receivedBody map[string]any
	statusCode := http.StatusOK

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedCT = r.Header.Get("Content-Type")
		receivedAuth = r.Header.Get("Authorization")
		receivedFM = r.URL.Query().Get("fieldManager")
		receivedForce = r.URL.Query().Get("force")
		_ = json.NewDecoder(r.Body).Decode(&receivedBody)
		w.WriteHeader(statusCode)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	rec := &Reconciler{
		Client: &ApplyPatchClient{
			BaseURL:     srv.URL,
			BearerToken: "test-token",
			HTTPClient:  srv.Client(),
		},
	}

	pol := &v1alpha1.ResourcePolicy{
		Spec: v1alpha1.ResourcePolicySpec{
			TargetNamespace: "prod",
			MinReplicas:     int32Ptr(3),
			ContainerOverrides: map[string]v1alpha1.ContainerResourceOverride{
				"*": {
					Requests: v1alpha1.ResourceList{CPU: "250m", Memory: "256Mi"},
				},
			},
		},
	}

	deploy := &webhook.Deployment{
		Metadata: v1alpha1.ObjectMeta{
			Name:        "payments",
			Namespace:   "prod",
			Annotations: map[string]string{"user/release": "v2.4.1"},
		},
		Spec: webhook.DeploymentSpec{
			Replicas: int32Ptr(1),
			Template: webhook.PodTemplateSpec{
				Spec: webhook.PodSpec{
					Containers: []webhook.Container{
						{Name: "worker", Image: "ghcr.io/org/worker:v2.4.1"},
					},
				},
			},
		},
	}

	applied, err := rec.ReconcileDeployment(context.Background(), deploy, pol)
	if err != nil {
		t.Fatalf("ReconcileDeployment unexpected error: %v", err)
	}
	if !applied {
		t.Fatalf("expected drift correction to be applied")
	}
	if receivedCT != "application/apply-patch+yaml" {
		t.Fatalf("Content-Type = %q, want application/apply-patch+yaml", receivedCT)
	}
	if receivedFM != FieldManager || receivedForce != "true" {
		t.Fatalf("fieldManager=%q force=%q, want %q and true", receivedFM, receivedForce, FieldManager)
	}
	if receivedAuth != "Bearer test-token" {
		t.Fatalf("Authorization = %q, want Bearer test-token", receivedAuth)
	}
	meta := receivedBody["metadata"].(map[string]any)
	if _, hasAnn := meta["annotations"]; hasAnn {
		t.Fatalf("SSA payload must NOT claim ownership of user annotations: %v", meta)
	}
	if rec.ReconciliationsTotal.Load() != 1 || rec.DriftCorrections.Load() != 1 {
		t.Fatalf("unexpected counters: total=%d corrections=%d", rec.ReconciliationsTotal.Load(), rec.DriftCorrections.Load())
	}

	statusCode = http.StatusConflict
	applied, err = rec.ReconcileDeployment(context.Background(), deploy, pol)
	if err == nil || applied {
		t.Fatalf("expected error on 409 response, got applied=%v err=%v", applied, err)
	}
}
