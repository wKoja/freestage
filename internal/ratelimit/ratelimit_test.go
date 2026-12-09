package ratelimit

import (
	"strings"
	"testing"
	"time"
)

// Reserve takes an attempt from every key or from none: a request refused
// because one key is spent must not use up the others.
func TestReserveIsAllOrNothing(t *testing.T) {
	l := New(1, time.Minute)
	if !l.Reserve("email") {
		t.Fatal("first reservation refused")
	}
	if l.Reserve("ip", "email") {
		t.Fatal("reserved past a spent key")
	}
	if !l.Reserve("ip") {
		t.Fatal("a refused reservation used up another key")
	}
}

// Release gives back a reserved attempt, as for a password that was right.
func TestReleaseGivesTheAttemptBack(t *testing.T) {
	l := New(1, time.Minute)
	l.Reserve("ip")
	l.Release("ip")
	if !l.Reserve("ip") {
		t.Fatal("a released attempt still counts")
	}
	l.Release("ip")
	l.Release("ip") // more releases than reservations
	l.Reserve("ip")
	if l.Reserve("ip") {
		t.Fatal("an extra release raised the limit")
	}
}

// Keys come from requests; a huge one must not be what the limiter keeps.
func TestLongKeysAreStoredShort(t *testing.T) {
	l := New(1, time.Minute)
	long := strings.Repeat("a", 1<<20) + "@example.com"
	if !l.Allow(long) || l.Allow(long) {
		t.Fatal("a long key must still be limited")
	}
	for k := range l.buckets {
		if len(k) > 64 {
			t.Fatalf("stored a %d-byte key", len(k))
		}
	}
	l.Reset(long)
	if !l.Allow(long) {
		t.Fatal("Reset must clear a long key too")
	}
}
