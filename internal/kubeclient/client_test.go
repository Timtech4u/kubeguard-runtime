package kubeclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Timtech4u/kubeguard-runtime/api/v1alpha1"
)

func TestClientListAndStatusPatch(t *testing.T) {
	var patchedStatus map[string]any
	var patchedCT string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sa-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/apis/policy.timtech4u.dev/v1alpha1/resourcepolicies":
			_, _ = w.Write([]byte(`{"items":[{"apiVersion":"policy.timtech4u.dev/v1alpha1","kind":"ResourcePolicy","metadata":{"name":"p1","namespace":"production"},"spec":{"targetNamespace":"production"}}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/deployments":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"checkout-api","namespace":"production"},"spec":{"replicas":1,"template":{"spec":{"containers":[{"name":"app","image":"nginx:1.27"}]}}}}]}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/apis/policy.timtech4u.dev/v1alpha1/namespaces/production/resourcepolicies/p1/status":
			patchedCT = r.Header.Get("Content-Type")
			_ = json.NewDecoder(r.Body).Decode(&patchedStatus)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &Client{
		BaseURL:     srv.URL,
		BearerToken: "sa-token",
		HTTPClient:  srv.Client(),
	}

	pols, err := c.ListResourcePolicies(context.Background())
	if err != nil || len(pols) != 1 || pols[0].Metadata.Name != "p1" {
		t.Fatalf("ListResourcePolicies = (%v, %v), want 1 policy p1", pols, err)
	}

	deps, err := c.ListDeployments(context.Background())
	if err != nil || len(deps) != 1 || deps[0].Metadata.Name != "checkout-api" {
		t.Fatalf("ListDeployments = (%v, %v), want 1 deployment checkout-api", deps, err)
	}

	err = c.PatchResourcePolicyStatus(context.Background(), "production", "p1", v1alpha1.ResourcePolicyStatus{
		EnforcedWorkloads: 1,
		LastReconciledAt:  time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("PatchResourcePolicyStatus error: %v", err)
	}
	if patchedCT != "application/merge-patch+json" {
		t.Fatalf("Content-Type = %q, want application/merge-patch+json", patchedCT)
	}
	st := patchedStatus["status"].(map[string]any)
	if st["enforcedWorkloads"] != float64(1) {
		t.Fatalf("enforcedWorkloads = %v, want 1", st["enforcedWorkloads"])
	}
}
