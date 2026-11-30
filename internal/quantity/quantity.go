package quantity

import (
	"math"
	"strconv"
	"strings"
)

// Equal compares two Kubernetes resource quantity strings (e.g. "1000m" == "1",
// "500m" == "0.5", "1024Mi" == "1Gi") to prevent infinite Server-Side Apply
// reconciliation loops after API-server canonicalization.
func Equal(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == b {
		return true
	}
	va, okA := parseQuantity(a)
	vb, okB := parseQuantity(b)
	if !okA || !okB {
		return false
	}
	return math.Abs(va-vb) <= 1e-9*math.Max(1, math.Max(math.Abs(va), math.Abs(vb)))
}

var suffixes = []struct {
	suffix string
	mult   float64
}{
	{"Ki", 1024},
	{"Mi", 1024 * 1024},
	{"Gi", 1024 * 1024 * 1024},
	{"Ti", 1024 * 1024 * 1024 * 1024},
	{"Pi", 1024 * 1024 * 1024 * 1024 * 1024},
	{"m", 1e-3},
	{"k", 1e3},
	{"M", 1e6},
	{"G", 1e9},
	{"T", 1e12},
	{"P", 1e15},
}

func parseQuantity(raw string) (float64, bool) {
	if raw == "" {
		return 0, false
	}
	mult := 1.0
	numPart := raw
	for _, s := range suffixes {
		if strings.HasSuffix(raw, s.suffix) {
			numPart = strings.TrimSuffix(raw, s.suffix)
			mult = s.mult
			break
		}
	}
	v, err := strconv.ParseFloat(numPart, 64)
	if err != nil {
		return 0, false
	}
	return v * mult, true
}
