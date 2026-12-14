package playback

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"freestage/internal/access"
	"freestage/internal/live"
	"freestage/internal/mtx"
	"freestage/internal/store"
)

const secret = "test-secret-0123456789abcdef"

func TestTokenRoundTrip(t *testing.T) {
	s := NewSigner([]byte("root secret"), time.Hour)
	tok := s.Sign(Claims{ChannelID: 7, UserID: 42, SID: "abc123"})
	c, err := s.Verify(tok, time.Now())
	if err != nil || c.ChannelID != 7 || c.UserID != 42 || c.SID != "abc123" {
		t.Fatalf("verify: %+v %v", c, err)
	}
	// Changing any part of the payload invalidates the MAC.
	forged := strings.Replace(tok, "7.42.", "8.42.", 1)
	if _, err := s.Verify(forged, time.Now()); err != ErrBadToken {
		t.Fatalf("forged channel: %v", err)
	}
	if _, err := s.Verify(tok, time.Now().Add(2*time.Hour)); err != ErrExpiredToken {
		t.Fatalf("expired: %v", err)
	}
	other := NewSigner([]byte("another secret"), time.Hour)
	if _, err := other.Verify(tok, time.Now()); err != ErrBadToken {
		t.Fatalf("other key: %v", err)
	}
}

func TestKeyMatchesEveryEncoderConvention(t *testing.T) {
	key := "K3yK3yK3y"
	for name, req := range map[string]authRequest{
		"rtmp query key":   {Query: "key=" + key},
		"rtmp user/pass":   {Query: "user=x&pass=" + key},
		"srt password":     {User: "publisher", Password: key},
		"whip bearer":      {Token: key},
		"query among more": {Query: "foo=bar&key=" + key},
	} {
		if !keyMatches(key, req) {
			t.Errorf("%s: should match", name)
		}
	}
	for name, req := range map[string]authRequest{
		"none":        {},
		"wrong":       {Query: "key=nope"},
		"prefix only": {Password: key[:4]},
	} {
		if keyMatches(key, req) {
			t.Errorf("%s: should not match", name)
		}
	}
}

func TestSafeNames(t *testing.T) {
	for _, ok := range []string{"index.m3u8", "video1_stream.m3u8", "seg12.mp4", "init.mp4"} {
		if !safeName(ok) {
			t.Errorf("%q should be allowed", ok)
		}
	}
	for _, bad := range []string{"", "..", "../x", ".hidden", "a/b", "a%2fb", "x?y"} {
		if safeName(bad) {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

type fixture struct {
	st      *store.Store
	proxy   *Proxy
	tracker *live.Tracker
	ch      *store.Channel
	members *store.Channel
	member  *store.User
	up      *httptest.Server
	seen    chan *http.Request
	// list is the playback server's answer to /list; empty means 404.
	list string
	// paths is the API's /v3/paths/list, for the tracker.
	paths atomic.Value
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	f := &fixture{st: st, seen: make(chan *http.Request, 16)}
	// A stand-in for MediaMTX's HLS, WebRTC and playback servers.
	f.paths.Store(`{"items":[]}`)
	f.up = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v3/") { // the API, polled by the tracker
			if r.URL.Path == "/v3/paths/list" {
				io.WriteString(w, f.paths.Load().(string))
			} else {
				io.WriteString(w, `{"items":[]}`)
			}
			return
		}
		f.seen <- r
		switch {
		case r.URL.Path == "/list":
			if f.list == "" {
				http.Error(w, `{"status":"error","error":"no recordings found"}`, http.StatusNotFound)
				return
			}
			io.WriteString(w, f.list)
		case strings.HasSuffix(r.URL.Path, "/whep") || strings.HasSuffix(r.URL.Path, "/whip"):
			w.Header().Set("Location", r.URL.Path+"/session-123")
			w.Header().Set("Set-Cookie", "mtx=1")
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, "v=0 answer")
		default:
			io.WriteString(w, "#EXTM3U\n0123456789")
		}
	}))
	t.Cleanup(f.up.Close)

	f.ch, _ = st.CreateChannel(ctx, store.ChannelInput{Slug: "open", Title: "Open", Access: store.AccessPublic,
		ChatMode: store.ChatOff, AudioKbps: 128}, "PUBLICKEY")
	f.members, _ = st.CreateChannel(ctx, store.ChannelInput{Slug: "vip", Title: "VIP", Access: store.AccessMembers,
		ChatMode: store.ChatOff, AudioKbps: 128}, "VIPKEY")
	f.member, _ = st.CreateUser(ctx, "m@example.com", "", "h", store.RoleMember)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	f.tracker = live.New(st, mtx.New(f.up.URL, secret), log, live.Hooks{}, live.Options{})
	p, err := NewProxy(secret, f.up.URL, f.up.URL, f.up.URL)
	if err != nil {
		t.Fatal(err)
	}
	p.Signer = NewSigner([]byte("root"), time.Hour)
	p.Store, p.Access, p.Live, p.Log = st, access.NewService(st), f.tracker, log
	p.ClientIP = func(r *http.Request) string { return r.RemoteAddr }
	f.proxy = p
	return f
}

