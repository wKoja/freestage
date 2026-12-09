package auth

import (
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPasswordHashing(t *testing.T) {
	h, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("unexpected encoding %q", h)
	}
	if err := CheckPassword(h, "correct horse battery staple"); err != nil {
		t.Fatalf("right password rejected: %v", err)
	}
	if err := CheckPassword(h, "Correct horse battery staple"); err != ErrBadPassword {
		t.Fatalf("wrong password: %v", err)
	}
	h2, _ := HashPassword("correct horse battery staple")
	if h == h2 {
		t.Fatal("hashes must be salted")
	}
}

// However many logins arrive at once, no more hashes run together than there
// are cores. Each holds 19 MiB while it runs, so a burst spread over many
// addresses must queue rather than exhaust a small server's memory.
func TestConcurrentHashesAreBounded(t *testing.T) {
	var running, peak atomic.Int32
	real := idKey
	t.Cleanup(func() { idKey = real })
	idKey = func(_, _ []byte, _, _ uint32, _ uint8, keyLen uint32) []byte {
		n := running.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
		return make([]byte, keyLen)
	}
	cores := runtime.GOMAXPROCS(0)
	var wg sync.WaitGroup
	for range 4*cores + 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			BurnTime("a guess")
		}()
	}
	wg.Wait()
	if p := int(peak.Load()); p > cores {
		t.Fatalf("%d hashes ran at once on %d cores", p, cores)
	}
}

func TestValidatePassword(t *testing.T) {
	if ValidatePassword("short") == nil {
		t.Error("short password accepted")
	}
	if ValidatePassword("ten chars!") != nil {
		t.Error("10-character password rejected")
	}
	if ValidatePassword(strings.Repeat("x", MaxPasswordLen+1)) == nil {
		t.Error("oversized password accepted")
	}
}

// Stream keys are read off a screen and typed into encoders. A key containing
// a character that looks like another (O/0, l/1/I) once sent a broadcast to a
// key that didn't exist; the alphabet must never contain them again.
func TestStreamKeysAreUnambiguous(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 2000; i++ {
		k := NewStreamKey()
		if len(k) != 24 {
			t.Fatalf("length %d", len(k))
		}
		if strings.ContainsAny(k, "0O1lIo_-") {
			t.Fatalf("ambiguous or path-unsafe character in %q", k)
		}
		if seen[k] {
			t.Fatal("duplicate key")
		}
		seen[k] = true
	}
}

func TestTokenHashing(t *testing.T) {
	tok, hash := NewToken()
	if HashToken(tok) != hash || strings.Contains(hash, tok) {
		t.Fatal("token hash mismatch")
	}
}
