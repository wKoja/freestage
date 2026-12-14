package sealed

import (
	"errors"
	"strings"
	"testing"
)

func TestSealRoundTrip(t *testing.T) {
	k := Key([]byte("instance secret, at least long enough"))
	v, err := Seal(k, "sk_live_123")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Open(k, v); err != nil || got != "sk_live_123" {
		t.Fatalf("Open = %q, %v", got, err)
	}
}

// A changed instance secret makes stored values unreadable, not wrong.
func TestOpenWithAnotherSecretFails(t *testing.T) {
	v, _ := Seal(Key([]byte("first secret")), "sk_live_123")
	if _, err := Open(Key([]byte("second secret")), v); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("err = %v, want ErrUnreadable", err)
	}
}

func TestOpenRejectsTampered(t *testing.T) {
	k := Key([]byte("secret"))
	v, _ := Seal(k, "sk_live_123")
	tampered := v[:len(v)-2] + "AA"
	if tampered == v {
		tampered = v[:len(v)-2] + "BB"
	}
	for _, bad := range []string{tampered, "sk_live_123", "v1:", "v1:not base64!", "v2:" + strings.TrimPrefix(v, "v1:")} {
		if _, err := Open(k, bad); !errors.Is(err, ErrUnreadable) {
			t.Errorf("Open(%q) err = %v, want ErrUnreadable", bad, err)
		}
	}
}

func TestSealedValuesStartWithV1AndDiffer(t *testing.T) {
	k := Key([]byte("secret"))
	a, _ := Seal(k, "same")
	b, _ := Seal(k, "same")
	if !strings.HasPrefix(a, "v1:") || a == b || strings.Contains(a, "same") {
		t.Fatalf("a=%q b=%q: want v1: values with fresh nonces and no plain text", a, b)
	}
}
