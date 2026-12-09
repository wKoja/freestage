package live

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"freestage/internal/mtx"
	"freestage/internal/store"
)

// fakeMTX serves the slice of the MediaMTX API the tracker reads.
type fakeMTX struct {
	mu    sync.Mutex
	paths []map[string]any
	confs map[string]map[string]any
	down  bool
}

func (f *fakeMTX) setLive(names ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = nil
	for _, n := range names {
		f.paths = append(f.paths, map[string]any{
			"name": n, "available": true,
			"source":  map[string]any{"type": "rtmpConn", "id": "conn-" + n},
			"tracks2": []map[string]any{{"codec": "H264"}, {"codec": "MPEG-4 Audio"}},
		})
	}
}

func (f *fakeMTX) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	switch {
	case r.URL.Path == "/v3/paths/list":
		json.NewEncoder(w).Encode(map[string]any{"items": f.paths})
	case r.URL.Path == "/v3/webrtc/sessions/list":
		json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
	case r.URL.Path == "/v3/config/paths/list":
		items := []map[string]any{}
		for name, c := range f.confs {
			c["name"] = name
			items = append(items, c)
		}
		json.NewEncoder(w).Encode(map[string]any{"items": items})
	case strings.HasPrefix(r.URL.Path, "/v3/config/paths/add/"), strings.HasPrefix(r.URL.Path, "/v3/config/paths/patch/"):
		name := r.URL.Path[strings.LastIndex(r.URL.Path[:strings.LastIndex(r.URL.Path, "/")], "/")+1:]
		name = strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/v3/config/paths/add/"), "/v3/config/paths/patch/")
		var c map[string]any
		json.NewDecoder(r.Body).Decode(&c)
		if f.confs == nil {
			f.confs = map[string]map[string]any{}
		}
		if old, ok := f.confs[name]; ok {
			for k, v := range c {
				old[k] = v
			}
		} else {
			f.confs[name] = c
		}
	case strings.HasPrefix(r.URL.Path, "/v3/config/paths/delete/"):
		delete(f.confs, strings.TrimPrefix(r.URL.Path, "/v3/config/paths/delete/"))
	default:
		http.NotFound(w, r)
	}
}

type recorder struct {
	mu      sync.Mutex
	started []int64
	ended   []int64
	alerts  []int
}

