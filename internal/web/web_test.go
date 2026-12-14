package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"freestage/internal/access"
	"freestage/internal/billing"
	"freestage/internal/chat"
	"freestage/internal/config"
	"freestage/internal/live"
	"freestage/internal/mtx"
	"freestage/internal/playback"
	"freestage/internal/sealed"
	"freestage/internal/store"
	"freestage/internal/web/views"
)

type env struct {
	t   *testing.T
	srv *httptest.Server
	app *Server
	st  *store.Store
	// list is the playback server's answer to /list; empty means 404.
	list string
}

// newEnv starts a site on an in-memory database. opts adjust its config.
func newEnv(t *testing.T, opts ...func(*config.Config)) *env {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	e := &env{t: t, st: st}
	// A MediaMTX that is up but has nothing live.
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/list" {
			if e.list == "" {
				http.NotFound(w, r)
				return
			}
			io.WriteString(w, e.list)
			return
		}
		io.WriteString(w, `{"items":[]}`)
	}))
	t.Cleanup(media.Close)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	u, _ := url.Parse("http://example.test")
	cfg := &config.Config{PublicURL: u, Secret: []byte("0123456789abcdef0123456789abcdef"), InternalURL: "http://127.0.0.1:8080",
		MediaMTX: config.MediaMTX{Secret: "media-secret-0123456789abc"}, Ingest: config.Ingest{Host: "example.test", RTMPPort: 1935, SRTPort: 8890}}
	for _, o := range opts {
		o(cfg)
	}
	mc := mtx.New(media.URL, cfg.MediaMTX.Secret)
	acc := access.NewService(st)
	tracker := live.New(st, mc, log, live.Hooks{}, live.Options{})
	proxy, _ := playback.NewProxy(cfg.MediaMTX.Secret, media.URL, media.URL, media.URL)
	proxy.Signer = playback.NewSigner(cfg.Secret, time.Hour)
	proxy.Store, proxy.Access, proxy.Live, proxy.Log = st, acc, tracker, log

	app := &Server{Cfg: cfg, Store: st, Access: acc, MTX: mc, Log: log, Live: tracker, Proxy: proxy,
		Chat: &chat.Hub{Store: st, Access: acc, Log: log}, SetupCode: "SETUP123",
		Billing: &billing.Service{Store: st, Access: acc, Log: log, URL: cfg.URL, SettingsKey: sealed.Key(cfg.Secret)}}
	proxy.ClientIP = app.ClientIP
	if err := app.Init(); err != nil {
		t.Fatal(err)
	}
	e.srv = httptest.NewServer(app.Handler())
	t.Cleanup(e.srv.Close)
	e.app = app
	return e
}

