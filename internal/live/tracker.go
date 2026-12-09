// Package live tracks which channels are on air, who is watching, and how many
// bytes went out — the facts everything else (pages, billing alerts, replays,
// go-live emails) is derived from.
//
// MediaMTX is polled rather than driven by hooks: polling is a reconciliation
// loop, so a missed event, a MediaMTX restart or a restart of this process all
// converge to the right state on the next tick instead of leaving a broadcast
// open forever.
package live

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"freestage/internal/mtx"
	"freestage/internal/store"
)

// Status is what viewers and the studio see about a channel.
type Status struct {
	Live      bool       `json:"live"`
	Viewers   int        `json:"viewers"`
	Since     *time.Time `json:"since,omitempty"`
	Video     bool       `json:"video"`
	Audio     bool       `json:"audio"` // the audio-only rendition is available
	Broadcast int64      `json:"broadcast,omitempty"`

	source mtx.PathSource
	tracks string
}

// Tracks describes the incoming codecs, for the studio.
func (s Status) Tracks() string { return s.tracks }

// NeedsOpus reports whether real-time (WebRTC) viewers must read the copy
// with Opus audio: the stream's audio is one WebRTC can't carry, like the AAC
// OBS sends over RTMP.
func (s Status) NeedsOpus() bool {
	audio := false
	for _, c := range strings.Split(s.tracks, ", ") {
		switch {
		case c == "" || mtx.IsVideoCodec(c):
		case c == "Opus" || c == "G711" || c == "G722" || c == "LPCM":
			return false
		default:
			audio = true
		}
	}
	return audio
}

type Hooks struct {
	Started     func(ctx context.Context, ch store.Channel, b *store.Broadcast)
	Ended       func(ctx context.Context, ch store.Channel, b *store.Broadcast)
	BudgetAlert func(ctx context.Context, percent int, used, budget int64)
}

type Options struct {
	PollEvery      time.Duration
	FlushEvery     time.Duration
	ReconcileEvery time.Duration
	// Grace is how long a channel may be offline before its broadcast ends.
	// Encoders drop and reconnect; a blip should not split one show into two
	// replays or send a second go-live email.
	Grace time.Duration
	// PresenceWindow is how recently a playback token must have fetched
	// something to count as watching. LL-HLS players poll several times a
	// second, so a short window is accurate.
	PresenceWindow time.Duration
	// MaxIPsPerViewer bounds how many addresses one playback token may be used
	// from at once, which is what stops a members-only URL being reposted.
	MaxIPsPerViewer int

	BudgetBytes int64
	HardCap     bool

	// For building MediaMTX path configuration.
	MTXSecret         string
	RecordDeleteAfter string
}

func (o *Options) defaults() {
	if o.PollEvery == 0 {
		o.PollEvery = 2 * time.Second
	}
	if o.FlushEvery == 0 {
		o.FlushEvery = 10 * time.Second
	}
	if o.ReconcileEvery == 0 {
		o.ReconcileEvery = 30 * time.Second
	}
	if o.Grace == 0 {
		o.Grace = 20 * time.Second
	}
	if o.PresenceWindow == 0 {
		o.PresenceWindow = 15 * time.Second
	}
	if o.MaxIPsPerViewer == 0 {
		o.MaxIPsPerViewer = 4
	}
	if o.RecordDeleteAfter == "" {
		o.RecordDeleteAfter = "0s"
	}
}

type Tracker struct {
	st    *store.Store
	mc    *mtx.Client
	log   *slog.Logger
	hooks Hooks
	opt   Options

	// Presence and egress are written by the playback proxy on every request.
	pmu       sync.Mutex
	viewers   map[int64]map[string]*viewer
	pendBytes map[int64]int64

	// Owned by the poll goroutine.
	states    map[int64]*chanState
	rtcLast   map[string]int64
	open      map[int64]*store.Broadcast
	recovered bool
	downSince time.Time
	lastPoll  time.Time
	monthKey  string
	monthUsed int64

	// Published state, read by request handlers.
	smu      sync.RWMutex
	status   map[int64]Status
	subs     map[int64]map[chan Status]struct{}
	exceeded atomic.Bool
	used     atomic.Int64

	reconcileNow chan struct{}
}

type viewer struct {
	last time.Time
	ips  map[string]time.Time
}

type chanState struct {
	ch           store.Channel
	live         bool
	b            *store.Broadcast
	offlineSince time.Time
	viewerSec    float64
	peak         int
	pub          Status
	lastPub      time.Time
}