func (f *fixture) mux() *http.ServeMux {
	m := http.NewServeMux()
	m.HandleFunc("GET /media/{token}/hls/{variant}/{file}", f.proxy.HLS)
	m.HandleFunc("/media/{token}/rtc/{variant}/{rest...}", f.proxy.WHEP)
	m.HandleFunc("GET /media/{token}/replay/{broadcast}", f.proxy.Replay)
	m.HandleFunc("/ingest/whip/{slug}", f.proxy.WHIP)
	m.HandleFunc("/ingest/whip/{slug}/{rest...}", f.proxy.WHIP)
	m.HandleFunc("POST /internal/mediamtx/auth", f.proxy.AuthHook)
	return m
}

func (f *fixture) token(ch *store.Channel, uid int64, sid string) string {
	return f.proxy.Signer.Sign(Claims{ChannelID: ch.ID, UserID: uid, SID: sid})
}

func do(h http.Handler, method, target, body string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.RemoteAddr = "203.0.113.5"
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestHLSProxyAuthorisesAndMeters(t *testing.T) {
	f := newFixture(t)
	h := f.mux()
	tok := f.token(f.ch, 0, "sid1")
	w := do(h, "GET", "/media/"+tok+"/hls/live/index.m3u8?_HLS_msn=4", "", map[string]string{
		"Cookie": "ks_session=secret", "Origin": "https://evil.example",
	})
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	up := <-f.seen
	if up.URL.Path != "/live/open/index.m3u8" || up.URL.RawQuery != "_HLS_msn=4" {
		t.Errorf("upstream path = %s?%s", up.URL.Path, up.URL.RawQuery)
	}
	if up.Header.Get("Authorization") != "Bearer "+secret {
		t.Errorf("upstream auth = %q, want the CDN secret", up.Header.Get("Authorization"))
	}
	if up.Header.Get("Cookie") != "" || up.Header.Get("Origin") != "" {
		t.Error("viewer cookies/origin must not reach MediaMTX")
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("CORS = %q", got)
	}
}

func TestHLSProxyRefuses(t *testing.T) {
	f := newFixture(t)
	h := f.mux()
	cases := map[string]string{
		"garbage token":          "/media/nope/hls/live/index.m3u8",
		"members channel, anon":  "/media/" + f.token(f.members, 0, "s") + "/hls/live/index.m3u8",
		"members channel, free":  "/media/" + f.token(f.members, f.member.ID, "s") + "/hls/live/index.m3u8",
		"audio when not enabled": "/media/" + f.token(f.ch, 0, "s") + "/hls/audio/index.m3u8",
		"unknown variant":        "/media/" + f.token(f.ch, 0, "s") + "/hls/secret/index.m3u8",
	}
	for name, target := range cases {
		if w := do(h, "GET", target, "", nil); w.Code < 400 {
			t.Errorf("%s: status %d, want refusal", name, w.Code)
		}
	}
	select {
	case r := <-f.seen:
		t.Fatalf("refused request reached upstream: %s", r.URL)
	default:
	}
}

func TestMembershipUnlocksProxy(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	tier, _ := f.st.CreateTier(ctx, &store.Tier{Name: "T", Rank: 1, MonthlyCents: 500, Currency: "usd"})
	f.st.GrantComp(ctx, f.member.ID, tier.ID, nil, "")
	w := do(f.mux(), "GET", "/media/"+f.token(f.members, f.member.ID, "s")+"/hls/live/index.m3u8", "", nil)
	if w.Code != 200 {
		t.Fatalf("member refused: %d", w.Code)
	}
}

func TestSharedTokenIsLimitedByAddress(t *testing.T) {
	f := newFixture(t)
	h := f.mux()
	tok := f.token(f.ch, 0, "shared")
	codes := []int{}
	for i := 0; i < 6; i++ {
		r := httptest.NewRequest("GET", "/media/"+tok+"/hls/live/index.m3u8", nil)
		r.RemoteAddr = "198.51.100." + string(rune('1'+i))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		codes = append(codes, w.Code)
	}
	if codes[3] != 200 || codes[4] != http.StatusTooManyRequests {
		t.Fatalf("codes = %v; want 4 addresses allowed, the 5th refused", codes)
	}
}

func TestWHEPRewritesSessionLocation(t *testing.T) {
	f := newFixture(t)
	tok := f.token(f.ch, 0, "s")
	w := do(f.mux(), "POST", "/media/"+tok+"/rtc/live/whep", "v=0 offer", map[string]string{"Content-Type": "application/sdp"})
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d", w.Code)
	}
	want := "/media/" + tok + "/rtc/live/whep/session-123"
	if got := w.Header().Get("Location"); got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}
	if w.Header().Get("Set-Cookie") != "" {
		t.Fatal("MediaMTX cookies must not reach the viewer")
	}
}

