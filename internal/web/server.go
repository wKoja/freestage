// Package web is the HTTP surface: public channel pages, accounts, the
// studio, JSON endpoints for the player and chat, and the routes that hand
// off to the media proxy.
package web

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"freestage/internal/access"
	"freestage/internal/auth"
	"freestage/internal/billing"
	"freestage/internal/chat"
	"freestage/internal/config"
	"freestage/internal/live"
	"freestage/internal/mtx"
	"freestage/internal/playback"
	"freestage/internal/ratelimit"
	"freestage/internal/store"
	"freestage/internal/web/views"
)

const (
	sessionCookie = "fs_session"
	flashCookie   = "fs_flash"
	sessionTTL    = 30 * 24 * time.Hour
)

type Server struct {
	Cfg     *config.Config
	Store   *store.Store
	Access  *access.Service
	Live    *live.Tracker
	Proxy   *playback.Proxy
	Billing *billing.Service
	Chat    *chat.Hub
	MTX     *mtx.Client
	Log     *slog.Logger
	Version string
	// SetupCode unlocks /setup while no owner exists. It is printed to the
	// server log, so only whoever runs the server can claim the site.
	SetupCode string

	static *staticFiles

	loginLimiter  *ratelimit.Limiter
	signupLimiter *ratelimit.Limiter
	mailLimiter   *ratelimit.Limiter
	playLimiter   *ratelimit.Limiter

	smu      sync.Mutex
	site     *views.Site
	siteTime time.Time

	conns connCounter
}

// connLimit caps the long-lived connections (chat sockets, live-status
// streams) one client address may hold at once. A watching page holds two,
// and a classroom, office or mobile carrier can put a hundred viewers behind
// one address, so the cap is generous: it stops one machine from opening
// tens of thousands, not a crowd. A refused page falls back to polling.
const connLimit = 256

// userConnLimit caps the long-lived connections one account may hold, over
// all its addresses: a member's phone, laptop and a few tabs.
const userConnLimit = 16

// connCounter counts open long-lived connections, in total and per group
// of client addresses.
type connCounter struct {
	mu    sync.Mutex
	total int
	n     map[string]int
}

// hold reserves a long-lived connection for r's client. It answers 429 and
// returns false when the server is at Limits.MaxConnections, or the client's
// address group or account at its own limit. The last fifth of the server's
// ceiling is kept for staff and members, whom the creator trusts or who pay:
// a flood from a few dozen addresses, even with a throwaway account, can then
// degrade chat for visitors but not take it away from them. Call release
// when the connection ends.
func (s *Server) hold(w http.ResponseWriter, r *http.Request) (release func(), ok bool) {
	groups := connGroups(s.clientIP(r))
	reserved := false
	if u := currentUser(r); u != nil {
		groups = append(groups, connGroup{"user:" + strconv.FormatInt(u.ID, 10), userConnLimit})
		v, err := s.Access.ViewerByID(r.Context(), u.ID)
		reserved = u.IsStaff() || (err == nil && v.IsMember())
	}
	c := &s.conns
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	max := s.Cfg.Limits.MaxConnections
	if !reserved {
		max -= max / 5
	}
	full := max > 0 && c.total >= max
	for _, g := range groups {
		full = full || c.n[g.key] >= g.limit
	}
	if full {
		http.Error(w, "too many open connections", http.StatusTooManyRequests)
		return nil, false
	}
	c.total++
	for _, g := range groups {
		c.n[g.key]++
	}
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.total--
		for _, g := range groups {
			if c.n[g.key]--; c.n[g.key] <= 0 {
				delete(c.n, g.key)
			}
		}
	}, true
}

type connGroup struct {
	key   string
	limit int
}

// connGroups lists the address groups a client counts against: its IPv4
// address, or for IPv6 its /64 (the block one host usually holds whole) and
// its /48 (a site's usual allocation), so a host can't rotate addresses past
// the limit.
func connGroups(ip string) []connGroup {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return []connGroup{{ip, connLimit}}
	}
	if a = a.Unmap(); a.Is4() { // ::ffff:a.b.c.d is an IPv4 client
		return []connGroup{{a.String(), connLimit}}
	}
	p64, _ := a.Prefix(64)
	p48, _ := a.Prefix(48)
	return []connGroup{{p64.String(), connLimit}, {p48.String(), 4 * connLimit}}
}

// Init loads static files. It must be called before Handler.
func (s *Server) Init() error {
	var err error
	if s.static, err = loadStatic(); err != nil {
		return err
	}
	s.loginLimiter = ratelimit.New(10, 15*time.Minute)
	s.signupLimiter = ratelimit.New(5, time.Hour)
	s.mailLimiter = ratelimit.New(5, time.Hour)
	s.playLimiter = ratelimit.New(120, time.Minute)
	return nil
}