func New(st *store.Store, mc *mtx.Client, log *slog.Logger, hooks Hooks, opt Options) *Tracker {
	opt.defaults()
	return &Tracker{
		st: st, mc: mc, log: log, hooks: hooks, opt: opt,
		viewers:      map[int64]map[string]*viewer{},
		pendBytes:    map[int64]int64{},
		states:       map[int64]*chanState{},
		rtcLast:      map[string]int64{},
		open:         map[int64]*store.Broadcast{},
		status:       map[int64]Status{},
		subs:         map[int64]map[chan Status]struct{}{},
		reconcileNow: make(chan struct{}, 1),
	}
}

// --- Called from request handlers -------------------------------------------

// Touch records that playback session sid fetched media for a channel from ip.
// It returns false when the session is being used from too many addresses.
func (t *Tracker) Touch(channelID int64, sid, ip string) bool {
	now := time.Now()
	t.pmu.Lock()
	defer t.pmu.Unlock()
	m := t.viewers[channelID]
	if m == nil {
		m = map[string]*viewer{}
		t.viewers[channelID] = m
	}
	v := m[sid]
	if v == nil {
		v = &viewer{ips: map[string]time.Time{}}
		m[sid] = v
	}
	v.last = now
	for addr, seen := range v.ips {
		if now.Sub(seen) > 2*time.Minute {
			delete(v.ips, addr)
		}
	}
	if _, known := v.ips[ip]; !known && len(v.ips) >= t.opt.MaxIPsPerViewer {
		return false
	}
	v.ips[ip] = now
	return true
}

// AddEgress records bytes delivered for a channel.
func (t *Tracker) AddEgress(channelID, n int64) {
	if n <= 0 {
		return
	}
	t.pmu.Lock()
	t.pendBytes[channelID] += n
	t.pmu.Unlock()
}

// EgressBlocked reports whether the monthly budget is spent and hard-capped.
func (t *Tracker) EgressBlocked() bool { return t.exceeded.Load() }

// MonthEgress returns bytes delivered this calendar month (UTC), as of the
// last flush.
func (t *Tracker) MonthEgress() int64 { return t.used.Load() }

func (t *Tracker) Budget() (bytes int64, hardCap bool) { return t.opt.BudgetBytes, t.opt.HardCap }

func (t *Tracker) Status(channelID int64) Status {
	t.smu.RLock()
	defer t.smu.RUnlock()
	return t.status[channelID]
}

// LiveCount returns how many channels are on air and the total audience.
func (t *Tracker) LiveCount() (channels, viewers int) {
	t.smu.RLock()
	defer t.smu.RUnlock()
	for _, s := range t.status {
		if s.Live {
			channels++
			viewers += s.Viewers
		}
	}
	return
}

// Subscribe delivers status changes for a channel until cancel is called.
// The channel holds only the latest status; slow readers skip intermediate
// states rather than blocking the tracker.
func (t *Tracker) Subscribe(channelID int64) (<-chan Status, func()) {
	c := make(chan Status, 1)
	t.smu.Lock()
	if t.subs[channelID] == nil {
		t.subs[channelID] = map[chan Status]struct{}{}
	}
	t.subs[channelID][c] = struct{}{}
	c <- t.status[channelID]
	t.smu.Unlock()
	return c, func() {
		t.smu.Lock()
		delete(t.subs[channelID], c)
		t.smu.Unlock()
	}
}

// Kick disconnects the channel's current publisher, if any.
func (t *Tracker) Kick(ctx context.Context, channelID int64) error {
	s := t.Status(channelID)
	if s.source.Type == "" {
		return nil
	}
	return t.mc.Kick(ctx, s.source)
}

// Reconcile asks the reconcile loop to run now (after a channel edit).
func (t *Tracker) Reconcile() {
	select {
	case t.reconcileNow <- struct{}{}:
	default:
	}
}

// --- Background loops -------------------------------------------------------

