package store

import (
	"context"
	"strconv"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func mustUser(t *testing.T, st *Store, email, role string) *User {
	t.Helper()
	u, err := st.CreateUser(context.Background(), email, "", "hash", role)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func mustTier(t *testing.T, st *Store, name string, rank int) *Tier {
	t.Helper()
	tr, err := st.CreateTier(context.Background(), &Tier{Name: name, Rank: rank, MonthlyCents: 500, Currency: "usd"})
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestMigrationsAreIdempotent(t *testing.T) {
	st := newTestStore(t)
	if err := st.migrate(context.Background()); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
}

func TestEmailIsCaseInsensitive(t *testing.T) {
	st := newTestStore(t)
	mustUser(t, st, "Ana@Example.com", RoleMember)
	if _, err := st.UserByEmail(context.Background(), "ana@example.COM"); err != nil {
		t.Fatalf("lookup with different case: %v", err)
	}
	if _, err := st.CreateUser(context.Background(), "ana@example.com", "", "h", RoleMember); !IsUniqueViolation(err) {
		t.Fatalf("duplicate email with different case should violate uniqueness, got %v", err)
	}
}

func TestActiveMembershipRules(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	low, high := mustTier(t, st, "Low", 1), mustTier(t, st, "High", 2)
	u := mustUser(t, st, "m@example.com", RoleMember)

	if _, err := st.ActiveMembership(ctx, u.ID); err != ErrNotFound {
		t.Fatalf("no membership yet: got %v", err)
	}

	// An expired comp grants nothing.
	past := time.Now().Add(-time.Hour)
	if err := st.GrantComp(ctx, u.ID, high.ID, &past, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ActiveMembership(ctx, u.ID); err != ErrNotFound {
		t.Fatalf("expired comp should not be active: %v", err)
	}

	// past_due Stripe memberships keep access while Stripe retries.
	if _, err := st.UpsertStripeMembership(ctx, StripeMembership{UserID: u.ID, TierID: low.ID, SubscriptionID: "sub_1",
		Status: "past_due", Interval: "month", AmountCents: 500, Currency: "usd"}); err != nil {
		t.Fatal(err)
	}
	m, err := st.ActiveMembership(ctx, u.ID)
	if err != nil || m.TierID != low.ID {
		t.Fatalf("past_due should be active on Low: %+v %v", m, err)
	}

	// The best (highest-ranked) active membership wins.
	future := time.Now().Add(24 * time.Hour)
	if err := st.GrantComp(ctx, u.ID, high.ID, &future, "guest"); err != nil {
		t.Fatal(err)
	}
	m, _ = st.ActiveMembership(ctx, u.ID)
	if m == nil || m.TierID != high.ID {
		t.Fatalf("expected the High comp to win, got %+v", m)
	}

	// Cancellation upserts in place and reports the previous status.
	prev, err := st.UpsertStripeMembership(ctx, StripeMembership{UserID: u.ID, TierID: low.ID, SubscriptionID: "sub_1",
		Status: "canceled", Interval: "month"})
	if err != nil || prev != "past_due" {
		t.Fatalf("prev status = %q, %v", prev, err)
	}
	stats, _ := st.MemberStats(ctx)
	if stats.Active != 1 || stats.Paying != 0 {
		t.Fatalf("stats = %+v, want 1 active comp and 0 paying", stats)
	}
}

func TestMRRNormalisesYearly(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	tier := mustTier(t, st, "T", 1)
	a, b := mustUser(t, st, "a@x.io", RoleMember), mustUser(t, st, "b@x.io", RoleMember)
	st.UpsertStripeMembership(ctx, StripeMembership{UserID: a.ID, TierID: tier.ID, SubscriptionID: "s_a", Status: "active",
		Interval: "month", AmountCents: 1000, Currency: "usd"})
	st.UpsertStripeMembership(ctx, StripeMembership{UserID: b.ID, TierID: tier.ID, SubscriptionID: "s_b", Status: "active",
		Interval: "year", AmountCents: 12000, Currency: "usd"})
	stats, err := st.MemberStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.MRRCents != 2000 {
		t.Fatalf("MRR = %d, want 2000 (1000 monthly + 12000/12)", stats.MRRCents)
	}
}

func TestListUsersBindsSubqueryParamsFirst(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	tier := mustTier(t, st, "Gold", 1)
	u := mustUser(t, st, "findme@example.com", RoleMember)
	mustUser(t, st, "other@example.com", RoleMember)
	st.GrantComp(ctx, u.ID, tier.ID, nil, "")
	rows, err := st.ListUsers(ctx, "findme", true, false, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].TierName != "Gold" {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestLiveNotificationRecipients(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	low, high := mustTier(t, st, "Low", 1), mustTier(t, st, "High", 2)
	verified := func(email string, tier *Tier) *User {
		u := mustUser(t, st, email, RoleMember)
		st.MarkEmailVerified(ctx, u.ID)
		if tier != nil {
			st.GrantComp(ctx, u.ID, tier.ID, nil, "")
		}
		return u
	}
	verified("free@x.io", nil)
	verified("low@x.io", low)
	verified("high@x.io", high)
	optedOut := verified("quiet@x.io", high)
	st.UpdateUserProfile(ctx, optedOut.ID, "", false)
	mustUser(t, st, "unverified@x.io", RoleMember)

	pub := &Channel{Access: AccessPublic}
	if r, _ := st.LiveNotificationRecipients(ctx, pub); len(r) != 3 {
		t.Fatalf("public channel: %d recipients, want 3 verified opted-in", len(r))
	}
	members := &Channel{Access: AccessMembers, RequiredTierRank: 2}
	r, _ := st.LiveNotificationRecipients(ctx, members)
	if len(r) != 1 || r[0].Email != "high@x.io" {
		t.Fatalf("High-only channel recipients = %+v", r)
	}
	if r, _ := st.LiveNotificationRecipients(ctx, &Channel{Access: AccessPrivate}); len(r) != 0 {
		t.Fatalf("private channels notify nobody, got %d", len(r))
	}
}

func TestClaimLiveNotificationCooldown(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	ch, err := st.CreateChannel(ctx, ChannelInput{Slug: "show", Title: "Show", Access: AccessPublic, ChatMode: ChatSignedIn, AudioKbps: 128}, "key")
	if err != nil {
		t.Fatal(err)
	}
	if won, _ := st.ClaimLiveNotification(ctx, ch.ID, time.Hour); !won {
		t.Fatal("first claim should win")
	}
	if won, _ := st.ClaimLiveNotification(ctx, ch.ID, time.Hour); won {
		t.Fatal("second claim inside the cooldown should lose")
	}
}

func TestBroadcastLifecycleAndUsage(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	ch, _ := st.CreateChannel(ctx, ChannelInput{Slug: "s", Title: "S", Access: AccessPublic, ChatMode: ChatOff, Record: true, AudioKbps: 128}, "k")
	start := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	b, err := st.CreateBroadcast(ctx, BroadcastStart{ChannelID: ch.ID, StartedAt: start, Recorded: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FlushUsage(ctx, []BroadcastStats{{BroadcastID: b.ID, LastSeenAt: start.Add(30 * time.Minute), PeakViewers: 7,
		ViewerSeconds: 600, BytesOut: 1 << 20}}, []UsageDelta{{ChannelID: ch.ID, Day: "2026-10-01", BytesOut: 1 << 20, ViewerSeconds: 600}}); err != nil {
		t.Fatal(err)
	}
	// A lower peak in a later flush must not overwrite the higher one.
	st.FlushUsage(ctx, []BroadcastStats{{BroadcastID: b.ID, LastSeenAt: start.Add(40 * time.Minute), PeakViewers: 3}}, nil)

	open, _ := st.OpenBroadcasts(ctx)
	if len(open) != 1 {
		t.Fatalf("open broadcasts = %d", len(open))
	}
	if err := st.EndBroadcast(ctx, b.ID, start.Add(45*time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, _ := st.BroadcastByID(ctx, b.ID)
	if got.PeakViewers != 7 || got.ViewerSeconds != 600 || got.BytesOut != 1<<20 {
		t.Fatalf("stats not accumulated: %+v", got)
	}
	if !got.HasReplay() || got.Duration() != 45*time.Minute {
		t.Fatalf("ended recorded broadcast should be a 45m published replay: %+v", got)
	}
	u, _ := st.UsageSince(ctx, "2026-10-01")
	if u.BytesOut != 1<<20 || u.ViewerSeconds != 600 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestExpireRecordings(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	ch, _ := st.CreateChannel(ctx, ChannelInput{Slug: "s", Title: "S", Access: AccessPublic, ChatMode: ChatOff, AudioKbps: 128}, "k")
	ended := func(daysAgo int) *Broadcast {
		start := time.Now().AddDate(0, 0, -daysAgo)
		b, err := st.CreateBroadcast(ctx, BroadcastStart{ChannelID: ch.ID, StartedAt: start, Recorded: true})
		if err != nil {
			t.Fatal(err)
		}
		st.EndBroadcast(ctx, b.ID, start.Add(time.Hour))
		return b
	}
	old, recent := ended(40), ended(2)
	if err := st.ExpireRecordings(ctx, time.Now().AddDate(0, 0, -30)); err != nil {
		t.Fatal(err)
	}
	list, _ := st.Replays(ctx, 0, 10)
	if len(list) != 1 || list[0].ID != recent.ID {
		t.Fatalf("replays = %+v, want only the recent one", list)
	}
	if b, _ := st.BroadcastByID(ctx, old.ID); b.HasReplay() || b.Recorded {
		t.Fatal("an expired recording still offers its replay")
	}
}

// Names are shown to other viewers in chat, so the invisible and
// direction-changing characters chat drops from messages are dropped from
// names too, whether set at signup or later.
func TestNamesDropHiddenCharacters(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	rlo, zwsp := string(rune(0x202E)), string(rune(0x200B))
	u, err := st.CreateUser(ctx, "fan@x.io", " Jo"+rlo+"hn ", "hash", RoleMember)
	if err != nil {
		t.Fatal(err)
	}
	if u.Name != "John" {
		t.Fatalf("name at signup = %+q", u.Name)
	}
	if err := st.UpdateUserProfile(ctx, u.ID, zwsp+rlo+" ", true); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.UserByID(ctx, u.ID); got.Name != "" || got.PublicName() != "Viewer "+strconv.FormatInt(u.ID, 10) {
		t.Fatalf("an invisible name was kept: %+q, shown as %q", got.Name, got.PublicName())
	}
}
