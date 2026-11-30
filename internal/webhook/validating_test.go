package webhook_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Timtech4u/kubeguard-runtime/internal/webhook"
)

func sendValidationReview(t *testing.T, handler *webhook.ValidatingHandler, namespace string, deployJSON string) *webhook.AdmissionResponse {
	t.Helper()
	review := webhook.AdmissionReview{
		APIVersion: "admission.k8s.io/v1",
		Kind:       "AdmissionReview",
		Request: &webhook.AdmissionRequest{
			UID:       "val-001",
			Kind:      webhook.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
			Namespace: namespace,
			Name:      "test-app",
			Operation: "CREATE",
			Object:    json.RawMessage(deployJSON),
		},
	}
	body, _ := json.Marshal(review)
	req := httptest.NewRequest(http.MethodPost, "/validate", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var out webhook.AdmissionReview
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return out.Response
}

func TestValidatingWebhookSecurityAndImageGuardrails(t *testing.T) {
	handler := webhook.NewValidatingHandler(webhook.NewPolicyStore(samplePolicy()))

	// 1. Deny privileged container
	privResp := sendValidationReview(t, handler, "production", `{
		"metadata":{"name":"bad-priv","namespace":"production"},
		"spec":{"template":{"spec":{"containers":[{"name":"app","image":"nginx:1.27-alpine","securityContext":{"privileged":true}}]}}}
	}`)
	if privResp.Allowed || !strings.Contains(privResp.Result.Message, "denies privileged") {
		t.Fatalf("expected privileged denial, got allowed=%v msg=%v", privResp.Allowed, privResp.Result)
	}

	// 2. Deny :latest image in production
	latestResp := sendValidationReview(t, handler, "production", `{
		"metadata":{"name":"bad-latest","namespace":"production"},
		"spec":{"template":{"spec":{"containers":[{"name":"app","image":"nginx:latest"}]}}}
	}`)
	if latestResp.Allowed || !strings.Contains(latestResp.Result.Message, "pinned image tag") {
		t.Fatalf("expected :latest denial, got allowed=%v msg=%v", latestResp.Allowed, latestResp.Result)
	}

	// 3. Deny untagged image with registry port
	untaggedResp := sendValidationReview(t, handler, "production", `{
		"metadata":{"name":"bad-untagged","namespace":"production"},
		"spec":{"template":{"spec":{"containers":[{"name":"app","image":"registry.internal:5000/checkout"}]}}}
	}`)
	if untaggedResp.Allowed {
		t.Fatalf("expected untagged image denial")
	}

	// 4. Allow pinned non-privileged image
	okResp := sendValidationReview(t, handler, "production", `{
		"metadata":{"name":"good-app","namespace":"production"},
		"spec":{"template":{"spec":{"containers":[{"name":"app","image":"nginx:1.27.3-alpine"}]}}}
	}`)
	if !okResp.Allowed {
		t.Fatalf("expected pinned non-privileged container to be allowed, got %v", okResp.Result)
	}

	if handler.ValidationsTotal.Load() != 4 || handler.ValidationDenialsTotal.Load() != 3 {
		t.Fatalf("unexpected counters: total=%d denials=%d", handler.ValidationsTotal.Load(), handler.ValidationDenialsTotal.Load())
	}
}