// Run polls until ctx is cancelled, then flushes pending counters.
func (t *Tracker) Run(ctx context.Context) {
	open, err := t.st.OpenBroadcasts(ctx)
	if err != nil {
		t.log.Error("load open broadcasts", "err", err)
	}
	for i := range open {
		t.open[open[i].ChannelID] = &open[i]
	}
	t.loadMonth(ctx, time.Now().UTC())

	go t.reconcileLoop(ctx)

	poll := time.NewTicker(t.opt.PollEvery)
	defer poll.Stop()
	t.lastPoll = time.Now()
	lastFlush := time.Now()
	t.poll(ctx, time.Now())
	for {
		select {
		case <-ctx.Done():
			// The server is shutting down; use a fresh context so the final
			// counters are not lost with the cancelled one.
			fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			t.flush(fctx, time.Now())
			cancel()
			return
		case now := <-poll.C:
			t.poll(ctx, now)
			if now.Sub(lastFlush) >= t.opt.FlushEvery {
				t.flush(ctx, now)
				lastFlush = now
			}
		}
	}
}

func (t *Tracker) reconcileLoop(ctx context.Context) {
	tick := time.NewTicker(t.opt.ReconcileEvery)
	defer tick.Stop()
	for {
		t.reconcile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-t.reconcileNow:
		}
	}
}

func (t *Tracker) reconcile(ctx context.Context) {
	chans, err := t.st.ListChannels(ctx)
	if err != nil {
		t.log.Error("reconcile: list channels", "err", err)
		return
	}
	desired := make(map[string]mtx.PathConf, len(chans))
	for i := range chans {
		desired[chans[i].MediaPath()] = PathConf(&chans[i], t.opt.MTXSecret, t.opt.RecordDeleteAfter)
		desired[chans[i].RTCPath()] = mtx.PathConf{RunOnDemand: mtx.Str(RTCCommand(&chans[i], t.opt.MTXSecret))}
	}
	if err := t.mc.Reconcile(ctx, desired, "live/", "rtc/"); err != nil {
		t.log.Warn("reconcile mediamtx paths", "err", err)
	}
}

// PathConf is the MediaMTX configuration for one channel's publish path.
func PathConf(ch *store.Channel, secret, deleteAfter string) mtx.PathConf {
	cmd := ""
	if ch.AudioRendition {
		cmd = AudioRenditionCommand(ch, secret)
	}
	return mtx.PathConf{
		Record:                mtx.Bool(ch.Record),
		RecordDeleteAfter:     mtx.Str(deleteAfter),
		RunOnAvailable:        mtx.Str(cmd),
		RunOnAvailableRestart: mtx.Bool(ch.AudioRendition),
	}
}

// AudioRenditionCommand is run by MediaMTX while a channel is live. It reads
// the stream over loopback RTSP and republishes the audio alone, as stereo AAC
// at the channel's bitrate, so listeners who only want sound download a tenth
// of the bytes. Audio is re-encoded rather than copied: sources with exotic
// channel layouts (5.1 with a PCE) otherwise reach players as garbled
// downmixes. MediaMTX owns the process lifetime, so it dies with the stream.
func AudioRenditionCommand(ch *store.Channel, secret string) string {
	kbps := ch.AudioKbps
	if kbps <= 0 {
		kbps = 128
	}
	base := loopback(secret)
	return fmt.Sprintf("ffmpeg -nostdin -hide_banner -loglevel error -rtsp_transport tcp -i %s%s "+
		"-map 0:a:0 -vn -ac 2 -ar 48000 -c:a aac -b:a %dk -f rtsp -rtsp_transport tcp %s%s",
		base, ch.MediaPath(), kbps, base, ch.AudioPath())
}

// RTCCommand makes a channel's WebRTC copy. WebRTC can't carry AAC, which OBS
// sends over RTMP, so real-time viewers of such a stream read this copy: the
// video passed through untouched, the audio converted to Opus. MediaMTX runs
// it on demand, only while someone watches in real-time mode.
func RTCCommand(ch *store.Channel, secret string) string {
	base := loopback(secret)
	return fmt.Sprintf("ffmpeg -nostdin -hide_banner -loglevel error -rtsp_transport tcp -i %s%s "+
		"-map 0:v? -c:v copy -map 0:a:0 -ac 2 -ar 48000 -c:a libopus -b:a 128k -f rtsp -rtsp_transport tcp %s%s",
		base, ch.MediaPath(), base, ch.RTCPath())
}

// loopback is the base URL of MediaMTX's RTSP server for the commands it runs
// for this process, with the internal credentials.
func loopback(secret string) string {
	return fmt.Sprintf("rtsp://%s:%s@127.0.0.1:$RTSP_PORT/", mtx.InternalUser, secret)
}