// A viewer's playback token must not reach any other part of MediaMTX's
// WebRTC server: POST .../whip there publishes.
func TestWHEPOnlyForwardsSignalling(t *testing.T) {
	f := newFixture(t)
	h := f.mux()
	tok := f.token(f.ch, 0, "s")
	base := "/media/" + tok + "/rtc/live/"
	for _, c := range []struct{ method, rest string }{
		{"POST", "whip"}, {"POST", "whep/session-123"}, {"PATCH", "whep"}, {"DELETE", "whip/session-123"},
		{"GET", ""}, {"GET", "whep"}, {"PUT", "whep"}, {"POST", "x/whep"},
	} {
		if w := do(h, c.method, base+c.rest, "v=0", nil); w.Code != http.StatusNotFound {
			t.Errorf("%s %s: status %d, want 404", c.method, c.rest, w.Code)
		}
	}
	select {
	case r := <-f.seen:
		t.Fatalf("refused request reached upstream: %s %s", r.Method, r.URL)
	default:
	}
	for _, c := range []struct{ method, rest string }{{"POST", "whep"}, {"PATCH", "whep/session-123"}, {"DELETE", "whep/session-123"}} {
		if w := do(h, c.method, base+c.rest, "v=0", nil); w.Code/100 != 2 {
			t.Errorf("%s %s: status %d", c.method, c.rest, w.Code)
		}
		up := <-f.seen
		if user, pass, _ := up.BasicAuth(); user != mtx.ViewerUser || pass != secret {
			t.Errorf("%s %s: upstream user %q, want the read-only viewer user", c.method, c.rest, user)
		}
	}
}

func TestWHIPRequiresStreamKey(t *testing.T) {
	f := newFixture(t)
	h := f.mux()
	if w := do(h, "POST", "/ingest/whip/open", "v=0", map[string]string{"Authorization": "Bearer wrong"}); w.Code != 401 {
		t.Fatalf("wrong key: %d", w.Code)
	}
	w := do(h, "POST", "/ingest/whip/open", "v=0", map[string]string{"Authorization": "Bearer PUBLICKEY"})
	if w.Code != http.StatusCreated {
		t.Fatalf("right key: %d", w.Code)
	}
	if got := w.Header().Get("Location"); got != "/ingest/whip/open/whip/session-123" {
		t.Fatalf("Location = %q", got)
	}
	<-f.seen
	// The keyless session calls stay on the session URL.
	for _, c := range []struct{ method, target string }{
		{"PATCH", "/ingest/whip/open/whep/session-123"}, {"DELETE", "/ingest/whip/open/whip"},
		{"POST", "/ingest/whip/open/whep"}, {"GET", "/ingest/whip/open/publish"},
	} {
		if w := do(h, c.method, c.target, "v=0", map[string]string{"Authorization": "Bearer PUBLICKEY"}); w.Code != http.StatusNotFound {
			t.Errorf("%s %s: status %d, want 404", c.method, c.target, w.Code)
		}
	}
	if w := do(h, "DELETE", "/ingest/whip/open/whip/session-123", "", nil); w.Code/100 != 2 {
		t.Errorf("session teardown: status %d", w.Code)
	}
}

func authHook(t *testing.T, h http.Handler, query string, req authRequest) int {
	t.Helper()
	b, _ := json.Marshal(req)
	return do(h, "POST", "/internal/mediamtx/auth?secret="+query, string(b), nil).Code
}

