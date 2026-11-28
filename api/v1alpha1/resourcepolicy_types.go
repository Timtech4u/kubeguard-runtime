package v1alpha1

import "time"

const (
	Group   = "policy.timtech4u.dev"
	Version = "v1alpha1"
	Kind    = "ResourcePolicy"
)

// ResourcePolicy defines persistent resource overrides and guardrails that
// survive user kubectl apply or GitOps reconciliation loops.
type ResourcePolicy struct {
	APIVersion string               `json:"apiVersion"`
	Kind       string               `json:"kind"`
	Metadata   ObjectMeta           `json:"metadata"`
	Spec       ResourcePolicySpec   `json:"spec"`
	Status     ResourcePolicyStatus `json:"status,omitempty"`
}

type ObjectMeta struct {
	Name        string            `json:"name"`
	Namespace   string            `json:"namespace,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type ResourcePolicySpec struct {
	// TargetNamespace restricts enforcement to a specific namespace ("*" for all).
	TargetNamespace string `json:"targetNamespace"`
	// MatchLabels selects Deployments/Pods whose metadata.labels contain all pairs.
	MatchLabels map[string]string `json:"matchLabels,omitempty"`
	// MinReplicas enforces a floor on spec.replicas if non-nil.
	MinReplicas *int32 `json:"minReplicas,omitempty"`
	// ContainerOverrides applies persistent resource overrides keyed by container name ("*" matches all).
	ContainerOverrides map[string]ContainerResourceOverride `json:"containerOverrides,omitempty"`
	// MandatoryLabels are injected into both Deployment and PodTemplate metadata.labels.
	MandatoryLabels map[string]string `json:"mandatoryLabels,omitempty"`
}

type ContainerResourceOverride struct {
	Requests ResourceList `json:"requests,omitempty"`
	Limits   ResourceList `json:"limits,omitempty"`
}

type ResourceList struct {
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
}

type ResourcePolicyStatus struct {
	EnforcedWorkloads int       `json:"enforcedWorkloads"`
	LastReconciledAt  time.Time `json:"lastReconciledAt,omitempty"`
}

// Matches returns true when the policy applies to the given namespace and labels.
func (p *ResourcePolicy) Matches(namespace string, labels map[string]string) bool {
	if p.Spec.TargetNamespace != "" && p.Spec.TargetNamespace != "*" && p.Spec.TargetNamespace != namespace {
		return false
	}
	for k, v := range p.Spec.MatchLabels {
		if labels[k] != v {
			return false
		}
	}
	return true
}