func setup(t *testing.T, opt Options) (*Tracker, *store.Store, *fakeMTX, *recorder) {
	t.Helper()
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	fake := &fakeMTX{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	rec := &recorder{}
	hooks := Hooks{
		Started: func(_ context.Context, _ store.Channel, b *store.Broadcast) {
			rec.mu.Lock()
			rec.started = append(rec.started, b.ID)
			rec.mu.Unlock()
		},
		Ended: func(_ context.Context, _ store.Channel, b *store.Broadcast) {
			rec.mu.Lock()
			rec.ended = append(rec.ended, b.ID)
			rec.mu.Unlock()
		},
		BudgetAlert: func(_ context.Context, pct int, _, _ int64) {
			rec.alerts = append(rec.alerts, pct)
		},
	}
	tr := New(st, mtx.New(srv.URL, "secret"), slog.New(slog.NewTextHandler(io.Discard, nil)), hooks, opt)
	return tr, st, fake, rec
}

func channel(t *testing.T, st *store.Store, slug string) *store.Channel {
	t.Helper()
	ch, err := st.CreateChannel(context.Background(), store.ChannelInput{Slug: slug, Title: slug, Access: store.AccessPublic,
		ChatMode: store.ChatOff, Record: true, AudioKbps: 128}, "key")
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

func TestBroadcastLifecycleWithGrace(t *testing.T) {
	ctx := context.Background()
	tr, st, fake, rec := setup(t, Options{Grace: 20 * time.Second})
	ch := channel(t, st, "show")
	t0 := time.Now()

	tr.poll(ctx, t0)
	if tr.Status(ch.ID).Live || len(rec.started) != 0 {
		t.Fatal("nothing is live yet")
	}

	fake.setLive("live/show")
	tr.poll(ctx, t0.Add(2*time.Second))
	s := tr.Status(ch.ID)
	if !s.Live || !s.Video || s.Broadcast == 0 || len(rec.started) != 1 {
		t.Fatalf("should be live with a broadcast: %+v started=%v", s, rec.started)
	}
	first := s.Broadcast

	// An encoder blip shorter than the grace period continues the broadcast.
	fake.setLive()
	tr.poll(ctx, t0.Add(4*time.Second))
	if tr.Status(ch.ID).Live {
		t.Fatal("status should report offline during the blip")
	}
	fake.setLive("live/show")
	tr.poll(ctx, t0.Add(10*time.Second))
	if got := tr.Status(ch.ID).Broadcast; got != first || len(rec.started) != 1 {
		t.Fatalf("reconnect within grace must resume broadcast %d, got %d (started=%v)", first, got, rec.started)
	}

	// Going away for longer than the grace period ends it.
	fake.setLive()
	tr.poll(ctx, t0.Add(12*time.Second))
	tr.poll(ctx, t0.Add(25*time.Second))
	if len(rec.ended) != 0 {
		t.Fatal("ended before the grace period elapsed")
	}
	tr.poll(ctx, t0.Add(33*time.Second))
	if len(rec.ended) != 1 || rec.ended[0] != first {
		t.Fatalf("broadcast should have ended: %v", rec.ended)
	}
	b, _ := st.BroadcastByID(ctx, first)
	if b.EndedAt == nil || !b.HasReplay() {
		t.Fatalf("ended recorded broadcast should be a replay: %+v", b)
	}
	// It ended when it was first seen offline, not when the grace ran out.
	if want := t0.Add(12 * time.Second).Unix(); b.EndedAt.Unix() != want {
		t.Errorf("ended at %v, want %v", b.EndedAt.Unix(), want)
	}

	// The next session is a new broadcast.
	fake.setLive("live/show")
	tr.poll(ctx, t0.Add(40*time.Second))
	if got := tr.Status(ch.ID).Broadcast; got == first || len(rec.started) != 2 {
		t.Fatalf("expected a new broadcast, got %d", got)
	}
}

func TestRecoveryAfterRestart(t *testing.T) {
	ctx := context.Background()
	tr, st, fake, rec := setup(t, Options{})
	still := channel(t, st, "still")
	gone := channel(t, st, "gone")
	start := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	bStill, _ := st.CreateBroadcast(ctx, store.BroadcastStart{ChannelID: still.ID, StartedAt: start})
	bGone, _ := st.CreateBroadcast(ctx, store.BroadcastStart{ChannelID: gone.ID, StartedAt: start})
	st.FlushUsage(ctx, []store.BroadcastStats{{BroadcastID: bGone.ID, LastSeenAt: start.Add(10 * time.Minute)}}, nil)

	// What Run does before its first poll.
	open, _ := st.OpenBroadcasts(ctx)
	for i := range open {
		tr.open[open[i].ChannelID] = &open[i]
	}
	fake.setLive("live/still")
	tr.poll(ctx, time.Now())

	if got := tr.Status(still.ID).Broadcast; got != bStill.ID {
		t.Fatalf("still-live channel should resume broadcast %d, got %d", bStill.ID, got)
	}
	if len(rec.started) != 0 {
		t.Fatal("a resumed broadcast must not announce itself again (no duplicate go-live emails)")
	}
	g, _ := st.BroadcastByID(ctx, bGone.ID)
	if g.EndedAt == nil || !g.EndedAt.Equal(start.Add(10*time.Minute)) {
		t.Fatalf("broadcast that ended while down should close at its last sighting: %+v", g.EndedAt)
	}
}

func TestShortOutageKeepsState(t *testing.T) {
	ctx := context.Background()
	tr, st, fake, rec := setup(t, Options{Grace: 5 * time.Second})
	ch := channel(t, st, "show")
	t0 := time.Now()
	fake.setLive("live/show")
	tr.poll(ctx, t0)

	fake.mu.Lock()
	fake.down = true
	fake.mu.Unlock()
	tr.poll(ctx, t0.Add(10*time.Second))
	tr.poll(ctx, t0.Add(20*time.Second))
	if !tr.Status(ch.ID).Live || len(rec.ended) != 0 {
		t.Fatal("a brief API outage must not end broadcasts")
	}
	// A long outage means the media server is really gone.
	tr.poll(ctx, t0.Add(45*time.Second))
	tr.poll(ctx, t0.Add(60*time.Second))
	if tr.Status(ch.ID).Live || len(rec.ended) != 1 {
		t.Fatalf("a long outage should end the broadcast (ended=%v)", rec.ended)
	}
}

func TestViewersAndUsageFlush(t *testing.T) {
	ctx := context.Background()
	tr, st, fake, _ := setup(t, Options{BudgetBytes: 1000, HardCap: true})
	ch := channel(t, st, "show")
	t0 := time.Now()
	fake.setLive("live/show")
	tr.lastPoll = t0
	tr.poll(ctx, t0)

	tr.Touch(ch.ID, "a", "1.1.1.1")
	tr.Touch(ch.ID, "b", "2.2.2.2")
	tr.AddEgress(ch.ID, 600)
	tr.poll(ctx, t0.Add(2*time.Second))
	if v := tr.Status(ch.ID).Viewers; v != 2 {
		t.Fatalf("viewers = %d, want 2", v)
	}
	tr.Touch(ch.ID, "a", "1.1.1.1")
	tr.Touch(ch.ID, "b", "2.2.2.2")
	tr.AddEgress(ch.ID, 500)
	tr.poll(ctx, t0.Add(4*time.Second))
	tr.flush(ctx, t0.Add(4*time.Second))

	b, _ := st.BroadcastByID(ctx, tr.Status(ch.ID).Broadcast)
	if b.BytesOut != 1100 || b.ViewerSeconds != 8 || b.PeakViewers != 2 {
		t.Fatalf("broadcast stats = bytes %d, viewer-seconds %d, peak %d", b.BytesOut, b.ViewerSeconds, b.PeakViewers)
	}
	if tr.MonthEgress() != 1100 {
		t.Fatalf("month egress = %d", tr.MonthEgress())
	}
	if !tr.EgressBlocked() {
		t.Fatal("over a hard-capped budget, delivery should be blocked")
	}
}

func TestReconcileConfiguresChannels(t *testing.T) {
	ctx := context.Background()
	tr, st, fake, _ := setup(t, Options{MTXSecret: "s3cret", RecordDeleteAfter: "720h"})
	ch := channel(t, st, "show")
	st.UpdateChannel(ctx, ch.ID, store.ChannelInput{Title: "show", Access: store.AccessPublic, ChatMode: store.ChatOff,
		Record: true, AudioRendition: true, AudioKbps: 64})
	fake.confs = map[string]map[string]any{"live/deleted": {"record": true}, "rtc/deleted": {}, "unmanaged": {}}

	tr.reconcile(ctx)
	c := fake.confs["live/show"]
	if c == nil || c["record"] != true || c["recordDeleteAfter"] != "720h" {
		t.Fatalf("live/show conf = %v", c)
	}
	cmd, _ := c["runOnAvailable"].(string)
	if !strings.Contains(cmd, "-b:a 64k") || !strings.Contains(cmd, "/audio/show") || !strings.Contains(cmd, "freestage:s3cret@") {
		t.Fatalf("audio rendition command = %q", cmd)
	}
	// Real-time viewers of AAC streams read an Opus copy, made on demand.
	rtc, _ := fake.confs["rtc/show"]["runOnDemand"].(string)
	for _, want := range []string{"freestage:s3cret@", "/live/show", "-c:v copy", "-c:a libopus", "/rtc/show"} {
		if !strings.Contains(rtc, want) {
			t.Fatalf("rtc/show runOnDemand = %q, want it to contain %q", rtc, want)
		}
	}
	if _, ok := fake.confs["live/deleted"]; ok {
		t.Fatal("configs for deleted channels should be removed")
	}
	if _, ok := fake.confs["rtc/deleted"]; ok {
		t.Fatal("the WebRTC copies of deleted channels should be removed")
	}
	if _, ok := fake.confs["unmanaged"]; !ok {
		t.Fatal("configs outside live/ belong to the operator and must be left alone")
	}
}

// MediaMTX applies most path settings by restarting the path, which cuts the
// broadcaster off. Changes to a live channel wait until it goes off air.
func TestChannelEditsWaitUntilOffAir(t *testing.T) {
	ctx := context.Background()
	tr, st, fake, _ := setup(t, Options{MTXSecret: "s3cret"})
	ch := channel(t, st, "show")
	tr.reconcile(ctx)
	fake.setLive("live/show")
	tr.poll(ctx, time.Now())

	// The audio-only version is turned on mid-show.
	st.UpdateChannel(ctx, ch.ID, store.ChannelInput{Title: "show", Access: store.AccessPublic, ChatMode: store.ChatOff,
		Record: true, AudioRendition: true, AudioKbps: 64})
	tr.reconcile(ctx)
	if cmd, _ := fake.confs["live/show"]["runOnAvailable"].(string); cmd != "" {
		t.Fatalf("a live path was reconfigured (runOnAvailable = %q), which would cut the broadcaster off", cmd)
	}

	// Off air, the tracker asks for a reconcile and the change goes through.
	fake.setLive()
	tr.poll(ctx, time.Now())
	select {
	case <-tr.reconcileNow:
	default:
		t.Fatal("going off air should trigger a reconcile")
	}
	tr.reconcile(ctx)
	if cmd, _ := fake.confs["live/show"]["runOnAvailable"].(string); !strings.Contains(cmd, "/audio/show") {
		t.Fatalf("runOnAvailable = %q once off air, want the audio-only rendition", cmd)
	}
}
