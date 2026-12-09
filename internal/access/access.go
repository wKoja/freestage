// Package access decides who may watch and who may chat. The rules are pure
// functions over a Viewer so they can be tested exhaustively; Service only
// loads the inputs.
package access

import (
	"context"
	"errors"
	"sync"
	"time"

	"freestage/internal/store"
)

// Viewer is everything the rules need to know about the person asking.
type Viewer struct {
	User *store.User // nil for anonymous
	// MemberRank is the rank of the user's best active membership, 0 if none.
	MemberRank int
	MemberTier string
}

func (v Viewer) SignedIn() bool { return v.User != nil }
func (v Viewer) IsMember() bool { return v.MemberRank > 0 }

// CanWatch reports whether v may watch ch (live or replay).
func CanWatch(v Viewer, ch *store.Channel) bool {
	if v.User.IsStaff() {
		return true
	}
	switch ch.Access {
	case store.AccessPublic:
		return true
	case store.AccessMembers:
		if !v.IsMember() {
			return false
		}
		return ch.RequiredTierRank == 0 || v.MemberRank >= ch.RequiredTierRank
	default:
		return false
	}
}

// Denial explains why a viewer cannot chat, in words safe to show them.
type Denial string

const (
	DenyNone      Denial = ""
	DenyChatOff   Denial = "Chat is turned off for this channel."
	DenySignIn    Denial = "Sign in to chat."
	DenyMembers   Denial = "Chat is for members."
	DenyBanned    Denial = "You can't chat here right now."
	DenyCantWatch Denial = "You don't have access to this channel."
)

// CanChat reports whether v may post in ch's chat.
func CanChat(v Viewer, ch *store.Channel, now time.Time) Denial {
	if !CanWatch(v, ch) {
		return DenyCantWatch
	}
	if ch.ChatMode == store.ChatOff {
		return DenyChatOff
	}
	if !v.SignedIn() {
		return DenySignIn
	}
	if v.User.IsStaff() {
		return DenyNone
	}
	if v.User.ChatBanned(now) {
		return DenyBanned
	}
	if ch.ChatMode == store.ChatMembers && !v.IsMember() {
		return DenyMembers
	}
	return DenyNone
}

// CanModerate reports whether v may delete messages and ban chatters.
func CanModerate(v Viewer) bool { return v.User.IsStaff() }

// Service loads Viewers and caches the result briefly. The playback proxy
// re-checks access on every request; without the cache a 100-viewer LL-HLS
// stream would issue a few hundred membership queries a second.
type Service struct {
	st  *store.Store
	ttl time.Duration

	mu    sync.Mutex
	cache map[int64]cached
}

type cached struct {
	v   Viewer
	exp time.Time
}

func NewService(st *store.Store) *Service {
	return &Service{st: st, ttl: 30 * time.Second, cache: map[int64]cached{}}
}

// Viewer builds the viewer for u (which may be nil).
func (s *Service) Viewer(ctx context.Context, u *store.User) (Viewer, error) {
	v := Viewer{User: u}
	if u == nil {
		return v, nil
	}
	m, err := s.st.ActiveMembership(ctx, u.ID)
	switch {
	case err == nil:
		v.MemberRank, v.MemberTier = m.TierRank, m.TierName
	case !errors.Is(err, store.ErrNotFound):
		return v, err
	}
	return v, nil
}

// ViewerByID is the cached variant used by the media proxy, which knows the
// user only by the id in a playback token.
func (s *Service) ViewerByID(ctx context.Context, userID int64) (Viewer, error) {
	if userID == 0 {
		return Viewer{}, nil
	}
	now := time.Now()
	s.mu.Lock()
	if c, ok := s.cache[userID]; ok && now.Before(c.exp) {
		s.mu.Unlock()
		return c.v, nil
	}
	s.mu.Unlock()

	u, err := s.st.UserByID(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return Viewer{}, nil
	}
	if err != nil {
		return Viewer{}, err
	}
	if u.DisabledAt != nil {
		u = nil
	}
	v, err := s.Viewer(ctx, u)
	if err != nil {
		return Viewer{}, err
	}
	s.mu.Lock()
	if len(s.cache) > 50_000 {
		s.cache = map[int64]cached{} // crude bound; entries are cheap to rebuild
	}
	s.cache[userID] = cached{v: v, exp: now.Add(s.ttl)}
	s.mu.Unlock()
	return v, nil
}

// Forget drops a cached viewer, e.g. right after their membership changes.
func (s *Service) Forget(userID int64) {
	s.mu.Lock()
	delete(s.cache, userID)
	s.mu.Unlock()
}
