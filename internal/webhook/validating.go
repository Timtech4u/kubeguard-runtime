package webhook

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
)

// SecurityContext captures the security fields validated at admission time.
type SecurityContext struct {
	Privileged *bool `json:"privileged,omitempty"`
}

type validatingContainer struct {
	Name            string           `json:"name"`
	Image           string           `json:"image"`
	SecurityContext *SecurityContext `json:"securityContext,omitempty"`
}

type validatingDeployment struct {
	Metadata struct {
		Name      string            `json:"name"`
		Namespace string            `json:"namespace"`
		Labels    map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Template struct {
			Spec struct {
				Containers     []validatingContainer `json:"containers"`
				InitContainers []validatingContainer `json:"initContainers,omitempty"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

// ValidatingHandler enforces hard security and supply-chain guardrails at admission time:
// 1. Denies privileged containers (securityContext.privileged: true) everywhere.
// 2. Denies unpinned images (missing tag or :latest) in production or policy-matched workloads.
type ValidatingHandler struct {
	Store                  *PolicyStore
	ValidationsTotal       atomic.Uint64
	ValidationDenialsTotal atomic.Uint64
}

func NewValidatingHandler(store *PolicyStore) *ValidatingHandler {
	return &ValidatingHandler{Store: store}
}

func (h *ValidatingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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

	h.ValidationsTotal.Add(1)
	resp := h.handleValidation(review.Request)
	if !resp.Allowed {
		h.ValidationDenialsTotal.Add(1)
	}

	out := AdmissionReview{
		APIVersion: "admission.k8s.io/v1",
		Kind:       "AdmissionReview",
		Response:   resp,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (h *ValidatingHandler) handleValidation(req *AdmissionRequest) *AdmissionResponse {
	resp := &AdmissionResponse{UID: req.UID, Allowed: true}
	if req.Kind.Kind != "Deployment" {
		return resp
	}

	var deploy validatingDeployment
	if err := json.Unmarshal(req.Object, &deploy); err != nil {
		resp.Allowed = false
		resp.Result = &Status{Code: http.StatusBadRequest, Message: fmt.Sprintf("unable to decode Deployment: %v", err)}
		return resp
	}

	ns := req.Namespace
	if ns == "" {
		ns = deploy.Metadata.Namespace
	}

	enforcePinned := ns == "production" || ns == "prod"
	if !enforcePinned && h.Store != nil {
		for _, pol := range h.Store.List() {
			if pol.Matches(ns, deploy.Metadata.Labels) {
				enforcePinned = true
				break
			}
		}
	}

	all := make([]validatingContainer, 0, len(deploy.Spec.Template.Spec.Containers)+len(deploy.Spec.Template.Spec.InitContainers))
	all = append(all, deploy.Spec.Template.Spec.InitContainers...)
	all = append(all, deploy.Spec.Template.Spec.Containers...)

	for _, c := range all {
		if c.SecurityContext != nil && c.SecurityContext.Privileged != nil && *c.SecurityContext.Privileged {
			resp.Allowed = false
			resp.Result = &Status{
				Code:    http.StatusForbidden,
				Message: fmt.Sprintf("kubeguard policy denies privileged container %q in %s/%s", c.Name, ns, deploy.Metadata.Name),
			}
			return resp
		}
		if enforcePinned && isUnpinnedImage(c.Image) {
			resp.Allowed = false
			resp.Result = &Status{
				Code:    http.StatusForbidden,
				Message: fmt.Sprintf("kubeguard policy requires a pinned image tag or digest for container %q (refusing %q)", c.Name, c.Image),
			}
			return resp
		}
	}
	return resp
}

func isUnpinnedImage(img string) bool {
	img = strings.TrimSpace(img)
	if img == "" {
		return true
	}
	// Digest-pinned images (@sha256:...) are always pinned.
	if strings.Contains(img, "@sha256:") {
		return false
	}
	// Find tag separator after the last slash (so registry ports like localhost:5000/app don't fool us).
	lastSlash := strings.LastIndex(img, "/")
	tagPart := img[lastSlash+1:]
	colon := strings.LastIndex(tagPart, ":")
	if colon == -1 {
		return true
	}
	tag := tagPart[colon+1:]
	return tag == "" || tag == "latest"
}
