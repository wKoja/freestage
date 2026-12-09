package mtx

import "testing"

func TestDurationsCompareByValue(t *testing.T) {
	for _, c := range []struct {
		have, want string
		same       bool
	}{
		{"30d", "720h", true}, {"1d12h0m0s", "36h", true}, {"", "0s", true}, {"720h0m0s", "720h", true},
		{"30d", "24h", false}, {"", "720h", false},
	} {
		if got := eqDuration(&c.have, &c.want); got != c.same {
			t.Errorf("eqDuration(%q, %q) = %v", c.have, c.want, got)
		}
	}
}