func (t *Tracker) poll(ctx context.Context, now time.Time) {
	dt := now.Sub(t.lastPoll).Seconds()
	t.lastPoll = now
	if dt < 0 || dt > 10 {
		dt = 0 // clock jump or a long stall; don't invent watch time
	}

	chans, err := t.st.ListChannels(ctx)
	if err != nil {
		t.log.Error("poll: list channels", "err", err)
		return
	}
	paths, err := t.mc.Paths(ctx)
	reachable := err == nil
	if !reachable {
		if t.downSince.IsZero() {
			t.downSince = now
			t.log.Warn("mediamtx unreachable", "err", err)
		}
		// A short outage keeps the last known state. A long one means the
		// media server is really down, and so is every stream on it.
		if now.Sub(t.downSince) < 30*time.Second {
			return
		}
		paths = nil
	} else if !t.downSince.IsZero() {
		t.log.Info("mediamtx reachable again", "after", now.Sub(t.downSince).Round(time.Second))
		t.downSince = time.Time{}
		t.Reconcile()
	}
	byName := make(map[string]*mtx.Path, len(paths))
	for i := range paths {
		byName[paths[i].Name] = &paths[i]
	}

	rtcViewers, rtcBytes := t.webrtcUsage(ctx, byName)

	// Snapshot presence under the lock, pruning sessions that went quiet.
	hlsViewers := map[int64]int{}
	t.pmu.Lock()
	for chID, m := range t.viewers {
		for sid, v := range m {
			if now.Sub(v.last) > t.opt.PresenceWindow {
				delete(m, sid)
			}
		}
		if len(m) == 0 {
			delete(t.viewers, chID)
			continue
		}
		hlsViewers[chID] = len(m)
	}
	t.pmu.Unlock()

	seen := map[int64]bool{}
	for i := range chans {
		ch := chans[i]
		seen[ch.ID] = true
		cs := t.states[ch.ID]
		if cs == nil {
			cs = &chanState{}
			t.states[ch.ID] = cs
		}
		cs.ch = ch

		p := byName[ch.MediaPath()]
		isLive := p != nil && p.IsAvailable()
		if isLive {
			cs.live, cs.offlineSince = true, time.Time{}
			if cs.b == nil {
				// Also retries a broadcast whose creation failed last tick.
				t.startBroadcast(ctx, cs, p, now)
			}
		} else {
			if cs.live {
				cs.live, cs.offlineSince = false, now
				t.Reconcile() // settings changed while live apply now
			}
			if cs.b != nil && !cs.offlineSince.IsZero() && now.Sub(cs.offlineSince) >= t.opt.Grace {
				t.endBroadcast(ctx, cs, cs.offlineSince)
			}
		}
		if isLive && cs.b != nil {
			hasVideo, tracks := p.HasVideo(), strings.Join(p.Codecs(), ", ")
			if hasVideo != cs.b.HasVideo || tracks != cs.b.Tracks {
				cs.b.HasVideo, cs.b.Tracks = hasVideo, tracks
				if err := t.st.UpdateBroadcastTracks(ctx, cs.b.ID, hasVideo, tracks); err != nil {
					t.log.Error("update broadcast tracks", "err", err)
				}
			}
		}

		audience := hlsViewers[ch.ID] + rtcViewers[ch.ID]
		if cs.b != nil {
			cs.viewerSec += float64(audience) * dt
			if audience > cs.peak {
				cs.peak = audience
			}
		}
		if n := rtcBytes[ch.ID]; n > 0 {
			t.AddEgress(ch.ID, n)
		}

		st := Status{Live: cs.live, Viewers: audience}
		if cs.live && cs.b != nil {
			since := cs.b.StartedAt
			st.Since, st.Broadcast, st.Video = &since, cs.b.ID, cs.b.HasVideo
			st.tracks = cs.b.Tracks
			if p.Source != nil {
				st.source = *p.Source
			}
			if ap := byName[ch.AudioPath()]; ap != nil && ap.IsAvailable() {
				st.Audio = true
			}
		}
		t.publish(ch.ID, cs, st, now)
	}

	// Broadcasts left open by a previous process whose channel did not come
	// back live: they ended while we were down, at their last recorded sighting.
	if !t.recovered && reachable {
		for chID, b := range t.open {
			if cs := t.states[chID]; cs != nil {
				cs.b = b
				t.endBroadcast(ctx, cs, b.LastSeenAt)
			} else if err := t.st.EndBroadcast(ctx, b.ID, b.LastSeenAt); err != nil {
				t.log.Error("end orphaned broadcast", "err", err)
			}
		}
		t.open = map[int64]*store.Broadcast{}
		t.recovered = true
	}

	for chID := range t.states {
		if !seen[chID] { // channel deleted
			delete(t.states, chID)
			t.smu.Lock()
			delete(t.status, chID)
			t.smu.Unlock()
		}
	}
}