func TestAuthHook(t *testing.T) {
	f := newFixture(t)
	h := f.mux()
	ok := func(code int) bool { return code/100 == 2 }

	if ok(authHook(t, h, "wrong", authRequest{Action: "publish", Path: "live/open", Query: "key=PUBLICKEY"})) {
		t.Error("calls without the hook secret must be refused")
	}
	if !ok(authHook(t, h, secret, authRequest{Action: "publish", Path: "live/open", Query: "key=PUBLICKEY"})) {
		t.Error("publish with the right key should pass")
	}
	if ok(authHook(t, h, secret, authRequest{Action: "publish", Path: "live/open", Query: "key=VIPKEY"})) {
		t.Error("another channel's key must not work")
	}
	if ok(authHook(t, h, secret, authRequest{Action: "publish", Path: "live/nope", Query: "key=PUBLICKEY"})) {
		t.Error("unknown channel")
	}
	if ok(authHook(t, h, secret, authRequest{Action: "read", Path: "live/open", Query: "key=PUBLICKEY"})) {
		t.Error("direct reads are never allowed, even with a stream key")
	}
	if !ok(authHook(t, h, secret, authRequest{Action: "read", Path: "live/open", User: mtx.InternalUser, Password: secret})) {
		t.Error("the internal user may read")
	}
	if !ok(authHook(t, h, secret, authRequest{Action: "api", Token: secret})) {
		t.Error("the internal token may use the API")
	}
	for _, action := range []string{"read", "playback"} {
		if !ok(authHook(t, h, secret, authRequest{Action: action, Path: "live/open", User: mtx.ViewerUser, Password: secret})) {
			t.Errorf("the viewer user may %s", action)
		}
	}
	for _, action := range []string{"publish", "api"} {
		if ok(authHook(t, h, secret, authRequest{Action: action, Path: "live/open", User: mtx.ViewerUser, Password: secret})) {
			t.Errorf("the viewer user must not %s", action)
		}
	}

	until := time.Now().Add(time.Minute)
	f.st.SetPublishBlock(context.Background(), f.ch.ID, &until)
	if ok(authHook(t, h, secret, authRequest{Action: "publish", Path: "live/open", Query: "key=PUBLICKEY"})) {
		t.Error("a paused channel must refuse publishing")
	}
}

// next returns the next request that reached the upstream.
func (f *fixture) next(t *testing.T) *http.Request {
	t.Helper()
	select {
	case r := <-f.seen:
		return r
	case <-time.After(2 * time.Second):
		t.Fatal("expected another upstream request")
		return nil
	}
}

