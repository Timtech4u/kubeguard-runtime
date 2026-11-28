package v1alpha1

import "testing"

func TestResourcePolicyMatches(t *testing.T) {
	tests := []struct {
		name      string
		policy    ResourcePolicy
		namespace string
		labels    map[string]string
		want      bool
	}{
		{
			name: "wildcard namespace and matching labels",
			policy: ResourcePolicy{
				Spec: ResourcePolicySpec{
					TargetNamespace: "*",
					MatchLabels:     map[string]string{"tier": "payments", "env": "prod"},
				},
			},
			namespace: "checkout",
			labels:    map[string]string{"tier": "payments", "env": "prod", "app": "api"},
			want:      true,
		},
		{
			name: "exact namespace mismatch",
			policy: ResourcePolicy{
				Spec: ResourcePolicySpec{
					TargetNamespace: "production",
					MatchLabels:     map[string]string{"tier": "payments"},
				},
			},
			namespace: "staging",
			labels:    map[string]string{"tier": "payments"},
			want:      false,
		},
		{
			name: "missing required label",
			policy: ResourcePolicy{
				Spec: ResourcePolicySpec{
					TargetNamespace: "production",
					MatchLabels:     map[string]string{"tier": "payments", "owner": "platform"},
				},
			},
			namespace: "production",
			labels:    map[string]string{"tier": "payments"},
			want:      false,
		},
		{
			name: "empty target namespace matches any namespace with empty labels",
			policy: ResourcePolicy{
				Spec: ResourcePolicySpec{},
			},
			namespace: "default",
			labels:    nil,
			want:      true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.policy.Matches(tc.namespace, tc.labels); got != tc.want {
				t.Fatalf("Matches(%q, %v) = %v, want %v", tc.namespace, tc.labels, got, tc.want)
			}
		})
	}
}