// webrtcUsage counts WebRTC readers per channel and the bytes sent to them
// since the last poll. HLS egress is metered by the proxy itself; WebRTC media
// flows from MediaMTX directly to the viewer over UDP, so it is read here.
func (t *Tracker) webrtcUsage(ctx context.Context, byName map[string]*mtx.Path) (map[int64]int, map[int64]int64) {
	viewers, bytes := map[int64]int{}, map[int64]int64{}
	sessions, err := t.mc.WebRTCSessions(ctx)
	if err != nil {
		return viewers, bytes
	}
	idBySlug := map[string]int64{}
	for id, cs := range t.states {
		idBySlug[cs.ch.Slug] = id
	}
	seen := make(map[string]bool, len(sessions))
	for _, s := range sessions {
		seen[s.ID] = true
		_, slug, ok := strings.Cut(s.Path, "/")
		if !ok {
			continue
		}
		if p := byName[s.Path]; p != nil && p.Source != nil && p.Source.ID == s.ID {
			continue // this session is the WHIP publisher, not a viewer
		}
		if s.State == "publish" {
			continue
		}
		chID, ok := idBySlug[slug]
		if !ok {
			continue
		}
		viewers[chID]++
		sent := s.Sent()
		if prev := t.rtcLast[s.ID]; sent > prev {
			bytes[chID] += sent - prev
		}
		t.rtcLast[s.ID] = sent
	}
	for id := range t.rtcLast {
		if !seen[id] {
			delete(t.rtcLast, id)
		}
	}
	return viewers, bytes
}

func (t *Tracker) startBroadcast(ctx context.Context, cs *chanState, p *mtx.Path, now time.Time) {
	if ob := t.open[cs.ch.ID]; ob != nil {
		// Still live from before a restart of this process: same broadcast.
		cs.b = ob
		delete(t.open, cs.ch.ID)
		t.log.Info("resumed broadcast", "channel", cs.ch.Slug, "broadcast", ob.ID)
		return
	}
	src := ""
	if p.Source != nil {
		src = p.Source.Type
	}
	b, err := t.st.CreateBroadcast(ctx, store.BroadcastStart{
		ChannelID: cs.ch.ID,
		StartedAt: now.UTC().Truncate(time.Second),
		HasVideo:  p.HasVideo(),
		Tracks:    strings.Join(p.Codecs(), ", "),
		Source:    src,
		Recorded:  cs.ch.Record,
	})
	if err != nil {
		t.log.Error("create broadcast", "channel", cs.ch.Slug, "err", err)
		return
	}
	cs.b, cs.peak, cs.viewerSec = b, 0, 0
	t.log.Info("channel live", "channel", cs.ch.Slug, "broadcast", b.ID, "tracks", b.Tracks)
	if t.hooks.Started != nil {
		t.hooks.Started(ctx, cs.ch, b)
	}
}

func (t *Tracker) endBroadcast(ctx context.Context, cs *chanState, at time.Time) {
	b := cs.b
	cs.b = nil
	// Counters still pending belong to this broadcast; flush them first.
	t.flushBroadcast(ctx, cs, b, at)
	if err := t.st.EndBroadcast(ctx, b.ID, at); err != nil {
		t.log.Error("end broadcast", "broadcast", b.ID, "err", err)
		return
	}
	t.log.Info("channel offline", "channel", cs.ch.Slug, "broadcast", b.ID)
	if t.hooks.Ended != nil {
		if fresh, err := t.st.BroadcastByID(ctx, b.ID); err == nil {
			b = fresh
		}
		t.hooks.Ended(ctx, cs.ch, b)
	}
}

func (t *Tracker) publish(chID int64, cs *chanState, st Status, now time.Time) {
	prev := cs.pub
	changed := st.Live != prev.Live || st.Video != prev.Video || st.Audio != prev.Audio || st.Broadcast != prev.Broadcast
	// Viewer counts change constantly; push them at most every few seconds.
	if !changed && st.Viewers != prev.Viewers && now.Sub(cs.lastPub) >= 5*time.Second {
		changed = true
	}
	t.smu.Lock()
	defer t.smu.Unlock()
	// The readable copy is always current; only notifications are throttled.
	t.status[chID] = st
	if !changed {
		return
	}
	cs.pub, cs.lastPub = st, now
	for c := range t.subs[chID] {
		select {
		case <-c:
		default:
		}
		c <- st
	}
}

