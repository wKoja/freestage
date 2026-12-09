// Package auth holds credential primitives: password hashing, opaque tokens,
// and stream keys. It has no knowledge of HTTP or storage.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// Argon2id parameters: the OWASP minimum (19 MiB, 2 passes, 1 lane). A login
// on a small VPS must not be able to exhaust its memory under a burst.
const (
	argonTime    = 2
	argonMemory  = 19 * 1024
	argonThreads = 1
	argonKeyLen  = 32
	saltLen      = 16
)

const (
	MinPasswordLen = 10
	MaxPasswordLen = 256
)

var ErrBadPassword = errors.New("password mismatch")

// idKey derives an Argon2id key. Tests replace it to watch how many run.
var idKey = argon2.IDKey

// hashSlots bounds how many hashes run at once. Each holds argonMemory until
// it finishes and keeps one core busy, so running more than there are cores
// only multiplies memory while they wait for CPU. Without the bound, a burst
// of logins spread over many addresses could exhaust a small server.
var hashSlots = make(chan struct{}, runtime.GOMAXPROCS(0))

// derive runs idKey once a slot is free.
func derive(p, salt []byte, time, memory uint32, threads uint8, keyLen uint32) []byte {
	hashSlots <- struct{}{}
	defer func() { <-hashSlots }()
	return idKey(p, salt, time, memory, threads, keyLen)
}

// ValidatePassword enforces length only. Composition rules push people toward
// predictable patterns; length is what resists guessing.
func ValidatePassword(p string) error {
	n := utf8.RuneCountInString(p)
	if n < MinPasswordLen {
		return fmt.Errorf("password must be at least %d characters", MinPasswordLen)
	}
	if len(p) > MaxPasswordLen {
		return fmt.Errorf("password must be at most %d bytes", MaxPasswordLen)
	}
	return nil
}

// HashPassword returns an encoded argon2id hash.
func HashPassword(p string) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := derive([]byte(p), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

// CheckPassword verifies p against an encoded hash.
func CheckPassword(encoded, p string) error {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return errors.New("unsupported hash format")
	}
	var mem uint32
	var t uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &mem, &t, &threads); err != nil {
		return fmt.Errorf("parse hash params: %w", err)
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return err
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return err
	}
	got := derive([]byte(p), salt, t, mem, threads, uint32(len(want)))
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return ErrBadPassword
	}
	return nil
}

// dummyHash is checked against when a login names an unknown account, so the
// response takes as long as a real check and does not reveal which emails
// exist.
var dummyHash, _ = HashPassword("not a real password, just timing cover")

// BurnTime spends the same CPU as a real password check.
func BurnTime(p string) { _ = CheckPassword(dummyHash, p) }

// NewToken returns a random URL-safe token and the hash to store. Only the
// hash is persisted, so a leaked database does not leak live sessions.
func NewToken() (token, hash string) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand failing is unrecoverable
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, HashToken(token)
}

func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// streamKeyAlphabet drops characters that are confusable in common fonts
// (0/O, 1/l/I). A broadcaster copying a key by eye pushed to a key that
// differed by one homoglyph in the previous system; the stream "went live"
// to nowhere and it took a debugging session to notice.
const streamKeyAlphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnpqrstuvwxyz"

// NewStreamKey returns a 24-character key (~139 bits).
func NewStreamKey() string { return randomString(streamKeyAlphabet, 24) }

// NewCode returns a short human-typable code.
func NewCode(n int) string { return randomString("23456789ABCDEFGHJKLMNPQRSTUVWXYZ", n) }

// NewID returns n random bytes as hex.
func NewID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func randomString(alphabet string, n int) string {
	out := make([]byte, n)
	buf := make([]byte, n*2)
	max := 256 - (256 % len(alphabet)) // reject bytes that would bias the distribution
	for i := 0; i < n; {
		if _, err := rand.Read(buf); err != nil {
			panic(err)
		}
		for _, b := range buf {
			if int(b) >= max {
				continue
			}
			out[i] = alphabet[int(b)%len(alphabet)]
			i++
			if i == n {
				break
			}
		}
	}
	return string(out)
}

// Equal compares secrets in constant time.
func Equal(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
