package quantity

import "testing"

func TestEqual(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"1000m", "1", true},
		{"500m", "0.5", true},
		{"2000m", "2", true},
		{"1024Mi", "1Gi", true},
		{"512Mi", "512Mi", true},
		{"500m", "1", false},
		{"512Mi", "1Gi", false},
		{"", "100m", false},
		{"invalid", "invalid", true},
		{"invalid", "100m", false},
	}
	for _, tc := range tests {
		if got := Equal(tc.a, tc.b); got != tc.want {
			t.Errorf("Equal(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