// --- Flushing counters ------------------------------------------------------

func (t *Tracker) flush(ctx context.Context, now time.Time) {
	day := now.UTC().Format("2006-01-02")
	if mk := now.UTC().Format("2006-01"); mk != t.monthKey {
		t.loadMonth(ctx, now.UTC())
	}

	t.pmu.Lock()
	pending := t.pendBytes
	t.pendBytes = map[int64]int64{}
	t.pmu.Unlock()

	var bs []store.BroadcastStats
	var us []store.UsageDelta
	var total int64
	for chID, cs := range t.states {
		n := pending[chID]
		delete(pending, chID)
		sec := int64(cs.viewerSec)
		cs.viewerSec -= float64(sec)
		if n > 0 || sec > 0 {
			us = append(us, store.UsageDelta{ChannelID: chID, Day: day, BytesOut: n, ViewerSeconds: sec})
			total += n
		}
		if cs.b != nil {
			last := now
			if !cs.live {
				last = cs.offlineSince
			}
			bs = append(bs, store.BroadcastStats{BroadcastID: cs.b.ID, LastSeenAt: last, PeakViewers: cs.peak,
				ViewerSeconds: sec, BytesOut: n})
		}
	}
	// Egress for channels the poller has not seen yet (or just deleted).
	for chID, n := range pending {
		us = append(us, store.UsageDelta{ChannelID: chID, Day: day, BytesOut: n})
		total += n
	}
	if err := t.st.FlushUsage(ctx, bs, us); err != nil {
		t.log.Error("flush usage", "err", err)
		// Put the bytes back so they are retried rather than lost.
		t.pmu.Lock()
		for _, u := range us {
			t.pendBytes[u.ChannelID] += u.BytesOut
		}
		t.pmu.Unlock()
		return
	}
	t.monthUsed += total
	t.used.Store(t.monthUsed)
	t.checkBudget(ctx, now)
}

// flushBroadcast writes a single broadcast's pending counters, used right
// before it is closed so its totals are final.
func (t *Tracker) flushBroadcast(ctx context.Context, cs *chanState, b *store.Broadcast, at time.Time) {
	sec := int64(cs.viewerSec)
	cs.viewerSec = 0
	t.pmu.Lock()
	n := t.pendBytes[cs.ch.ID]
	delete(t.pendBytes, cs.ch.ID)
	t.pmu.Unlock()
	err := t.st.FlushUsage(ctx,
		[]store.BroadcastStats{{BroadcastID: b.ID, LastSeenAt: at, PeakViewers: cs.peak, ViewerSeconds: sec, BytesOut: n}},
		[]store.UsageDelta{{ChannelID: cs.ch.ID, Day: time.Now().UTC().Format("2006-01-02"), ViewerSeconds: sec, BytesOut: n}})
	if err != nil {
		t.log.Error("flush broadcast", "err", err)
		t.AddEgress(cs.ch.ID, n)
	} else {
		t.monthUsed += n
		t.used.Store(t.monthUsed)
	}
	cs.peak = 0
}

func (t *Tracker) loadMonth(ctx context.Context, now time.Time) {
	t.monthKey = now.Format("2006-01")
	u, err := t.st.UsageSince(ctx, t.monthKey+"-01")
	if err != nil {
		t.log.Error("load monthly usage", "err", err)
		return
	}
	t.monthUsed = u.BytesOut
	t.used.Store(u.BytesOut)
	t.checkBudget(ctx, now)
}

func (t *Tracker) checkBudget(ctx context.Context, now time.Time) {
	budget := t.opt.BudgetBytes
	if budget <= 0 {
		t.exceeded.Store(false)
		return
	}
	used := t.monthUsed
	t.exceeded.Store(t.opt.HardCap && used >= budget)
	pct := int(used * 100 / budget)
	for _, threshold := range []int{80, 100} {
		if pct < threshold || t.hooks.BudgetAlert == nil {
			continue
		}
		key := fmt.Sprintf("alert:egress:%s:%d", t.monthKey, threshold)
		if won, err := t.st.ClaimSetting(ctx, key, now.Format(time.RFC3339)); err == nil && won {
			t.hooks.BudgetAlert(ctx, threshold, used, budget)
		}
	}
}
