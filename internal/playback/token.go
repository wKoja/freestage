// Package playback is the only way media reaches a viewer. MediaMTX listens on
// internal addresses; this package fronts it, checking a signed token on every
// request, counting the viewer, and metering the bytes.
//
// Tokens travel in the URL path (/media/<token>/live/index.m3u8) rather than a
// query string or cookie. Every URI inside an HLS playlist is relative, so a
// path token is inherited by each segment and part request automatically —
// in hls.js, in Safari's native player, in VLC — with no playlist rewriting.
package playback

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var (
	ErrBadToken     = errors.New("invalid playback token")
	ErrExpiredToken = errors.New("expired playback token")
)

// Claims identify one viewer's playback of one channel.
type Claims struct {
	ChannelID int64
	UserID    int64  // 0 for anonymous viewers
	SID       string // random per playback session; the unit viewers are counted in
	Expires   time.Time
}

type Signer struct {
	key []byte
	ttl time.Duration
}

// NewSigner derives a dedicated key so playback tokens cannot be confused with
// any other signature made from the same root secret.
func NewSigner(secret []byte, ttl time.Duration) *Signer {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("freestage/playback/v1"))
	return &Signer{key: m.Sum(nil), ttl: ttl}
}

func (s *Signer) TTL() time.Duration { return s.ttl }

// Sign returns a token of the form channel.user.sid.expiry.mac.
func (s *Signer) Sign(c Claims) string {
	if c.Expires.IsZero() {
		c.Expires = time.Now().Add(s.ttl)
	}
	payload := fmt.Sprintf("%d.%d.%s.%d", c.ChannelID, c.UserID, c.SID, c.Expires.Unix())
	return payload + "." + s.mac(payload)
}

func (s *Signer) Verify(token string, now time.Time) (Claims, error) {
	i := strings.LastIndexByte(token, '.')
	if i < 0 {
		return Claims{}, ErrBadToken
	}
	payload, mac := token[:i], token[i+1:]
	if !hmac.Equal([]byte(mac), []byte(s.mac(payload))) {
		return Claims{}, ErrBadToken
	}
	parts := strings.Split(payload, ".")
	if len(parts) != 4 {
		return Claims{}, ErrBadToken
	}
	ch, err1 := strconv.ParseInt(parts[0], 10, 64)
	uid, err2 := strconv.ParseInt(parts[1], 10, 64)
	exp, err3 := strconv.ParseInt(parts[3], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || parts[2] == "" {
		return Claims{}, ErrBadToken
	}
	c := Claims{ChannelID: ch, UserID: uid, SID: parts[2], Expires: time.Unix(exp, 0)}
	if now.After(c.Expires) {
		return c, ErrExpiredToken
	}
	return c, nil
}

func (s *Signer) mac(payload string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil)[:16])
}