// InternalHandler serves only what MediaMTX and the container healthcheck
// call. It runs on the plain-HTTP listener kept beside built-in HTTPS, where
// the site itself (logins, the setup code) must not be served.
func (s *Server) InternalHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/mediamtx/auth", s.Proxy.AuthHook)
	mux.HandleFunc("GET /healthz", s.healthz)
	return s.recoverer(s.limitBodies(mux))
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.routes(mux)

	cop := http.NewCrossOriginProtection()
	if err := cop.AddTrustedOrigin(s.Cfg.PublicURL.Scheme + "://" + s.Cfg.PublicURL.Host); err != nil {
		s.Log.Warn("trusted origin", "err", err)
	}
	// Server-to-server callers, authenticated by their own signatures.
	cop.AddInsecureBypassPattern("POST /webhooks/stripe")
	cop.AddInsecureBypassPattern("POST /internal/mediamtx/auth")

	var h http.Handler = cop.Handler(mux)
	h = s.withSession(h)
	h = s.securityHeaders(h)
	h = s.logRequests(h)
	h = s.limitBodies(h)
	return s.recoverer(h)
}

// --- Request context --------------------------------------------------------

type ctxKey int

const (
	userKey ctxKey = iota
	sessionKey
)

func currentUser(r *http.Request) *store.User {
	u, _ := r.Context().Value(userKey).(*store.User)
	return u
}

func currentSessionHash(r *http.Request) string {
	h, _ := r.Context().Value(sessionKey).(string)
	return h
}

// clientIP returns the caller's address. Only a connection from a trusted
// proxy is asked who it is forwarding: X-Forwarded-For is then read from the
// right, past any further trusted proxies, to the first hop none of them
// vouches for. Hops to its left are client-supplied and spoofable.
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !s.Cfg.Trusted(host) {
		return host
	}
	// Every header line counts: some proxies (HAProxy) add their own line
	// after the client's instead of extending it.
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		if strings.TrimSpace(hops[i]) == "" {
			continue
		}
		hop, ok := hopAddr(hops[i])
		if !ok {
			return host // unreadable: the nearest proxy is all we can vouch for
		}
		if !s.Cfg.Trusted(hop) {
			return hop
		}
		host = hop
	}
	return host
}

// hopAddr reads one X-Forwarded-For entry: an address, perhaps with the port
// some proxies add ("203.0.113.9:51234", "[2001:db8::1]:443").
func hopAddr(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if ap, err := netip.ParseAddrPort(s); err == nil && ap.Addr().Zone() == "" {
		return ap.Addr().Unmap().String(), true
	}
	if a, err := netip.ParseAddr(s); err == nil && a.Zone() == "" {
		return a.Unmap().String(), true
	}
	return "", false
}

// clientKey is the client as the per-address rate limits count it: its IPv4
// address, or for IPv6 its /64, the block one host usually holds whole.
func (s *Server) clientKey(r *http.Request) string { return connGroups(s.clientIP(r))[0].key }

// ClientIP is exported for the media proxy.
func (s *Server) ClientIP(r *http.Request) string { return s.clientIP(r) }

// --- Middleware -------------------------------------------------------------

// skipSession lists hot or machine-facing paths that never need the session
// lookup, keeping a database read off every media request.
func skipSession(path string) bool {
	for _, p := range []string{"/media/", "/static/", "/internal/", "/webhooks/", "/ingest/", "/healthz", "/theme.css"} {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

func (s *Server) withSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if skipSession(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		c, err := r.Cookie(sessionCookie)
		if err != nil || c.Value == "" {
			next.ServeHTTP(w, r)
			return
		}
		hash := auth.HashToken(c.Value)
		sess, u, err := s.Store.SessionUser(r.Context(), hash)
		if err != nil {
			// Only a session that is gone ends the login; a passing database
			// error (say, SQLITE_BUSY) just serves this request signed out.
			if errors.Is(err, store.ErrNotFound) {
				s.clearCookie(w, sessionCookie)
			} else {
				s.Log.Error("load session", "err", err)
			}
			next.ServeHTTP(w, r)
			return
		}
		// Slide the expiry at most hourly, not on every request.
		if time.Since(sess.LastSeenAt) > time.Hour {
			if err := s.Store.TouchSession(r.Context(), hash, sessionTTL); err == nil {
				s.setSessionCookie(w, c.Value)
			}
		}
		ctx := context.WithValue(r.Context(), userKey, u)
		ctx = context.WithValue(ctx, sessionKey, hash)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		if strings.HasPrefix(r.URL.Path, "/media/") {
			next.ServeHTTP(w, r)
			return
		}
		frame := "'self'"
		if strings.HasPrefix(r.URL.Path, "/embed/") {
			frame = "*" // the embed player exists to be framed by other sites
		}
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob:; media-src 'self' blob:; "+
			"script-src 'self'; style-src 'self'; font-src 'self'; worker-src 'self' blob:; connect-src 'self'; "+
			"object-src 'none'; base-uri 'self'; form-action 'self' https://checkout.stripe.com https://billing.stripe.com; "+
			"frame-ancestors "+frame)
		h.Set("Permissions-Policy", "camera=(self), microphone=(self), display-capture=(self), geolocation=()")
		if s.Cfg.Secure() {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Hijack lets the chat WebSocket upgrade through: gorilla/websocket asserts
// http.Hijacker directly instead of going through http.ResponseController.
func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.status = http.StatusSwitchingProtocols
	}
	return conn, brw, err
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Media requests are many per second per viewer; logging each one
		// would drown everything else. Errors there are logged by the proxy.
		if strings.HasPrefix(r.URL.Path, "/media/") || strings.HasPrefix(r.URL.Path, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		// Failures always; changes at info; page views and MediaMTX's auth
		// callbacks (several per stream start) only when debugging.
		lvl := slog.LevelDebug
		switch {
		case sw.status >= 500:
			lvl = slog.LevelWarn
		case r.URL.Path == "/internal/mediamtx/auth":
		case r.Method != http.MethodGet:
			lvl = slog.LevelInfo
		}
		s.Log.Log(r.Context(), lvl, "request", "method", r.Method, "path", logPath(r.URL.Path), "status", sw.status,
			"dur", time.Since(start).Round(time.Millisecond), "ip", s.clientIP(r))
	})
}

