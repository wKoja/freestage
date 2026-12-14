// Package sealed encrypts values the site keeps in its settings table, such
// as a Stripe secret key, with a key derived from the instance secret. A
// leaked database backup then doesn't leak them. It is no protection from
// whoever runs the server, who holds the instance secret too.
package sealed

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// ErrUnreadable means a value can't be decrypted: it was sealed with another
// instance secret, damaged, or isn't a sealed value at all.
var ErrUnreadable = errors.New("sealed value can't be read")

const prefix = "v1:"

// Key derives the 32-byte encryption key from the instance secret.
func Key(instanceSecret []byte) []byte {
	k, err := hkdf.Key(sha256.New, instanceSecret, nil, "freestage settings v1", 32)
	if err != nil {
		panic(err) // only for impossible lengths
	}
	return k
}

// Seal encrypts plain as "v1:" + base64(nonce ‖ AES-256-GCM ciphertext).
func Seal(key []byte, plain string) (string, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return prefix + base64.RawStdEncoding.EncodeToString(out), nil
}

// Open decrypts a value made by Seal.
func Open(key []byte, value string) (string, error) {
	rest, ok := strings.CutPrefix(value, prefix)
	if !ok {
		return "", ErrUnreadable
	}
	raw, err := base64.RawStdEncoding.DecodeString(rest)
	if err != nil {
		return "", ErrUnreadable
	}
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", ErrUnreadable
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", ErrUnreadable
	}
	return string(plain), nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
