package access

import (
	"testing"
	"time"

	"freestage/internal/store"
)

func TestCanWatch(t *testing.T) {
	member := &store.User{ID: 1, Role: store.RoleMember}
	mod := &store.User{ID: 2, Role: store.RoleModerator}
	anon := Viewer{}
	free := Viewer{User: member}
	low := Viewer{User: member, MemberRank: 1}
	high := Viewer{User: member, MemberRank: 3}
	staff := Viewer{User: mod}

	public := &store.Channel{Access: store.AccessPublic}
	anyMember := &store.Channel{Access: store.AccessMembers}
	highOnly := &store.Channel{Access: store.AccessMembers, RequiredTierRank: 3}
	private := &store.Channel{Access: store.AccessPrivate}

	cases := []struct {
		name string
		v    Viewer
		ch   *store.Channel
		want bool
	}{
		{"anonymous watches public", anon, public, true},
		{"anonymous can't watch members", anon, anyMember, false},
		{"free account can't watch members", free, anyMember, false},
		{"any member watches any-member channel", low, anyMember, true},
		{"low tier can't watch high-only", low, highOnly, false},
		{"high tier watches high-only", high, highOnly, true},
		{"members can't watch private", high, private, false},
		{"staff watch private", staff, private, true},
		{"staff watch members-only without membership", staff, highOnly, true},
	}
	for _, c := range cases {
		if got := CanWatch(c.v, c.ch); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestCanChat(t *testing.T) {
	now := time.Now()
	later := now.Add(time.Hour)
	member := &store.User{ID: 1, Role: store.RoleMember}
	banned := &store.User{ID: 3, Role: store.RoleMember, ChatBannedUntil: &later}
	admin := &store.User{ID: 2, Role: store.RoleAdmin, ChatBannedUntil: &later}

	signedIn := &store.Channel{Access: store.AccessPublic, ChatMode: store.ChatSignedIn}
	membersChat := &store.Channel{Access: store.AccessPublic, ChatMode: store.ChatMembers}
	off := &store.Channel{Access: store.AccessPublic, ChatMode: store.ChatOff}
	gated := &store.Channel{Access: store.AccessMembers, ChatMode: store.ChatSignedIn}

	cases := []struct {
		name string
		v    Viewer
		ch   *store.Channel
		want Denial
	}{
		{"anonymous must sign in", Viewer{}, signedIn, DenySignIn},
		{"signed in may chat", Viewer{User: member}, signedIn, DenyNone},
		{"members-only chat refuses free accounts", Viewer{User: member}, membersChat, DenyMembers},
		{"members-only chat admits members", Viewer{User: member, MemberRank: 1}, membersChat, DenyNone},
		{"banned user refused", Viewer{User: banned, MemberRank: 1}, signedIn, DenyBanned},
		{"staff ignore bans and modes", Viewer{User: admin}, membersChat, DenyNone},
		{"chat off", Viewer{User: member}, off, DenyChatOff},
		{"can't chat where you can't watch", Viewer{User: member}, gated, DenyCantWatch},
	}
	for _, c := range cases {
		if got := CanChat(c.v, c.ch, now); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
