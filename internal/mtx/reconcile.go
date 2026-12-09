package mtx

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Reconcile makes MediaMTX's runtime path configuration match desired for
// every path under one of the managed prefixes.
//
// MediaMTX does not persist configuration changed through the API, so after
// it restarts the per-channel settings are gone. Reconciling on a timer (and
// on every channel edit) means a MediaMTX restart costs at most one interval
// of unrecorded stream, and no state needs to be written to its config file.
//
// A path with a publisher is left as it is: MediaMTX applies most settings by
// restarting the path, which would cut the broadcaster off. Its changes go
// through on the first reconcile after it goes idle.
func (c *Client) Reconcile(ctx context.Context, desired map[string]PathConf, managedPrefixes ...string) error {
	current, err := c.PathConfs(ctx)
	if err != nil {
		return err
	}
	paths, err := c.Paths(ctx)
	if err != nil {
		return err
	}
	busy := make(map[string]bool, len(paths))
	for _, p := range paths {
		busy[p.Name] = p.Source != nil || p.IsAvailable()
	}
	var errs []error
	for name, want := range desired {
		have, ok := current[name]
		switch {
		case !ok:
			if err := c.AddPathConf(ctx, name, want); err != nil {
				errs = append(errs, err)
			}
		case !sameConf(have, want) && !busy[name]:
			if err := c.PatchPathConf(ctx, name, want); err != nil {
				errs = append(errs, err)
			}
		}
	}
	for name := range current {
		if _, ok := desired[name]; ok || !managed(name, managedPrefixes) {
			continue
		}
		if err := c.DeletePathConf(ctx, name); err != nil && !IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func managed(name string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// sameConf compares only the fields this package sets.
func sameConf(have, want PathConf) bool {
	return eqBool(have.Record, want.Record) &&
		eqDuration(have.RecordDeleteAfter, want.RecordDeleteAfter) &&
		eqStr(have.RunOnAvailable, want.RunOnAvailable) &&
		eqBool(have.RunOnAvailableRestart, want.RunOnAvailableRestart) &&
		eqStr(have.RunOnDemand, want.RunOnDemand)
}

func eqBool(a, b *bool) bool {
	if b == nil {
		return true
	}
	return a != nil && *a == *b
}

func eqStr(a, b *string) bool {
	if b == nil {
		return true
	}
	return a != nil && *a == *b
}

// eqDuration compares durations by value: MediaMTX reports them in its own
// form ("30d" for 720h, "" for zero), not as they were sent.
func eqDuration(a, b *string) bool {
	if b == nil {
		return true
	}
	if a == nil {
		return false
	}
	da, okA := parseDuration(*a)
	db, okB := parseDuration(*b)
	return *a == *b || okA && okB && da == db
}

// parseDuration reads MediaMTX's duration format: Go's, after an optional
// day count ("30d", "1d12h0m0s").
func parseDuration(s string) (time.Duration, bool) {
	var days time.Duration
	if n, rest, ok := strings.Cut(s, "d"); ok {
		d, err := strconv.Atoi(n)
		if err != nil {
			return 0, false
		}
		days, s = time.Duration(d)*24*time.Hour, rest
	}
	if s == "" {
		return days, true
	}
	d, err := time.ParseDuration(s)
	return days + d, err == nil
}

// Bool and Str are pointer helpers for building PathConf literals.
func Bool(b bool) *bool    { return &b }
func Str(s string) *string { return &s }
