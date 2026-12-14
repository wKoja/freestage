package main

import (
	"testing"
	"time"

	"freestage/internal/billing"
)

func TestResyncRunsDaily(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		last billing.ResyncResult
		want bool
	}{
		{"never ran", billing.ResyncResult{}, true},
		{"ran an hour ago", billing.ResyncResult{At: now.Add(-time.Hour)}, false},
		{"ran a day ago", billing.ResyncResult{At: now.Add(-24 * time.Hour)}, true},
		{"failed an hour ago", billing.ResyncResult{At: now.Add(-time.Hour), Err: "listing subscriptions: timeout"}, true},
	} {
		if got := resyncDue(c.last, now); got != c.want {
			t.Errorf("%s: due = %v, want %v", c.name, got, c.want)
		}
	}
}