// recorded adds a finished, recorded broadcast to the public channel.
func (f *fixture) recorded(t *testing.T, start, end time.Time) *store.Broadcast {
	t.Helper()
	ctx := context.Background()
	b, err := f.st.CreateBroadcast(ctx, store.BroadcastStart{ChannelID: f.ch.ID, StartedAt: start, Recorded: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.EndBroadcast(ctx, b.ID, end); err != nil {
		t.Fatal(err)
	}
	return b
}

// upstreamGet returns the request the proxy made to the playback server's
// /get, after its /list lookup.
func (f *fixture) upstreamGet(t *testing.T) (list, get *http.Request) {
	t.Helper()
	list, get = f.next(t), f.next(t)
	if list.URL.Path != "/list" || get.URL.Path != "/get" {
		t.Fatalf("upstream requests = %s, %s; want /list then /get", list.URL.Path, get.URL.Path)
	}
	return list, get
}

// MediaMTX refuses a start time that falls in the gap after an earlier
// recording, so the replay must start exactly where its recording does.
func TestReplayStartsWhereTheRecordingDoes(t *testing.T) {
	f := newFixture(t)
	start := time.Date(2026, 10, 29, 18, 41, 12, 0, time.UTC)
	b := f.recorded(t, start, start.Add(130*time.Second))
	f.list = `[{"start":"2026-10-29T18:41:11.221139Z","duration":129.5,"url":"http://x/get"}]`

	w := do(f.mux(), "GET", "/media/"+f.token(f.ch, 0, "s")+"/replay/"+strconv.FormatInt(b.ID, 10), "", nil)
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	list, get := f.upstreamGet(t)
	lq, gq := list.URL.Query(), get.URL.Query()
	from, _ := time.Parse(time.RFC3339Nano, lq.Get("start"))
	to, _ := time.Parse(time.RFC3339Nano, lq.Get("end"))
	if lq.Get("path") != "live/open" || !from.Before(start) || !to.After(start.Add(130*time.Second)) {
		t.Errorf("list query = %v; want the channel path and a window around the broadcast", lq)
	}
	if gq.Get("start") != "2026-10-29T18:41:11.221139Z" || gq.Get("duration") != "129.5" {
		t.Errorf("get start=%s duration=%s; want the recording's own start and length", gq.Get("start"), gq.Get("duration"))
	}
}

// An encoder that reconnects within the grace period continues the same
// broadcast, but MediaMTX records two stretches and can't serve across the
// gap. Each stretch is a part of its own.
func TestReplayServesEachRecordedPart(t *testing.T) {
	f := newFixture(t)
	start := time.Date(2026, 10, 29, 18, 41, 12, 0, time.UTC)
	b := f.recorded(t, start, start.Add(130*time.Second))
	f.list = `[{"start":"2026-10-29T18:41:11.221139Z","duration":97.121},{"start":"2026-10-29T18:42:56.698852Z","duration":24.99}]`
	base := "/media/" + f.token(f.ch, 0, "s") + "/replay/" + strconv.FormatInt(b.ID, 10)

	if w := do(f.mux(), "GET", base+"?part=1", "", nil); w.Code != 200 {
		t.Fatalf("part 1: status %d", w.Code)
	}
	if _, get := f.upstreamGet(t); get.URL.Query().Get("start") != "2026-10-29T18:42:56.698852Z" {
		t.Errorf("part 1 start = %s, want the second stretch", get.URL.Query().Get("start"))
	}
	for _, q := range []string{"?part=2", "?part=-1", "?part=x"} {
		if w := do(f.mux(), "GET", base+q, "", nil); w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", q, w.Code)
		}
	}
}

// The recording is generated on the fly and can't be fetched by byte range,
// so the player seeks by asking for the part again from an offset: t seconds
// in, for the rest of the part.
func TestReplayStartsAtTheRequestedOffset(t *testing.T) {
	f := newFixture(t)
	start := time.Date(2026, 10, 29, 18, 41, 12, 0, time.UTC)
	b := f.recorded(t, start, start.Add(130*time.Second))
	f.list = `[{"start":"2026-10-29T18:41:11.25Z","duration":97.5},{"start":"2026-10-29T18:42:56.5Z","duration":24.75}]`
	base := "/media/" + f.token(f.ch, 0, "s") + "/replay/" + strconv.FormatInt(b.ID, 10)

	for _, c := range []struct{ query, start, duration string }{
		{"?t=30", "2026-10-29T18:41:41.25Z", "67.5"},
		{"?part=1&t=4.25", "2026-10-29T18:43:00.75Z", "20.5"},
		{"?t=0", "2026-10-29T18:41:11.25Z", "97.5"},
	} {
		if w := do(f.mux(), "GET", base+c.query, "", nil); w.Code != 200 {
			t.Fatalf("%s: status %d", c.query, w.Code)
		}
		_, get := f.upstreamGet(t)
		if q := get.URL.Query(); q.Get("start") != c.start || q.Get("duration") != c.duration {
			t.Errorf("%s: start=%s duration=%s, want %s and %s", c.query, q.Get("start"), q.Get("duration"), c.start, c.duration)
		}
	}
	for _, q := range []string{"?t=-1", "?t=97.5", "?t=200", "?t=x", "?t=NaN", "?part=1&t=24.75"} {
		if w := do(f.mux(), "GET", base+q, "", nil); w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", q, w.Code)
		}
	}
}

func TestReplayWithoutRecordingIsNotFound(t *testing.T) {
	f := newFixture(t)
	start := time.Date(2026, 10, 29, 18, 41, 12, 0, time.UTC)
	b := f.recorded(t, start, start.Add(time.Minute))
	w := do(f.mux(), "GET", "/media/"+f.token(f.ch, 0, "s")+"/replay/"+strconv.FormatInt(b.ID, 10), "", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", w.Code)
	}
	if r := f.next(t); r.URL.Path != "/list" {
		t.Fatalf("upstream %s", r.URL.Path)
	}
	select {
	case r := <-f.seen:
		t.Fatalf("nothing to fetch, but the proxy asked for %s", r.URL)
	default:
	}
}