// client is a browser-ish session with its own cookie jar.
func (e *env) client() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (e *env) get(c *http.Client, path string) (int, string, http.Header) {
	e.t.Helper()
	resp, err := c.Get(e.srv.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func (e *env) post(c *http.Client, path string, form url.Values) (int, string, http.Header) {
	e.t.Helper()
	resp, err := c.PostForm(e.srv.URL+path, form)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

// owner runs first-time setup and returns the owner's client.
func (e *env) owner() *http.Client {
	e.t.Helper()
	c := e.client()
	code, _, h := e.post(c, "/setup", url.Values{"code": {"setup123"}, "site_name": {"Night Radio"}, "name": {"Owner"},
		"email": {"owner@example.com"}, "password": {"correct horse battery"}})
	if code != http.StatusSeeOther || h.Get("Location") != "/studio" {
		e.t.Fatalf("setup: %d -> %q", code, h.Get("Location"))
	}
	return c
}

// moderator signs someone up, makes them a moderator and returns their client.
// The site must already have an owner.
func (e *env) moderator(name, email string) *http.Client {
	e.t.Helper()
	c := e.client()
	if code, _, _ := e.post(c, "/signup", url.Values{"name": {name}, "email": {email}, "password": {"a long enough pass"}}); code != http.StatusSeeOther {
		e.t.Fatalf("moderator signup: %d", code)
	}
	u, err := e.st.UserByEmail(context.Background(), email)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.st.SetRole(context.Background(), u.ID, store.RoleModerator); err != nil {
		e.t.Fatal(err)
	}
	return c
}

// Moderators moderate chat. They see what's on air and who's who by name, but
// not members' email addresses, money, the activity feed or recordings.
func TestModeratorsSeeChatToolsNotEmailsOrMoney(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	owner := e.owner()
	fanClient := e.client()
	e.post(fanClient, "/signup", url.Values{"name": {"Fan"}, "email": {"fan@example.com"}, "password": {"a long enough pass"}})
	fan, _ := e.st.UserByEmail(ctx, "fan@example.com")
	e.st.RecordPayment(ctx, store.Payment{InvoiceID: "in_1", UserID: &fan.ID, AmountCents: 500, Currency: "usd", PaidAt: time.Now()})
	e.st.AddNotification(ctx, "member_joined", "New Supporter member: fan@example.com", "/studio/members/"+itoa(fan.ID))
	e.post(e.client(), "/signup", url.Values{"email": {"jane.smith@example.com"}, "password": {"a long enough pass"}})
	unnamed, _ := e.st.UserByEmail(ctx, "jane.smith@example.com")
	mod := e.moderator("Mo", "mo@example.com")

	_, body, _ := e.get(mod, "/studio")
	if !strings.Contains(body, "On air") {
		t.Error("moderator dashboard should show what's on air")
	}
	for _, private := range []string{"fan@example.com", "Revenue", "MRR", "Recent payments", `href="/studio/activity"`, `href="/studio/broadcasts"`} {
		if strings.Contains(body, private) {
			t.Errorf("moderator dashboard shows %q", private)
		}
	}
	if _, body, _ := e.get(owner, "/studio"); !strings.Contains(body, "fan@example.com") || !strings.Contains(body, "Revenue") {
		t.Error("the owner's dashboard should still show payments and revenue")
	}

	_, body, _ = e.get(mod, "/studio/members")
	if !strings.Contains(body, ">Fan<") || strings.Contains(body, "fan@example.com") || strings.Contains(body, "owner@example.com") {
		t.Error("moderators should see members by name, without email addresses")
	}
	if strings.Contains(body, "jane.smith") || !strings.Contains(body, "Viewer "+itoa(unnamed.ID)) {
		t.Error("an account without a name should show to moderators as a viewer number, not part of its email")
	}
	if _, body, _ := e.get(mod, "/studio/members/"+itoa(unnamed.ID)); strings.Contains(body, "jane.smith") {
		t.Error("an unnamed member's page shows moderators part of the email address")
	}
	if _, body, _ := e.get(mod, "/studio/members?q=fan%40example"); strings.Contains(body, ">Fan<") {
		t.Error("moderators shouldn't be able to search by email address")
	}
	if _, body, _ := e.get(mod, "/studio/members?q=Fa"); !strings.Contains(body, ">Fan<") {
		t.Error("moderators should still find members by name")
	}
	if _, body, _ := e.get(owner, "/studio/members?q=fan%40example"); !strings.Contains(body, "fan@example.com") {
		t.Error("the owner should still find members by email")
	}

	member := "/studio/members/" + itoa(fan.ID)
	_, body, _ = e.get(mod, member)
	if !strings.Contains(body, "Ban from chat") || strings.Contains(body, "fan@example.com") {
		t.Error("a member's page should give moderators the chat ban, without the email address")
	}
	if code, _, _ := e.post(mod, member+"/chat-ban", url.Values{"days": {"1"}}); code != http.StatusSeeOther {
		t.Errorf("moderator chat ban: %d, want a redirect", code)
	}

	for _, path := range []string{"/studio/activity", "/studio/broadcasts"} {
		if code, _, _ := e.get(mod, path); code != http.StatusNotFound {
			t.Errorf("moderator %s: %d, want 404", path, code)
		}
		if code, _, _ := e.get(owner, path); code != http.StatusOK {
			t.Errorf("owner %s: %d, want 200", path, code)
		}
	}
}

// A hidden replay is the admins' to review; moderators get the same 404 as
// viewers.
func TestHiddenReplaysAreForAdminsOnly(t *testing.T) {
	e := newEnv(t)
	owner := e.owner()
	b := e.twoParts()
	e.st.SetReplayState(context.Background(), b.ID, store.ReplayHidden)
	mod := e.moderator("Mo", "mo@example.com")
	path := "/c/show/replay/" + itoa(b.ID)
	if code, _, _ := e.get(mod, path); code != http.StatusNotFound {
		t.Errorf("moderator, hidden replay: %d, want 404", code)
	}
	if code, _, _ := e.get(mod, "/studio/broadcasts/"+itoa(b.ID)+"/download"); code != http.StatusNotFound {
		t.Errorf("moderator, recording download: %d, want 404", code)
	}
	if code, _, _ := e.get(owner, path); code != http.StatusOK {
		t.Errorf("owner, hidden replay: %d, want 200", code)
	}
}

// Freestage Cloud emails a claim link that fills in the setup form.
func TestSetupFormPrefillsFromLink(t *testing.T) {
	e := newEnv(t)
	_, body, _ := e.get(e.client(), "/setup?code=ABCD2345&email=new%40example.com&site_name=Low+Tide+%3Cb%3E")
	for _, want := range []string{`name="code" value="ABCD2345"`, `value="new@example.com"`, `value="Low Tide &lt;b&gt;"`} {
		if !strings.Contains(body, want) {
			t.Errorf("setup form misses %s", want)
		}
	}
}

func TestFirstRunSetup(t *testing.T) {
	e := newEnv(t)
	c := e.client()
	if code, _, h := e.get(c, "/"); code != http.StatusSeeOther || h.Get("Location") != "/setup" {
		t.Fatalf("home before setup: %d %q", code, h.Get("Location"))
	}
	if code, body, _ := e.post(c, "/setup", url.Values{"code": {"WRONG"}, "email": {"x@example.com"}, "password": {"0123456789ab"}}); code != 422 ||
		!strings.Contains(body, "setup code is wrong") {
		t.Fatalf("wrong code accepted: %d", code)
	}
	owner := e.owner()
	code, body, _ := e.get(owner, "/studio")
	if code != 200 || !strings.Contains(body, "Night Radio") || !strings.Contains(body, "Get set up") {
		t.Fatalf("dashboard: %d", code)
	}
	// Setup is closed once an owner exists.
	if code, _, h := e.get(e.client(), "/setup"); code != http.StatusSeeOther || h.Get("Location") != "/login" {
		t.Fatalf("setup after owner: %d %q", code, h.Get("Location"))
	}
}

func TestStudioChannelFlowAndPages(t *testing.T) {
	e := newEnv(t)
	owner := e.owner()
	code, _, h := e.post(owner, "/studio/channels", url.Values{"slug": {"late-show"}, "title": {"The Late Show"},
		"access": {"public"}, "chat_mode": {"signed_in"}, "record": {"on"}, "audio_rendition": {"on"}, "audio_kbps": {"128"}})
	if code != http.StatusSeeOther || !strings.HasPrefix(h.Get("Location"), "/studio/channels/") {
		t.Fatalf("create channel: %d %q", code, h.Get("Location"))
	}
	chPath := h.Get("Location")
	ch, err := e.st.ChannelBySlug(context.Background(), "late-show")
	if err != nil {
		t.Fatal(err)
	}
	_, body, _ := e.get(owner, chPath)
	if !strings.Contains(body, "late-show?key="+ch.StreamKey) || !strings.Contains(body, "rtmp://example.test/live") {
		t.Fatal("channel page should show the RTMP server and stream key")
	}

	// Reserved and malformed addresses are refused.
	for _, slug := range []string{"Bad Slug", "studio", "-x"} {
		if code, _, _ := e.post(owner, "/studio/channels", url.Values{"slug": {slug}, "title": {"x"}, "access": {"public"}}); code != 422 {
			t.Errorf("slug %q: %d", slug, code)
		}
	}

	// Every studio page renders.
	member, _ := e.st.CreateUser(context.Background(), "fan@example.com", "Fan", "h", store.RoleMember)
	for _, p := range []string{"/studio", "/studio/channels", "/studio/channels/new", chPath, chPath + "/go-live",
		"/studio/broadcasts", "/studio/tiers", "/studio/tiers/new", "/studio/members", "/studio/members?q=fan",
		"/studio/members/" + itoa(member.ID), "/studio/settings", "/studio/activity", "/account"} {
		if code, body, _ := e.get(owner, p); code != 200 {
			t.Errorf("GET %s: %d %s", p, code, firstLine(body))
		}
	}

	// Public pages render for anonymous visitors.
	anon := e.client()
	for _, p := range []string{"/", "/c/late-show", "/embed/late-show", "/membership", "/login", "/signup", "/forgot", "/theme.css", "/robots.txt", "/healthz"} {
		if code, body, _ := e.get(anon, p); code != 200 {
			t.Errorf("GET %s: %d %s", p, code, firstLine(body))
		}
	}
	if code, _, _ := e.get(anon, "/no/such/page"); code != 404 {
		t.Errorf("unknown page: %d", code)
	}

	// Rotating the key changes it.
	e.post(owner, chPath+"/rotate-key", nil)
	ch2, _ := e.st.ChannelBySlug(context.Background(), "late-show")
	if ch2.StreamKey == ch.StreamKey {
		t.Fatal("stream key did not rotate")
	}
	if log, _ := e.st.AuditLog(context.Background(), 10, 0); len(log) < 2 {
		t.Fatalf("staff actions should be audited, got %d entries", len(log))
	}
}

func TestStudioIsHiddenFromMembers(t *testing.T) {
	e := newEnv(t)
	e.owner()
	c := e.client()
	if code, _, h := e.post(c, "/signup", url.Values{"email": {"fan@example.com"}, "password": {"a long enough pass"}, "name": {"Fan"}}); code != http.StatusSeeOther {
		t.Fatalf("signup: %d %v", code, h)
	}
	for _, p := range []string{"/studio", "/studio/settings", "/studio/channels/new"} {
		if code, _, _ := e.get(c, p); code != 404 {
			t.Errorf("member GET %s: %d, want 404", p, code)
		}
	}
	if code, _, h := e.get(e.client(), "/studio"); code != http.StatusSeeOther || !strings.HasPrefix(h.Get("Location"), "/login") {
		t.Errorf("anonymous studio: %d %q", code, h.Get("Location"))
	}
	// Signup queued a confirmation email.
	if mails, _ := e.st.DueMail(context.Background(), 10); len(mails) != 1 || !strings.Contains(mails[0].Body, "/verify/") {
		t.Fatalf("verification mail = %+v", mails)
	}
}

func TestLoginAndPasswordReset(t *testing.T) {
	e := newEnv(t)
	e.owner()
	c := e.client()
	if code, body, _ := e.post(c, "/login", url.Values{"email": {"owner@example.com"}, "password": {"wrong password!"}}); code != 401 ||
		!strings.Contains(body, "don&#39;t match") {
		t.Fatalf("bad login: %d", code)
	}
	e.post(c, "/forgot", url.Values{"email": {"owner@example.com"}})
	mails, _ := e.st.DueMail(context.Background(), 10)
	if len(mails) != 1 {
		t.Fatalf("reset mail not queued: %d", len(mails))
	}
	link := regexp.MustCompile(`/reset/\S+`).FindString(mails[0].Body)
	if code, _, h := e.post(c, link, url.Values{"password": {"a brand new password"}}); code != http.StatusSeeOther || h.Get("Location") != "/login" {
		t.Fatalf("reset: %d %q", code, h.Get("Location"))
	}
	if _, _, h := e.post(c, link, url.Values{"password": {"another new password"}}); h.Get("Location") != "/forgot" {
		t.Fatal("a reset link must only work once")
	}
	if code, _, h := e.post(c, "/login", url.Values{"email": {"OWNER@example.com"}, "password": {"a brand new password"}}); code != http.StatusSeeOther || h.Get("Location") != "/studio" {
		t.Fatalf("login with new password: %d %q", code, h.Get("Location"))
	}
}

func TestPlayTokenRespectsAccess(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.st.CreateChannel(ctx, store.ChannelInput{Slug: "free", Title: "Free", Access: store.AccessPublic, ChatMode: store.ChatOff, AudioKbps: 128}, "k1")
	e.st.CreateChannel(ctx, store.ChannelInput{Slug: "paid", Title: "Paid", Access: store.AccessMembers, ChatMode: store.ChatOff, AudioKbps: 128}, "k2")
	e.st.CreateChannel(ctx, store.ChannelInput{Slug: "hidden", Title: "Hidden", Access: store.AccessPrivate, ChatMode: store.ChatOff, AudioKbps: 128}, "k3")
	anon := e.client()

	code, body, _ := e.post(anon, "/api/channels/free/play", nil)
	var resp struct{ HLS, Replay string }
	json.Unmarshal([]byte(body), &resp)
	if code != 200 || !strings.HasPrefix(resp.HLS, "/media/") || !strings.HasSuffix(resp.HLS, "/hls/live/index.m3u8") {
		t.Fatalf("public token: %d %s", code, body)
	}
	if strings.Contains(body, "k1") {
		t.Fatal("the stream key must never appear in playback URLs")
	}
	if code, _, _ := e.post(anon, "/api/channels/paid/play", nil); code != 403 {
		t.Fatalf("members channel for anonymous: %d", code)
	}
	if code, _, _ := e.get(anon, "/c/hidden"); code != 404 {
		t.Fatalf("private channel page for anonymous: %d", code)
	}
	if code, _, _ := e.get(anon, "/c/paid"); code != 200 {
		t.Fatalf("members channel page should render its locked state: %d", code)
	}
}

func TestCrossOriginPostsAreRejected(t *testing.T) {
	e := newEnv(t)
	owner := e.owner()
	req, _ := http.NewRequest("POST", e.srv.URL+"/studio/settings", strings.NewReader("name=Pwned"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := owner.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site POST: %d, want 403", resp.StatusCode)
	}
	if s := e.app.siteSettings(context.Background()); s.Name == "Pwned" {
		t.Fatal("settings were changed by a cross-site request")
	}
}

func TestSafeNext(t *testing.T) {
	for _, ok := range []string{"/c/show", "/studio?x=1", "/account#billing"} {
		if safeNext(ok) != ok {
			t.Errorf("%q should be kept", ok)
		}
	}
	for _, bad := range []string{"", "c/show", "//evil.com", "/\\evil.com", "/\t/evil.com", "/\n/evil.com", "/x\\..\\evil", "https://evil.com"} {
		if got := safeNext(bad); got != "" {
			t.Errorf("%q should be refused, got %q", bad, got)
		}
	}
}

// Request bodies are capped, so a huge form can't pin memory or disk; an
// oversized setup post fails as if empty.
func TestRequestBodiesAreCapped(t *testing.T) {
	e := newEnv(t)
	form := url.Values{"code": {"setup123"}, "site_name": {"Night Radio"}, "name": {"Owner"},
		"email": {"owner@example.com"}, "password": {"correct horse battery"}, "pad": {strings.Repeat("x", 2<<20)}}
	if code, _, h := e.post(e.client(), "/setup", form); code == http.StatusSeeOther {
		t.Fatalf("oversized setup accepted: -> %q", h.Get("Location"))
	}
	e.owner() // a normal one still works
}

// The chat socket must upgrade through the full middleware chain, whose
// response writers wrap the connection.
func TestChatSocketUpgrades(t *testing.T) {
	e := newEnv(t)
	e.st.CreateChannel(context.Background(), store.ChannelInput{Slug: "talk", Title: "Talk", Access: store.AccessPublic,
		ChatMode: store.ChatSignedIn, AudioKbps: 128}, "k")
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(e.srv.URL, "http")+"/ws/chat/talk", nil)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial: %v (status %d)", err, status)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var hello struct{ Type string }
	if err := conn.ReadJSON(&hello); err != nil || hello.Type != "hello" {
		t.Fatalf("hello = %+v, %v", hello, err)
	}
}

func TestSecurityHeaders(t *testing.T) {
	e := newEnv(t)
	e.owner()
	_, _, h := e.get(e.client(), "/login")
	csp := h.Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "frame-ancestors 'self'") {
		t.Fatalf("CSP = %q", csp)
	}
	e.st.CreateChannel(context.Background(), store.ChannelInput{Slug: "x", Title: "X", Access: store.AccessPublic, ChatMode: store.ChatOff, AudioKbps: 128}, "k")
	if _, _, h := e.get(e.client(), "/embed/x"); !strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors *") {
		t.Fatal("the embed player must be frameable")
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// Pages must render with real data, not only their empty states: template
// errors on populated fields (methods, nil pointers) only show up then.
func TestPagesRenderWithData(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	owner := e.owner()
	// Payments "configured"; rendering makes no Stripe calls.
	e.app.Billing.SetClient(billing.NewStripeClient("sk_test_unused", "", e.app.Log))
	e.app.invalidateSite()

	tier, _ := e.st.CreateTier(ctx, &store.Tier{Name: "Supporter", Description: "Back the show", Perks: "Replays\nMembers chat",
		Rank: 1, MonthlyCents: 500, YearlyCents: 5000, Currency: "usd"})
	e.st.AddTierPrice(ctx, store.TierPrice{StripePriceID: "price_m", TierID: tier.ID, Interval: "month", AmountCents: 500, Currency: "usd", Active: true})
	tierID := tier.ID
	ch, _ := e.st.CreateChannel(ctx, store.ChannelInput{Slug: "vip", Title: "VIP Room", Description: "Para one.\n\nPara two.",
		Access: store.AccessMembers, RequiredTierID: &tierID, ChatMode: store.ChatMembers, Record: true, AudioRendition: true, AudioKbps: 64}, "key")
	e.st.CreateChannel(ctx, store.ChannelInput{Slug: "open", Title: "Open Mic", Access: store.AccessPublic, ChatMode: store.ChatSignedIn, AudioKbps: 128}, "key2")

	start := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	b, _ := e.st.CreateBroadcast(ctx, store.BroadcastStart{ChannelID: ch.ID, StartedAt: start, HasVideo: true, Tracks: "H264, MPEG-4 Audio", Recorded: true})
	e.st.FlushUsage(ctx, []store.BroadcastStats{{BroadcastID: b.ID, LastSeenAt: start.Add(time.Hour), PeakViewers: 12, ViewerSeconds: 7200, BytesOut: 3 << 30}},
		[]store.UsageDelta{{ChannelID: ch.ID, Day: time.Now().UTC().Format("2006-01-02"), BytesOut: 3 << 30, ViewerSeconds: 7200}})
	e.st.EndBroadcast(ctx, b.ID, start.Add(time.Hour))

	// A paying member, a comp member, a payment and some notifications.
	c := e.client()
	e.post(c, "/signup", url.Values{"email": {"fan@example.com"}, "password": {"a long enough pass"}, "name": {"Fan"}})
	fan, _ := e.st.UserByEmail(ctx, "fan@example.com")
	end := time.Now().Add(20 * 24 * time.Hour)
	e.st.SetStripeCustomer(ctx, fan.ID, "cus_1")
	e.st.UpsertStripeMembership(ctx, store.StripeMembership{UserID: fan.ID, TierID: tier.ID, SubscriptionID: "sub_1", PriceID: "price_m",
		Status: "active", Interval: "month", AmountCents: 500, Currency: "usd", CurrentPeriodEnd: &end, CancelAtPeriodEnd: true})
	guest, _ := e.st.CreateUser(ctx, "guest@example.com", "", "h", store.RoleMember)
	e.st.GrantComp(ctx, guest.ID, tier.ID, &end, "collaborator")
	e.st.RecordPayment(ctx, store.Payment{InvoiceID: "in_1", UserID: &fan.ID, AmountCents: 500, Currency: "usd", PaidAt: time.Now()})
	e.st.AddNotification(ctx, "member_joined", "New Supporter member: fan@example.com", "/studio/members/2")
	banned := time.Now().Add(time.Hour)
	e.st.SetChatBan(ctx, guest.ID, &banned)
	e.st.SetPublishBlock(ctx, ch.ID, &banned)

	replay := "/c/vip/replay/" + itoa(b.ID)
	for _, p := range []string{"/", "/membership", "/c/vip", "/c/open", replay, "/account"} {
		code, body, _ := e.get(c, p)
		if code != 200 {
			t.Errorf("member GET %s: %d %s", p, code, firstLine(body))
		}
	}
	if _, body, _ := e.get(c, "/membership"); !strings.Contains(body, "Members chat") || !strings.Contains(body, "Manage membership") {
		t.Error("membership page should list perks and offer management to the current member")
	}
	if _, body, _ := e.get(c, "/account"); !strings.Contains(body, "Supporter") || !strings.Contains(body, "Ends") {
		t.Error("account page should show the cancelling membership")
	}

	for _, p := range []string{"/studio", "/studio/channels", "/studio/channels/" + itoa(ch.ID), "/studio/broadcasts", "/studio/tiers",
		"/studio/tiers/" + itoa(tier.ID), "/studio/members", "/studio/members/" + itoa(fan.ID), "/studio/members/" + itoa(guest.ID),
		"/studio/activity", replay} {
		code, body, _ := e.get(owner, p)
		if code != 200 {
			t.Errorf("owner GET %s: %d %s", p, code, firstLine(body))
		}
	}
	if _, body, _ := e.get(owner, "/studio"); !strings.Contains(body, "$5") || !strings.Contains(body, "3.0 GB") {
		t.Error("dashboard should show MRR and delivered bytes")
	}

	// Anonymous visitors see the lock and the tiers that would unlock it.
	if _, body, _ := e.get(e.client(), "/c/vip"); !strings.Contains(body, "Members only") || !strings.Contains(body, "Supporter") {
		t.Error("locked channel page should explain how to get access")
	}
}

// htmxGet sends a request the way htmx does.
func (e *env) htmx(c *http.Client, method, path string, form url.Values, extra ...string) (int, string) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(form.Encode()))
	if method == "POST" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("HX-Request", "true")
	for i := 0; i+1 < len(extra); i += 2 {
		req.Header.Set(extra[i], extra[i+1])
	}
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestStudioHTMXFragments(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	owner := e.owner()
	ch, _ := e.st.CreateChannel(ctx, store.ChannelInput{Slug: "show", Title: "The Show", Access: store.AccessPublic,
		ChatMode: store.ChatOff, Record: true, AudioKbps: 128}, "key")
	e.st.CreateUser(ctx, "fan@example.com", "Fan", "h", store.RoleMember)

	// Only the studio loads htmx.
	if _, body, _ := e.get(owner, "/studio"); !strings.Contains(body, "/static/htmx.min.js?v=") || !strings.Contains(body, `name="htmx-config"`) {
		t.Error("studio pages should load htmx with its CSP-safe config")
	}
	if _, body, _ := e.get(owner, "/"); strings.Contains(body, "htmx") {
		t.Error("public pages don't need htmx")
	}

	// The dashboard's channel panel refreshes with the On-air figure out of band.
	code, body := e.htmx(owner, "GET", "/studio/live", nil)
	if code != 200 || !strings.Contains(body, `id="live-channels"`) || !strings.Contains(body, `hx-swap-oob="true"`) ||
		strings.Contains(body, "<html") || !strings.Contains(body, "The Show") {
		t.Fatalf("live fragment: %d %s", code, body)
	}

	// The channel status panel only swaps when the state changed.
	status := "/studio/channels/" + itoa(ch.ID) + "/status"
	if code, _ := e.htmx(owner, "GET", status+"?state=idle", nil); code != http.StatusNoContent {
		t.Fatalf("unchanged status: %d", code)
	}
	if code, body := e.htmx(owner, "GET", status+"?state=live", nil); code != 200 || !strings.Contains(body, "Waiting for signal") ||
		!strings.Contains(body, "state=idle") {
		t.Fatalf("changed status: %d %s", code, body)
	}

	// Member search answers with just the results, except for a history restore.
	if code, body := e.htmx(owner, "GET", "/studio/members?q=fan", nil); code != 200 || !strings.HasPrefix(strings.TrimSpace(body), `<div id="member-results">`) ||
		!strings.Contains(body, "fan@example.com") {
		t.Fatalf("member search: %d %s", code, body)
	}
	if _, body := e.htmx(owner, "GET", "/studio/members?q=fan", nil, "HX-History-Restore-Request", "true"); !strings.Contains(body, "<html") {
		t.Fatal("a history restore needs the whole page")
	}

	// Replay actions replace their row and report in the message area.
	start := time.Now().Add(-time.Hour).UTC()
	b, _ := e.st.CreateBroadcast(ctx, store.BroadcastStart{ChannelID: ch.ID, StartedAt: start, Recorded: true})
	e.st.EndBroadcast(ctx, b.ID, start.Add(30*time.Minute))
	row := "/studio/broadcasts/" + itoa(b.ID)
	code, body = e.htmx(owner, "POST", row, url.Values{"replay": {"hidden"}})
	if code != 200 || !strings.Contains(body, `id="broadcast-`+itoa(b.ID)+`"`) || !strings.Contains(body, ">Publish<") ||
		!strings.Contains(body, `id="flash"`) || strings.Contains(body, "<html") {
		t.Fatalf("hide replay: %d %s", code, body)
	}
	if b2, _ := e.st.BroadcastByID(ctx, b.ID); b2.ReplayState != store.ReplayHidden {
		t.Fatalf("replay state = %q", b2.ReplayState)
	}
	code, body = e.htmx(owner, "POST", row, url.Values{"replay": {"deleted"}})
	if code != 200 || strings.Contains(body, "<tr") || !strings.Contains(body, "Recording deleted.") {
		t.Fatalf("delete replay: %d %s", code, body)
	}
	// Without htmx the same form redirects back.
	if code, _, h := e.post(owner, row, url.Values{"title": {"Pilot"}}); code != http.StatusSeeOther || h.Get("Location") != "/studio/broadcasts" {
		t.Fatalf("plain post: %d %q", code, h.Get("Location"))
	}
}

// Prices are typed in major units and stored in the currency's minor units,
// which for a zero-decimal currency are the same.
func TestPricesFollowTheCurrency(t *testing.T) {
	for _, c := range []struct {
		in, currency string
		want         int64
	}{{"4.99", "usd", 499}, {"5", "eur", 500}, {"500", "jpy", 500}, {"¥1200", "jpy", 1200}} {
		if got, err := parseMoney(c.in, c.currency); err != nil || got != c.want {
			t.Errorf("parseMoney(%q, %s) = %d, %v; want %d", c.in, c.currency, got, err, c.want)
		}
	}
	for _, bad := range []string{"1,200", "1,200.50", "abc", "-5"} {
		if got, err := parseMoney(bad, "usd"); err == nil {
			t.Errorf("parseMoney(%q) = %d, want an error", bad, got)
		}
	}
	if got, _ := parseMoney("4,99", "eur"); got != 499 {
		t.Errorf("a decimal comma: got %d", got)
	}
	if got := views.Money(500, "jpy"); got != "¥500" {
		t.Errorf("Money(500, jpy) = %q", got)
	}
	in := billing.TierInput{Name: "T", Rank: 1, MonthlyCents: 99}
	if err := in.Validate("jpy"); err == nil || !strings.Contains(err.Error(), "at least 100") {
		t.Errorf("Validate(jpy) = %v", err)
	}
}

// The emailed unsubscribe link only asks; mail scanners fetch every link.
func TestUnsubscribeNeedsAConfirmingPost(t *testing.T) {
	e := newEnv(t)
	e.owner()
	ctx := context.Background()
	u, _ := e.st.CreateUser(ctx, "fan@example.com", "Fan", "h", store.RoleMember)
	e.st.UpdateUserProfile(ctx, u.ID, u.Name, true)
	link := strings.TrimPrefix(e.app.UnsubscribeURL(u.ID), "http://example.test")
	c := e.client()
	if code, body, _ := e.get(c, link); code != 200 || !strings.Contains(body, "Stop go-live emails?") {
		t.Fatalf("GET: %d", code)
	}
	if u2, _ := e.st.UserByID(ctx, u.ID); !u2.NotifyLive {
		t.Fatal("a GET unsubscribed the user")
	}
	if code, _, _ := e.post(c, link, nil); code != 200 {
		t.Fatalf("POST: %d", code)
	}
	if u2, _ := e.st.UserByID(ctx, u.ID); u2.NotifyLive {
		t.Fatal("the confirming POST didn't unsubscribe")
	}
	if code, _, _ := e.post(c, link+"x", nil); code != 404 {
		t.Fatalf("bad signature: %d", code)
	}
}

// A studio page left open after its session ends is sent to the login form,
// rather than having the login page swapped into its panels.
func TestExpiredSessionRedirectsHTMX(t *testing.T) {
	e := newEnv(t)
	req, _ := http.NewRequest("GET", e.srv.URL+"/studio/live", nil)
	req.Header.Set("HX-Request", "true")
	req.Header.Set("HX-Current-URL", e.srv.URL+"/studio/channels/3?tab=x")
	resp, err := e.client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("HX-Redirect"); resp.StatusCode != http.StatusNoContent || got != "/login?next=%2Fstudio%2Fchannels%2F3%3Ftab%3Dx" {
		t.Fatalf("status %d, HX-Redirect %q", resp.StatusCode, got)
	}
}

// /metrics is off without a token, even for a request from this host: a proxy
// here makes every visitor's connection local.
func TestMetricsNeedsAToken(t *testing.T) {
	e := newEnv(t)
	get := func(auth string) int {
		req, _ := http.NewRequest("GET", e.srv.URL+"/metrics", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := get(""); code != 404 {
		t.Fatalf("no token configured: %d, want 404", code)
	}
	e.app.Cfg.MetricsToken = "scrape-me"
	if code := get("Bearer wrong"); code != 401 {
		t.Fatalf("wrong token: %d", code)
	}
	if code := get("Bearer scrape-me"); code != 200 {
		t.Fatalf("right token: %d", code)
	}
}

// X-Forwarded-For is believed only from a trusted proxy, and read from the
// right past any further trusted proxies.
func TestClientIPTrustsOnlyProxies(t *testing.T) {
	ip := func(trust, peer, xff string) string {
		p, err := config.ParseTrustProxy(trust)
		if err != nil {
			t.Fatal(err)
		}
		s := &Server{Cfg: &config.Config{TrustProxy: p}}
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = peer + ":4321"
		for _, line := range strings.Split(xff, "\n") {
			if line != "" {
				r.Header.Add("X-Forwarded-For", line)
			}
		}
		return s.clientIP(r)
	}
	for _, c := range []struct{ trust, peer, xff, want string }{
		{"", "127.0.0.1", "1.2.3.4", "127.0.0.1"},
		{"true", "203.0.113.7", "1.2.3.4", "203.0.113.7"}, // a direct client can't claim another address
		{"true", "127.0.0.1", "1.2.3.4", "1.2.3.4"},
		{"true", "172.18.0.1", "9.9.9.9, 1.2.3.4, 10.0.0.2", "1.2.3.4"},
		{"true", "127.0.0.1", "", "127.0.0.1"},
		{"true", "127.0.0.1", "6.6.6.6\n203.0.113.9", "203.0.113.9"}, // a proxy that adds its own header line
		{"true", "127.0.0.1", "203.0.113.9:51234", "203.0.113.9"},    // a proxy that writes ports
		{"true", "127.0.0.1", "[2001:db8::1]:443", "2001:db8::1"},
		{"true", "127.0.0.1", "1.2.3.4, garbage", "127.0.0.1"},
		{"198.51.100.0/24", "198.51.100.5", "1.2.3.4", "1.2.3.4"},
		{"198.51.100.0/24", "127.0.0.1", "1.2.3.4", "127.0.0.1"},
	} {
		if got := ip(c.trust, c.peer, c.xff); got != c.want {
			t.Errorf("trust %q, peer %s, X-Forwarded-For %q: %s, want %s", c.trust, c.peer, c.xff, got, c.want)
		}
	}
	if _, err := config.ParseTrustProxy("yes please"); err == nil {
		t.Error("an unreadable FREESTAGE_TRUST_PROXY must be an error")
	}
}

// A client that stops sending its body is cut off once the body timeout
// passes, rather than holding the connection open.
func TestStalledBodyIsCutOff(t *testing.T) {
	e := newEnv(t)
	defer func(d time.Duration) { bodyTimeout = d }(bodyTimeout)
	bodyTimeout = 200 * time.Millisecond
	conn, err := net.Dial("tcp", strings.TrimPrefix(e.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	io.WriteString(conn, "POST /login HTTP/1.1\r\nHost: example.test\r\nContent-Type: application/x-www-form-urlencoded\r\n"+
		"Content-Length: 100000\r\n\r\nemail=a")
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadAll(conn); err != nil {
		t.Fatalf("connection still open after the body timeout: %v", err)
	}
}

// A chat ban from the studio reaches open chat sockets, which read the viewer
// through the access cache.
func TestStudioChatBanClearsTheViewerCache(t *testing.T) {
	e := newEnv(t)
	owner := e.owner()
	ctx := context.Background()
	fan, _ := e.st.CreateUser(ctx, "fan@example.com", "Fan", "h", store.RoleMember)
	if v, _ := e.app.Access.ViewerByID(ctx, fan.ID); v.User.ChatBannedUntil != nil {
		t.Fatal("banned before the ban")
	}
	if code, _, _ := e.post(owner, "/studio/members/"+itoa(fan.ID)+"/chat-ban", url.Values{"days": {"1"}}); code != http.StatusSeeOther {
		t.Fatalf("ban: %d", code)
	}
	if v, _ := e.app.Access.ViewerByID(ctx, fan.ID); v.User.ChatBannedUntil == nil {
		t.Fatal("the cached viewer still isn't banned")
	}
}

// One client can hold only so many chat sockets and live-status streams.
func TestLongLivedConnectionsAreCapped(t *testing.T) {
	e := newEnv(t)
	e.st.CreateChannel(context.Background(), store.ChannelInput{Slug: "show", Title: "Show", Access: store.AccessPublic,
		ChatMode: store.ChatSignedIn, AudioKbps: 128}, "k")
	e.app.Cfg.Limits.MaxConnections = 100
	e.app.conns.n = map[string]int{"127.0.0.1": connLimit}
	if code, _, _ := e.get(e.client(), "/api/channels/show/events"); code != http.StatusTooManyRequests {
		t.Fatalf("events over the per-client cap: %d", code)
	}
	if code, _, _ := e.get(e.client(), "/ws/chat/show"); code != http.StatusTooManyRequests {
		t.Fatalf("chat over the per-client cap: %d", code)
	}
	// The last fifth of the server's ceiling is kept for staff and members;
	// a free account is treated like a visitor. Streams that are accepted
	// stay open (until the test ends), so the counts are only set by hand
	// before any is.
	stream := func(c *http.Client) int {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+"/api/channels/show/events", nil)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp.StatusCode
	}
	owner := e.owner()
	ownerUser, _ := e.st.UserByEmail(context.Background(), "owner@example.com")
	fan := e.client()
	e.post(fan, "/signup", url.Values{"name": {"Fan"}, "email": {"fan@example.com"}, "password": {"correct horse battery"}})
	e.app.conns.n, e.app.conns.total = nil, 100
	if code := stream(owner); code != http.StatusTooManyRequests {
		t.Fatalf("events over the server's cap: %d", code)
	}
	e.app.conns.total = 80
	if code := stream(e.client()); code != http.StatusTooManyRequests {
		t.Fatalf("anonymous events past four fifths of the cap: %d", code)
	}
	if code := stream(fan); code != http.StatusTooManyRequests {
		t.Fatalf("a free account took a reserved slot: %d", code)
	}
	e.app.conns.n, e.app.conns.total = map[string]int{"user:" + itoa(ownerUser.ID): userConnLimit}, 0
	if code := stream(owner); code != http.StatusTooManyRequests {
		t.Fatalf("events over the per-account cap: %d", code)
	}
	e.app.conns.n, e.app.conns.total = nil, 80
	if code := stream(owner); code != http.StatusOK {
		t.Fatalf("staff were refused a reserved slot: %d", code)
	}
	if g := connGroups("::ffff:203.0.113.9"); g[0].key != "203.0.113.9" || len(g) != 1 {
		t.Fatalf("an IPv4-mapped client must count as IPv4: %v", g)
	}
	a, b, other := connGroups("2001:db8:1:2:aaaa::1"), connGroups("2001:db8:1:2:bbbb::9"), connGroups("2001:db8:1:3::1")
	if a[0] != b[0] || a[0] == other[0] || a[1] != other[1] {
		t.Fatalf("IPv6 clients must be grouped by /64 and /48: %v %v %v", a, b, other)
	}
}

// Re-entering the current password (to change email or password) is
// throttled like a login, so a stolen session can't guess it.
// resetLink asks for a password reset and returns the link it emailed.
func (e *env) resetLink(email string) string {
	e.t.Helper()
	e.post(e.client(), "/forgot", url.Values{"email": {email}})
	mails, _ := e.st.DueMail(context.Background(), 50)
	for i := len(mails) - 1; i >= 0; i-- {
		if link := regexp.MustCompile(`/reset/\S+`).FindString(mails[i].Body); link != "" {
			return link
		}
	}
	e.t.Fatal("no reset mail queued")
	return ""
}

// A reset link sent before the account changed its email or password still
// reaches whoever reads the old mailbox. Either change must void it.
func TestAccountChangesVoidResetLinks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		path   string
		values url.Values
	}{
		{"email change", "/account/email", url.Values{"email": {"new@example.com"}, "password": {"correct horse battery"}}},
		{"password change", "/account/password", url.Values{"current": {"correct horse battery"}, "password": {"a different password"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			owner := e.owner()
			link := e.resetLink("owner@example.com")
			if _, _, h := e.post(owner, tc.path, tc.values); h.Get("Location") != "/account" {
				t.Fatalf("%s: %q", tc.name, h.Get("Location"))
			}
			if _, _, h := e.post(e.client(), link, url.Values{"password": {"attacker's password"}}); h.Get("Location") != "/forgot" {
				t.Fatalf("an old reset link still worked after the %s", tc.name)
			}
		})
	}
}

func TestCurrentPasswordGuessesAreThrottled(t *testing.T) {
	e := newEnv(t)
	owner := e.owner()
	before, _ := e.st.UserByEmail(context.Background(), "owner@example.com")
	for i := 0; i < 10; i++ {
		e.post(owner, "/account/password", url.Values{"current": {"wrong guess"}, "password": {"another long password"}})
	}
	e.post(owner, "/account/password", url.Values{"current": {"correct horse battery"}, "password": {"another long password"}})
	if after, _ := e.st.UserByEmail(context.Background(), "owner@example.com"); after.PasswordHash != before.PasswordHash {
		t.Fatal("the password changed while attempts were throttled")
	}
}

// together sends n requests at the same moment and returns what each got
// back: its flash message if it set one, otherwise its body.
func (e *env) together(n int, send func(i int) (*http.Response, error)) []string {
	var wg sync.WaitGroup
	start := make(chan struct{})
	out := make([]string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := send(i)
			if err != nil {
				e.t.Error(err)
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			out[i] = string(b)
			for _, c := range resp.Cookies() {
				raw, err := base64.RawURLEncoding.DecodeString(c.Value)
				var f views.Flash
				if c.Name == flashCookie && err == nil && json.Unmarshal(raw, &f) == nil {
					out[i] = f.Msg
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	return out
}

func count(responses []string, substr string) int {
	n := 0
	for _, r := range responses {
		if strings.Contains(r, substr) {
			n++
		}
	}
	return n
}

// Guesses sent all at once must not each get a password check before the
// first failure is counted: the limit of 10 holds for a burst too, and every
// refused guess skips its 19 MiB hash.
func TestParallelLoginGuessesAreLimited(t *testing.T) {
	e := newEnv(t)
	got := e.together(30, func(i int) (*http.Response, error) {
		return http.PostForm(e.srv.URL+"/login", url.Values{"email": {fmt.Sprintf("guess%d@example.com", i)},
			"password": {"wrong password!"}})
	})
	if checked, refused := count(got, "don&#39;t match"), count(got, "Too many attempts"); checked != 10 || refused != 20 {
		t.Fatalf("%d guesses checked and %d refused; want 10 and 20", checked, refused)
	}
}

// A right password gives back the attempt it took, so signing in often from
// one address (an office, a household) never locks that address out.
func TestRightPasswordsDoNotCountTowardTheLimit(t *testing.T) {
	e := newEnv(t)
	e.owner()
	for i := 1; i <= 12; i++ {
		code, _, h := e.post(e.client(), "/login", url.Values{"email": {"owner@example.com"}, "password": {"correct horse battery"}})
		if code != http.StatusSeeOther || h.Get("Location") != "/studio" {
			t.Fatalf("login %d from one address: %d %q", i, code, h.Get("Location"))
		}
	}
}

// The password re-entered to change email or password is limited the same
// way: a burst of guesses from a stolen session gets 10 checks, not 30.
func TestParallelCurrentPasswordGuessesAreLimited(t *testing.T) {
	e := newEnv(t)
	owner := e.owner()
	got := e.together(30, func(int) (*http.Response, error) {
		return owner.PostForm(e.srv.URL+"/account/password", url.Values{"current": {"wrong guess"},
			"password": {"another long password"}})
	})
	if checked, refused := count(got, "current password is wrong"), count(got, "Too many attempts"); checked != 10 || refused != 20 {
		t.Fatalf("%d guesses checked and %d refused; want 10 and 20", checked, refused)
	}
}

// One IPv6 host usually holds a whole /64, so the per-address limits count
// the /64 rather than each address in it: rotating through it gains nothing.
// The neighbouring /64 is someone else and keeps its own allowance.
func TestRateLimitsCountAnIPv6HostAsOne(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.TrustProxy, _ = config.ParseTrustProxy("true") })
	post := func(path, from string, form url.Values) string {
		t.Helper()
		req, _ := http.NewRequest("POST", e.srv.URL+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Forwarded-For", from)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	guess := func(from string, i int) string {
		return post("/login", from, url.Values{"email": {fmt.Sprintf("guess%d@example.com", i)}, "password": {"wrong password!"}})
	}
	for i := 1; i <= 10; i++ {
		guess(fmt.Sprintf("2001:db8:1:1::%x", i), i)
	}
	if b := guess("2001:db8:1:1:ffff::1", 11); !strings.Contains(b, "Too many attempts") {
		t.Error("an 11th address in the same /64 got another login guess")
	}
	if b := guess("2001:db8:1:2::1", 12); !strings.Contains(b, "don&#39;t match") {
		t.Error("the neighbouring /64 was refused a login")
	}

	signup := func(from string, i int) string {
		return post("/signup", from, url.Values{"email": {fmt.Sprintf("new%d@example.com", i)}, "password": {"a long password"}})
	}
	for i := 1; i <= 5; i++ {
		signup(fmt.Sprintf("2001:db8:2:1::%x", i), i)
	}
	if b := signup("2001:db8:2:1:ffff::1", 6); !strings.Contains(b, "Too many accounts") {
		t.Error("a 6th address in the same /64 created another account")
	}
}

// Terms and a privacy policy written in the studio get their own pages,
// footer links and a consent line where people sign up or pay. Until they
// are written there is none of that: no empty pages.
func TestPolicyPagesFollowSettings(t *testing.T) {
	e := newEnv(t)
	// Payments "configured" and a tier on sale, so /membership offers to join.
	e.app.Billing.SetClient(billing.NewStripeClient("sk_test_unused", "", e.app.Log))
	e.st.CreateTier(context.Background(), &store.Tier{Name: "Fan", Rank: 1, MonthlyCents: 500, Currency: "usd"})
	owner := e.owner()
	visitor := e.client()
	save := func(terms, privacy string) {
		t.Helper()
		e.post(owner, "/studio/settings", url.Values{"name": {"Night Radio"}, "terms": {terms}, "privacy": {privacy}})
	}
	unwritten := func() {
		t.Helper()
		for _, path := range []string{"/terms", "/privacy"} {
			if code, _, _ := e.get(visitor, path); code != http.StatusNotFound {
				t.Errorf("%s answered %d before it was written", path, code)
			}
		}
		if _, body, _ := e.get(visitor, "/"); strings.Contains(body, `href="/terms"`) || strings.Contains(body, `href="/privacy"`) {
			t.Error("the footer links a policy that isn't written")
		}
		if _, body, _ := e.get(visitor, "/signup"); strings.Contains(body, "you agree") {
			t.Error("signup asks people to agree to terms that don't exist")
		}
	}
	unwritten()

	save("Cancel any time.\r\n\r\nRefunds within 14 days.", "We keep your email <and> nothing else.")
	if code, body, _ := e.get(visitor, "/terms"); code != http.StatusOK ||
		!strings.Contains(body, "<p>Cancel any time.</p>") || !strings.Contains(body, "<p>Refunds within 14 days.</p>") {
		t.Errorf("/terms: %d", code)
	}
	if code, body, _ := e.get(visitor, "/privacy"); code != http.StatusOK || !strings.Contains(body, "We keep your email &lt;and&gt; nothing else.") {
		t.Errorf("/privacy: %d", code)
	}
	if _, body, _ := e.get(visitor, "/"); !strings.Contains(body, `href="/terms"`) || !strings.Contains(body, `href="/privacy"`) {
		t.Error("the footer doesn't link the policies")
	}
	for _, path := range []string{"/signup", "/membership"} {
		if _, body, _ := e.get(visitor, path); !strings.Contains(body, "you agree") {
			t.Errorf("%s has no consent line", path)
		}
	}

	save(strings.Repeat("x", 50_001), "We keep your email.")
	if _, body, _ := e.get(visitor, "/terms"); !strings.Contains(body, "Cancel any time.") {
		t.Error("an oversized policy replaced the saved one")
	}

	save("", "")
	unwritten()
}

// twoParts is a broadcast whose encoder reconnected once: MediaMTX recorded
// it in two stretches.
func (e *env) twoParts() *store.Broadcast {
	e.t.Helper()
	ctx := context.Background()
	ch, err := e.st.CreateChannel(ctx, store.ChannelInput{Slug: "show", Title: "Show", Access: store.AccessPublic,
		ChatMode: store.ChatSignedIn, Record: true, AudioKbps: 128}, "key")
	if err != nil {
		e.t.Fatal(err)
	}
	start := time.Date(2026, 10, 29, 18, 41, 12, 0, time.UTC)
	b, _ := e.st.CreateBroadcast(ctx, store.BroadcastStart{ChannelID: ch.ID, StartedAt: start, Recorded: true})
	e.st.EndBroadcast(ctx, b.ID, start.Add(130*time.Second))
	e.list = `[{"start":"2026-10-29T18:41:11.221139Z","duration":97.121},{"start":"2026-10-29T18:42:56.698852Z","duration":24.99}]`
	return b
}

func TestReplayPageTellsThePlayerItsParts(t *testing.T) {
	e := newEnv(t)
	b := e.twoParts()
	code, body, _ := e.get(e.client(), "/c/show/replay/"+itoa(b.ID))
	if code != 200 || !strings.Contains(body, `data-parts="2"`) {
		t.Fatalf("replay page: %d, want the player to know there are 2 parts", code)
	}
	// The recording streams without a length, so the player learns the
	// timeline from the page: each part's duration, in order.
	if !strings.Contains(body, `data-durations="97.121,24.99"`) {
		t.Errorf("replay page doesn't give the player the parts' durations")
	}
}

// The player draws its own controls; the browser's built-in ones stay off.
func TestPlayerHasItsOwnControls(t *testing.T) {
	e := newEnv(t)
	b := e.twoParts()
	for _, path := range []string{"/c/show", "/c/show/replay/" + itoa(b.ID)} {
		_, body, _ := e.get(e.client(), path)
		video := regexp.MustCompile(`<video[^>]*>`).FindString(body)
		if video == "" || strings.Contains(video, "controls") {
			t.Errorf("%s: video element %q, want one without the built-in controls", path, video)
		}
		for _, control := range []string{`data-toggle`, `data-mute`, `data-fullscreen`} {
			if !strings.Contains(body, control) {
				t.Errorf("%s: no %s control", path, control)
			}
		}
	}
	_, live, _ := e.get(e.client(), "/c/show")
	_, replay, _ := e.get(e.client(), "/c/show/replay/"+itoa(b.ID))
	if !strings.Contains(live, "data-golive") || strings.Contains(live, "data-seek") {
		t.Errorf("live player: want a live button and no seek bar")
	}
	if !strings.Contains(replay, "data-seek") || strings.Contains(replay, "data-golive") {
		t.Errorf("replay player: want a seek bar and no live button")
	}
}

// "More from" under a replay lists the channel's other replays, never the one
// being watched.
func TestReplayPageListsOnlyOtherReplays(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	first := e.twoParts()
	start := first.StartedAt.Add(24 * time.Hour)
	second, _ := e.st.CreateBroadcast(ctx, store.BroadcastStart{ChannelID: first.ChannelID, StartedAt: start, Recorded: true})
	e.st.EndBroadcast(ctx, second.ID, start.Add(time.Hour))

	_, body, _ := e.get(e.client(), "/c/show/replay/"+itoa(first.ID))
	_, more, found := strings.Cut(body, "More from")
	if !found {
		t.Fatal("replay page has no 'More from' section")
	}
	if strings.Contains(more, "/c/show/replay/"+itoa(first.ID)+`"`) {
		t.Error("'More from' lists the replay being watched")
	}
	if !strings.Contains(more, "/c/show/replay/"+itoa(second.ID)+`"`) {
		t.Error("'More from' misses the channel's other replay")
	}
}

func TestDownloadOffersEachRecordedPart(t *testing.T) {
	e := newEnv(t)
	owner := e.owner()
	b := e.twoParts()
	path := "/studio/broadcasts/" + itoa(b.ID) + "/download"

	code, body, _ := e.get(owner, path)
	if code != 200 || !strings.Contains(body, path+"?part=0") || !strings.Contains(body, path+"?part=1") {
		t.Fatalf("download of a 2-part broadcast: %d, want a page linking both parts", code)
	}
	code, _, h := e.get(owner, path+"?part=1")
	if loc := h.Get("Location"); code != http.StatusSeeOther || !strings.HasPrefix(loc, "/media/") ||
		!strings.Contains(loc, "/replay/"+itoa(b.ID)+"?") || !strings.Contains(loc, "part=1") {
		t.Fatalf("part 1: %d -> %q, want a redirect to that part's file", code, loc)
	}
	if code, _, _ := e.get(owner, path+"?part=2"); code != http.StatusNotFound {
		t.Errorf("a part that doesn't exist: %d, want 404", code)
	}

	// One part, as almost every broadcast has, goes straight to the file.
	e.list = `[{"start":"2026-10-29T18:41:11.221139Z","duration":129.5}]`
	if code, _, h := e.get(owner, path); code != http.StatusSeeOther || !strings.HasPrefix(h.Get("Location"), "/media/") {
		t.Fatalf("single part: %d -> %q, want a redirect to the file", code, h.Get("Location"))
	}
}

// A site that never picked an accent gets the Freestage key blue, with white
// text on it.
func TestDefaultAccentIsKeyBlue(t *testing.T) {
	e := newEnv(t)
	if _, body, _ := e.get(e.client(), "/theme.css"); !strings.Contains(body, "--accent:#2346ff;--accent-ink:#ffffff") {
		t.Errorf("theme.css = %q, want the key blue accent with white text", body)
	}
}

// Primary buttons put text on the creator's accent colour, so the theme picks
// whichever text colour reads on it.
func TestThemeKeepsButtonTextReadable(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for accent, ink := range map[string]string{
		"#de9526": "#161412", // the default amber
		"#2d448b": "#ffffff", // a dark blue
		"#ffee00": "#161412",
		"#000000": "#ffffff",
		"#e5484d": "#161412", // a mid red: dark text still contrasts more
	} {
		e.st.SetSettings(ctx, map[string]string{"site.accent": accent})
		e.app.invalidateSite()
		if _, body, _ := e.get(e.client(), "/theme.css"); !strings.Contains(body, "--accent-ink:"+ink) {
			t.Errorf("accent %s: theme.css = %q, want --accent-ink:%s", accent, body, ink)
		}
	}
}

// The footer's "Freestage" link is the AGPL source offer: it points wherever
// the operator says the code lives, and without an address it is plain text.
func TestFooterLinksToTheSource(t *testing.T) {
	// Until the site has an owner every page redirects to /setup.
	e := newEnv(t, func(c *config.Config) { c.SourceURL = "https://git.example.org/me/freestage" })
	e.owner()
	_, body, _ := e.get(e.client(), "/")
	if !strings.Contains(body, `Streamed with <a href="https://git.example.org/me/freestage" rel="noopener">`) {
		t.Fatal("footer doesn't link to the configured source")
	}
	plain := newEnv(t)
	plain.owner()
	_, body, _ = plain.get(plain.client(), "/")
	if !strings.Contains(body, `Streamed with <span class="wordmark"`) || strings.Contains(body, "github.com") {
		t.Fatal("footer without a source address should be plain text")
	}
}

// stripeFake answers the Stripe calls the Payments panel leads to.
type stripeFake struct {
	mu    sync.Mutex
	calls []string
	subs  []map[string]any
	n     int
}

func (f *stripeFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r.ParseForm()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	f.n++
	w.Header().Set("Content-Type", "application/json")
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch p := r.URL.Path; {
	case p == "/v1/account":
		acct := map[string]string{"sk_test_good": "acct_1", "sk_live_good": "acct_1", "sk_test_other": "acct_2"}[key]
		if acct == "" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"Invalid API Key provided"}}`)
			return
		}
		fmt.Fprintf(w, `{"id":%q,"object":"account"}`, acct)
	case p == "/v1/subscriptions":
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "url": p, "has_more": false, "data": append([]map[string]any{}, f.subs...)})
	case p == "/v1/products" && r.Method == "POST":
		fmt.Fprintf(w, `{"id":"prod_new%d"}`, f.n)
	case p == "/v1/prices" && r.Method == "POST":
		fmt.Fprintf(w, `{"id":"price_new%d","unit_amount":%s,"currency":%q}`, f.n, r.Form.Get("unit_amount"), r.Form.Get("currency"))
	case strings.HasPrefix(p, "/v1/webhook_endpoints/") && r.Method == "DELETE":
		fmt.Fprintf(w, `{"id":%q,"deleted":true}`, strings.TrimPrefix(p, "/v1/webhook_endpoints/"))
	default:
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"message":"unhandled"}}`)
	}
}

func (f *stripeFake) called(call string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == call {
			return true
		}
	}
	return false
}

// stripe points the site's Stripe calls at a fake.
func (e *env) stripe() *stripeFake {
	f := &stripeFake{}
	srv := httptest.NewServer(f)
	e.t.Cleanup(srv.Close)
	e.app.Billing.APIBase = srv.URL
	return f
}

// admin signs someone up as an admin. The site must already have an owner.
func (e *env) admin(email string) *http.Client {
	e.t.Helper()
	c := e.moderator("Admin", email)
	u, _ := e.st.UserByEmail(context.Background(), email)
	if err := e.st.SetRole(context.Background(), u.ID, store.RoleAdmin); err != nil {
		e.t.Fatal(err)
	}
	return c
}

func TestOwnerSavesStripeKeyWithoutRestart(t *testing.T) {
	e := newEnv(t)
	fake := e.stripe()
	ctx := context.Background()
	owner := e.owner()
	_, body, _ := e.get(owner, "/studio/settings")
	if !strings.Contains(body, "Payments are off") || !strings.Contains(body, `name="key"`) || !strings.Contains(body, "Save key") {
		t.Fatalf("settings before a key:\n%s", body)
	}
	if _, body, _ = e.get(owner, "/"); strings.Contains(body, `href="/membership"`) {
		t.Fatal("membership link shown without payments")
	}

	code, _, h := e.post(owner, "/studio/settings/stripe", url.Values{"key": {" sk_test_good "}})
	if code != http.StatusSeeOther || h.Get("Location") != "/studio/settings" {
		t.Fatalf("save: %d -> %q", code, h.Get("Location"))
	}
	if !e.app.Billing.Enabled() {
		t.Fatal("payments still off after saving a key")
	}
	kv, _ := e.st.Settings(ctx)
	for k, v := range kv {
		if strings.Contains(v, "sk_test_good") {
			t.Fatalf("key stored in plain text under %s", k)
		}
	}
	if got, err := sealed.Open(sealed.Key(e.app.Cfg.Secret), kv["stripe.secret_key"]); err != nil || got != "sk_test_good" {
		t.Fatalf("sealed key = %q, %v", got, err)
	}
	if kv["stripe.account_id"] != "acct_1" || kv["stripe.livemode"] != "0" {
		t.Fatalf("account = %q, mode = %q", kv["stripe.account_id"], kv["stripe.livemode"])
	}
	if !fake.called("GET /v1/subscriptions") {
		t.Fatal("saving a key should resync memberships")
	}
	_, body, _ = e.get(owner, "/studio/settings")
	if !strings.Contains(body, "Connected to Stripe, test mode, account") || !strings.Contains(body, "acct_1") ||
		!strings.Contains(body, "Remove key") || !strings.Contains(body, "Last resync") || strings.Contains(body, "sk_test_good") {
		t.Fatalf("settings after saving:\n%s", body)
	}
	if _, body, _ = e.get(owner, "/"); !strings.Contains(body, `href="/membership"`) {
		t.Fatal("membership link missing once payments are on")
	}
	if log, _ := e.st.AuditLog(ctx, 5, 0); len(log) == 0 || log[0].Action != "stripe.key_save" || strings.Contains(log[0].Detail, "sk_") {
		t.Fatalf("audit = %+v", log)
	}
}

func TestInvalidStripeKeyIsRefused(t *testing.T) {
	e := newEnv(t)
	e.stripe()
	owner := e.owner()
	for key, want := range map[string]string{
		"sk_test_wrong": "Stripe didn&#39;t accept that key",
		"pk_test_abc":   "That isn&#39;t a Stripe secret key",
	} {
		code, body, _ := e.post(owner, "/studio/settings/stripe", url.Values{"key": {key}})
		if code != http.StatusUnprocessableEntity || !strings.Contains(body, want) || strings.Contains(body, key) {
			t.Fatalf("%s: %d\n%s", key, code, body)
		}
	}
	kv, _ := e.st.Settings(context.Background())
	if kv["stripe.secret_key"] != "" || e.app.Billing.Enabled() {
		t.Fatal("a refused key was stored")
	}
}

func TestEnvStripeKeyWins(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Stripe.SecretKey = "sk_test_fromenv" })
	e.stripe()
	owner := e.owner()
	_, body, _ := e.get(owner, "/studio/settings")
	if !strings.Contains(body, "Set by the server (<code>STRIPE_SECRET_KEY</code>)") || strings.Contains(body, `name="key"`) {
		t.Fatalf("settings with the env key:\n%s", body)
	}
	for _, path := range []string{"/studio/settings/stripe", "/studio/settings/stripe/remove"} {
		if code, _, _ := e.post(owner, path, url.Values{"key": {"sk_test_good"}}); code != http.StatusNotFound {
			t.Fatalf("%s with the env key: %d", path, code)
		}
	}
	if kv, _ := e.st.Settings(context.Background()); kv["stripe.secret_key"] != "" {
		t.Fatal("key saved over the env key")
	}
}

func TestOnlyTheOwnerChangesTheStripeKey(t *testing.T) {
	e := newEnv(t)
	e.stripe()
	owner := e.owner()
	e.post(owner, "/studio/settings/stripe", url.Values{"key": {"sk_test_good"}})
	admin := e.admin("admin@example.com")
	_, body, _ := e.get(admin, "/studio/settings")
	if !strings.Contains(body, "Connected to Stripe") || strings.Contains(body, `name="key"`) || strings.Contains(body, "Remove key") ||
		!strings.Contains(body, "Resync with Stripe") {
		t.Fatalf("admin's settings:\n%s", body)
	}
	for _, path := range []string{"/studio/settings/stripe", "/studio/settings/stripe/remove", "/studio/settings/stripe/switch",
		"/studio/settings/stripe/resync-force"} {
		if code, _, _ := e.post(admin, path, url.Values{"key": {"sk_test_other"}, "confirm": {"1"}}); code != http.StatusNotFound {
			t.Fatalf("admin %s: %d", path, code)
		}
	}
	if code, _, h := e.post(admin, "/studio/settings/stripe/resync", nil); code != http.StatusSeeOther || h.Get("Location") != "/studio/settings" {
		t.Fatalf("admin resync: %d %q", code, h.Get("Location"))
	}
	if kv, _ := e.st.Settings(context.Background()); kv["stripe.account_id"] != "acct_1" || !e.app.Billing.Enabled() {
		t.Fatal("an admin changed the key")
	}
}

func TestSaveKeyAsksBeforeSwitchingMode(t *testing.T) {
	e := newEnv(t)
	e.stripe()
	ctx := context.Background()
	owner := e.owner()
	// Tiers and a member made with the test-mode key.
	e.st.SetSettings(ctx, map[string]string{"stripe.account_id": "acct_1", "stripe.livemode": "0"})
	tier, _ := e.st.CreateTier(ctx, &store.Tier{Name: "Supporter", Rank: 1, MonthlyCents: 500, Currency: "usd", StripeProductID: "prod_old"})
	e.st.AddTierPrice(ctx, store.TierPrice{StripePriceID: "price_old", TierID: tier.ID, Interval: "month", AmountCents: 500, Currency: "usd", Active: true})
	fan, _ := e.st.CreateUser(ctx, "fan@example.com", "", "h", store.RoleMember)
	e.st.SetStripeCustomer(ctx, fan.ID, "cus_old")
	e.st.UpsertStripeMembership(ctx, store.StripeMembership{UserID: fan.ID, TierID: tier.ID, SubscriptionID: "sub_old",
		PriceID: "price_old", Status: "active", Interval: "month", AmountCents: 500, Currency: "usd"})

	code, body, _ := e.post(owner, "/studio/settings/stripe", url.Values{"key": {"sk_live_good"}})
	if code != http.StatusConflict || !strings.Contains(body, "This key is for another account or mode.") ||
		!strings.Contains(body, "or Stripe keeps billing them") ||
		!strings.Contains(body, `name="confirm_switch"`) || strings.Contains(body, "sk_live_good") {
		t.Fatalf("switch without confirmation: %d\n%s", code, body)
	}
	if kv, _ := e.st.Settings(ctx); kv["stripe.secret_key"] != "" || e.app.Billing.Enabled() {
		t.Fatal("key stored before the switch was confirmed")
	}

	code, _, _ = e.post(owner, "/studio/settings/stripe", url.Values{"key": {"sk_live_good"}, "confirm_switch": {"1"}})
	if code != http.StatusSeeOther {
		t.Fatalf("confirmed switch: %d", code)
	}
	tier, _ = e.st.TierByID(ctx, tier.ID)
	price, err := e.st.ActiveTierPrice(ctx, tier.ID, "month")
	if tier.StripeProductID == "prod_old" || tier.StripeProductID == "" || err != nil || price.StripePriceID == "price_old" {
		t.Fatalf("tier not recreated: %+v %+v %v", tier, price, err)
	}
	if _, err := e.st.ActiveMembership(ctx, fan.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("membership missing on the new account still active: %v", err)
	}
	if kv, _ := e.st.Settings(ctx); kv["stripe.livemode"] != "1" {
		t.Fatalf("mode = %q", kv["stripe.livemode"])
	}
}

func TestRemoveKeyTurnsPaymentsOff(t *testing.T) {
	e := newEnv(t)
	fake := e.stripe()
	ctx := context.Background()
	owner := e.owner()
	e.post(owner, "/studio/settings/stripe", url.Values{"key": {"sk_test_good"}})
	e.st.SetSettings(ctx, map[string]string{"stripe.webhook_id": "we_1"})

	code, _, h := e.post(owner, "/studio/settings/stripe/remove", nil)
	if code != http.StatusSeeOther || h.Get("Location") != "/studio/settings" {
		t.Fatalf("remove: %d %q", code, h.Get("Location"))
	}
	if e.app.Billing.Enabled() {
		t.Fatal("payments still on")
	}
	if !fake.called("DELETE /v1/webhook_endpoints/we_1") {
		t.Fatal("the registered webhook endpoint wasn't deleted")
	}
	kv, _ := e.st.Settings(ctx)
	if kv["stripe.secret_key"] != "" || kv["stripe.webhook_id"] != "" {
		t.Fatalf("settings after removal: %v", kv)
	}
	if _, body, _ := e.get(owner, "/studio/settings"); !strings.Contains(body, "Payments are off") {
		t.Fatal("panel doesn't say payments are off")
	}
}

func TestUnreadableStoredKeyMeansPaymentsOff(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	owner := e.owner()
	other, _ := sealed.Seal(sealed.Key([]byte("another-instance-secret-0123456789")), "sk_test_good")
	e.st.SetSettings(ctx, map[string]string{"stripe.secret_key": other, "stripe.account_id": "acct_1", "stripe.livemode": "0"})
	if key, readable := e.app.Billing.StoredKey(ctx); key != "" || readable {
		t.Fatalf("StoredKey = %q, %v", key, readable)
	}
	if e.app.Billing.Enabled() {
		t.Fatal("payments on with an unreadable key")
	}
	_, body, _ := e.get(owner, "/studio/settings")
	if !strings.Contains(body, "The saved Stripe key can't be read") || !strings.Contains(body, `name="key"`) {
		t.Fatalf("settings with an unreadable key:\n%s", body)
	}
}

func TestBroadcastsShowRecordingStorage(t *testing.T) {
	dir := t.TempDir()
	e := newEnv(t, func(c *config.Config) { c.RecordingsDir = dir; c.Limits.RecordingMaxGB = 50 })
	owner := e.owner()
	os.MkdirAll(filepath.Join(dir, "live", "show"), 0o755)
	f, _ := os.Create(filepath.Join(dir, "live", "show", "2026-12-01_18-00-00-000000.mp4"))
	f.Truncate(300 << 20)
	f.Close()
	_, body, _ := e.get(owner, "/studio/broadcasts")
	if !strings.Contains(body, "Recordings: 300.0 MB") || !strings.Contains(body, "of 50 GB") || !strings.Contains(body, "free on disk") {
		t.Fatalf("broadcasts header:\n%s", body)
	}

	plain := newEnv(t)
	if _, body, _ := plain.get(plain.owner(), "/studio/broadcasts"); strings.Contains(body, "Recordings:") {
		t.Fatal("storage shown without FREESTAGE_RECORDINGS_DIR")
	}
}

func TestFinishSwitchingAsksFirst(t *testing.T) {
	e := newEnv(t)
	e.stripe()
	owner := e.owner()
	e.post(owner, "/studio/settings/stripe", url.Values{"key": {"sk_test_good"}})
	e.st.SetSettings(context.Background(), map[string]string{"stripe.switch_pending": "1"})
	_, body, _ := e.get(owner, "/studio/settings")
	if !regexp.MustCompile(`action="/studio/settings/stripe/switch" data-confirm="[^"]+"`).MatchString(body) {
		t.Fatalf("Finish switching doesn't ask first:\n%s", body)
	}
	if strings.Contains(body, "/studio/settings/stripe/resync-force") {
		t.Fatal("End memberships offered while a switch is pending")
	}
}

// Someone following a claim link never saw the code; a typo elsewhere in the
// form must not lose it.
func TestSetupFailureKeepsTheCode(t *testing.T) {
	e := newEnv(t)
	code, body, _ := e.post(e.client(), "/setup", url.Values{"code": {"setup123"}, "site_name": {"Night Radio"}, "name": {"Owner"},
		"email": {"owner@example.com"}, "password": {"short"}})
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, `value="setup123"`) {
		t.Fatalf("%d\n%s", code, body)
	}
}
