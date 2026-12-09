// Package ratelimit is an in-memory fixed-window limiter. One process serves
// one creator, so there is no cross-node state to share.
package ratelimit

import (
	"crypto/sha256"
	"sync"
	"time"
)

type Limiter struct {
	limit  int
	window time.Duration

	mu      sync.Mutex
	buckets map[string]*bucket
	sweep   time.Time
}

type bucket struct {
	start time.Time
	n     int
}

// New allows limit events per window per key.
func New(limit int, window time.Duration) *Limiter {
	return &Limiter{limit: limit, window: window, buckets: map[string]*bucket{}}
}

// Allow records an event for key and reports whether it is within the limit.
func (l *Limiter) Allow(key string) bool {
	return l.add(key, 1)
}

// Blocked reports whether key is over the limit without recording an event.
// Use with Fail to limit only failures (e.g. wrong passwords).
func (l *Limiter) Blocked(key string) bool {
	return !l.add(key, 0)
}

// Fail records a failure for key.
func (l *Limiter) Fail(key string) { l.add(key, 1) }

// Reserve takes an attempt from every key, or from none when any is spent.
// Unlike Blocked followed by Fail, it counts the attempt before the slow work
// it guards (a password hash), so requests sent together can't all pass the
// check before the first failure is recorded. Release attempts that turn out
// not to count, such as a right password.
func (l *Limiter) Reserve(keys ...string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweepLocked(now)
	bs := make([]*bucket, len(keys))
	for i, k := range keys {
		bs[i] = l.bucketLocked(short(k), now)
		if bs[i].n >= l.limit {
			return false
		}
	}
	for _, b := range bs {
		b.n++
	}
	return true
}

// Release gives back an attempt taken by Reserve.
func (l *Limiter) Release(keys ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range keys {
		if b := l.buckets[short(k)]; b != nil && b.n > 0 {
			b.n--
		}
	}
}

// Reset clears key, e.g. after a successful login.
func (l *Limiter) Reset(key string) {
	l.mu.Lock()
	delete(l.buckets, short(key))
	l.mu.Unlock()
}

// short keeps stored keys small: keys come from requests (an email, say),
// and a long one would otherwise sit in memory for the whole window.
func short(key string) string {
	if len(key) <= 64 {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return string(sum[:])
}

func (l *Limiter) add(key string, n int) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweepLocked(now)
	b := l.bucketLocked(short(key), now)
	if b.n >= l.limit {
		return false
	}
	b.n += n
	return true
}

// sweepLocked drops expired buckets, at most once a window.
func (l *Limiter) sweepLocked(now time.Time) {
	if now.Sub(l.sweep) <= l.window {
		return
	}
	for k, b := range l.buckets {
		if now.Sub(b.start) > l.window {
			delete(l.buckets, k)
		}
	}
	l.sweep = now
}

// bucketLocked returns key's bucket for the current window.
func (l *Limiter) bucketLocked(key string, now time.Time) *bucket {
	b := l.buckets[key]
	if b == nil || now.Sub(b.start) > l.window {
		b = &bucket{start: now}
		l.buckets[key] = b
	}
	return b
}