// goLive puts ch on air with the given incoming codecs, as the tracker sees it.
func (f *fixture) goLive(t *testing.T, ch *store.Channel, codecs ...string) {
	t.Helper()
	tracks := []map[string]string{}
	for _, c := range codecs {
		tracks = append(tracks, map[string]string{"codec": c})
	}
	b, _ := json.Marshal(map[string]any{"items": []any{map[string]any{
		"name": ch.MediaPath(), "available": true, "tracks2": tracks,
		"source": map[string]string{"type": "rtmpConn", "id": "c1"},
	}}})
	f.paths.Store(string(b))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.tracker.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	for i := 0; !f.tracker.Status(ch.ID).Live; i++ {
		if i > 200 {
			t.Fatal("channel never went live")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// WebRTC can't carry AAC, which OBS sends over RTMP, so real-time viewers of
// an AAC stream read the channel's copy with Opus audio. Streams whose audio
// WebRTC can carry (WHIP sends Opus) are read as they are.
func TestWHEPReadsAnOpusCopyOfAACStreams(t *testing.T) {
	for _, c := range []struct {
		codecs []string
		want   string
	}{
		{[]string{"H264", "MPEG-4 Audio"}, "/rtc/open/whep"},
		{[]string{"Opus", "H264"}, "/live/open/whep"},
		{[]string{"H264"}, "/live/open/whep"},
	} {
		f := newFixture(t)
		f.goLive(t, f.ch, c.codecs...)
		tok := f.token(f.ch, 0, "s")
		w := do(f.mux(), "POST", "/media/"+tok+"/rtc/live/whep", "v=0 offer", map[string]string{"Content-Type": "application/sdp"})
		if w.Code != http.StatusCreated {
			t.Fatalf("%v: status %d", c.codecs, w.Code)
		}
		if up := f.next(t); up.URL.Path != c.want {
			t.Errorf("%v: upstream %s, want %s", c.codecs, up.URL.Path, c.want)
		}
		if got, want := w.Header().Get("Location"), "/media/"+tok+"/rtc/live/whep/session-123"; got != want {
			t.Errorf("%v: Location = %q, want %q", c.codecs, got, want)
		}
	}
}

// Real-time audio-only reads the same WebRTC source; the player asks for the
// audio track alone. The audio-only rendition is AAC, which WebRTC can't carry.
func TestRealTimeAudioOnlyReadsTheWebRTCSource(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.st.UpdateChannel(ctx, f.ch.ID, store.ChannelInput{Title: "Open", Access: store.AccessPublic, ChatMode: store.ChatOff,
		AudioRendition: true, AudioKbps: 128})
	f.goLive(t, f.ch, "H264", "MPEG-4 Audio")
	w := do(f.mux(), "POST", "/media/"+f.token(f.ch, 0, "s")+"/rtc/audio/whep", "v=0 offer", map[string]string{"Content-Type": "application/sdp"})
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d", w.Code)
	}
	if up := f.next(t); up.URL.Path != "/rtc/open/whep" {
		t.Errorf("upstream %s, want the Opus copy", up.URL.Path)
	}
}

// RTSP clients, like the ffmpeg that MediaMTX runs for renditions, first try
// without credentials and send them once refused. That first try is part of
// the handshake: refused quietly, and not counted as a failed attempt.
func TestRTSPCredentialChallengeIsQuiet(t *testing.T) {
	f := newFixture(t)
	var logs strings.Builder
	f.proxy.Log = slog.New(slog.NewTextHandler(&logs, nil))
	h := f.mux()
	for i := 0; i < 75; i++ { // 25 per path, past the limit of 20 failures
		path := []string{"audio/open", "rtc/open", "live/open"}[i%3]
		if code := authHook(t, h, secret, authRequest{Action: "publish", Path: path, Protocol: "rtsp", IP: "127.0.0.1"}); code != http.StatusUnauthorized {
			t.Fatalf("challenge: status %d, want 401 so the client sends its credentials", code)
		}
	}
	if logs.Len() != 0 {
		t.Errorf("the credential challenge was logged: %s", logs.String())
	}
	if publishFailures.Blocked("127.0.0.1") {
		t.Error("credential challenges must not count as failed attempts")
	}
	if code := authHook(t, h, secret, authRequest{Action: "publish", Path: "live/open", Protocol: "rtmp", Query: "key=nope", IP: "198.51.100.9"}); code != http.StatusUnauthorized || !strings.Contains(logs.String(), "wrong stream key") {
		t.Errorf("a wrong key should still be refused and logged (status %d)", code)
	}
}