// maxRequestBody caps every request body: forms, the Stripe webhook, SDP
// offers. Nothing here accepts uploads.
const maxRequestBody = 1 << 20

// bodyTimeout is how long a client has to send its request body.
var bodyTimeout = 30 * time.Second

// limitBodies caps request bodies and gives the client 30 seconds to send
// one. Otherwise a form post could make net/http hold 32 MB in memory, spill
// multipart files to disk, or trickle in for ever. The deadline is lifted
// once the body has been read, so slow handlers are unaffected.
func (s *Server) limitBodies(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody {
			rc := http.NewResponseController(w)
			if rc.SetReadDeadline(time.Now().Add(bodyTimeout)) == nil {
				r.Body = &deadlineBody{ReadCloser: r.Body, rc: rc}
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
		}
		next.ServeHTTP(w, r)
	})
}

// deadlineBody lifts the connection's read deadline once the body has been
// read to the end. After any other error (the deadline itself, say) it stays,
// so net/http's attempt to drain the rest fails fast and the connection closes.
type deadlineBody struct {
	io.ReadCloser
	rc *http.ResponseController
}

func (b *deadlineBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}

// logPath hides the secret in paths that carry one.
func logPath(p string) string {
	for _, prefix := range []string{"/reset/", "/verify/", "/unsubscribe/"} {
		if strings.HasPrefix(p, prefix) {
			return prefix + "…"
		}
	}
	return p
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.Log.Error("panic", "path", logPath(r.URL.Path), "panic", v, "stack", string(debug.Stack()))
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// --- Cookies & flash ----------------------------------------------------------

func (s *Server) setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, Secure: s.Cfg.Secure(), SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true,
		Secure: s.Cfg.Secure(), SameSite: http.SameSiteLaxMode})
}

func (s *Server) flash(w http.ResponseWriter, kind, msg string) {
	b, _ := json.Marshal(views.Flash{Kind: kind, Msg: msg})
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: base64.RawURLEncoding.EncodeToString(b), Path: "/",
		MaxAge: 60, HttpOnly: true, Secure: s.Cfg.Secure(), SameSite: http.SameSiteLaxMode})
}

func (s *Server) takeFlash(w http.ResponseWriter, r *http.Request) *views.Flash {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return nil
	}
	s.clearCookie(w, flashCookie)
	b, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return nil
	}
	var f views.Flash
	if json.Unmarshal(b, &f) != nil || f.Msg == "" {
		return nil
	}
	return &f
}

// redirectFlash sets a flash message and redirects with 303 See Other.
func (s *Server) redirectFlash(w http.ResponseWriter, r *http.Request, to, kind, msg string) {
	if msg != "" {
		s.flash(w, kind, msg)
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// sign makes a short MAC for links that must work without a session, such
// as one-click unsubscribe.
func (s *Server) sign(purpose, value string) string {
	m := hmac.New(sha256.New, s.Cfg.Secret)
	m.Write([]byte(purpose + "\x00" + value))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil)[:12])
}

// safeNext keeps post-login redirects on this site: a path, never a host.
// Browsers drop tabs and newlines from URLs and read \ as /, so "/\t/evil.com"
// and "/\\evil.com" would both lead to //evil.com.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") ||
		strings.ContainsFunc(next, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '\\' }) {
		return ""
	}
	return next
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (s *Server) audit(r *http.Request, action, subject, detail string) {
	var actor int64
	if u := currentUser(r); u != nil {
		actor = u.ID
	}
	if err := s.Store.Audit(r.Context(), actor, action, subject, detail, s.clientIP(r)); err != nil {
		s.Log.Error("audit", "err", err)
	}
}
