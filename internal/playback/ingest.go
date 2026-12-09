package playback

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"freestage/internal/auth"
	"freestage/internal/mtx"
	"freestage/internal/ratelimit"
	"freestage/internal/store"
)

// authRequest is the body MediaMTX posts to its HTTP auth hook.
type authRequest struct {
	User     string `json:"user"`
	Password string `json:"password"`
	Token    string `json:"token"`
	IP       string `json:"ip"`
	Action   string `json:"action"`
	Path     string `json:"path"`
	Protocol string `json:"protocol"`
	ID       string `json:"id"`
	Query    string `json:"query"`
}

// publishFailures limits stream-key guessing per address.
var publishFailures = ratelimit.New(20, 10*time.Minute)

// AuthHook answers MediaMTX's authorization callback for every publish, read
// and API action. Two kinds of caller are allowed:
//
//   - this process, presenting the internal secret (the proxy, the API
//     client, and the audio-rendition ffmpeg MediaMTX runs for us);
//   - broadcasters publishing to live/<slug> with that channel's stream key.
//
// Everything else is refused. In particular nobody reads media from MediaMTX
// directly — viewers go through the proxy, where access is checked and bytes
// are metered.
func (p *Proxy) AuthHook(w http.ResponseWriter, r *http.Request) {
	if !auth.Equal(r.URL.Query().Get("secret"), p.secret) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var req authRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if p.internal(req) {
		w.WriteHeader(http.StatusOK)
		return
	}
	if req.Action != "publish" {
		http.Error(w, "forbidden", http.StatusUnauthorized)
		return
	}
	// RTSP clients (the ffmpeg MediaMTX runs for us, too) send credentials
	// only once refused, so their first try has none. That is the handshake,
	// not a failed attempt.
	if req.Protocol == "rtsp" && req.User == "" && req.Password == "" && req.Token == "" && req.Query == "" {
		http.Error(w, "credentials required", http.StatusUnauthorized)
		return
	}
	ok, reason := p.checkPublish(r, req)
	if !ok {
		p.Log.Info("publish refused", "path", req.Path, "ip", req.IP, "protocol", req.Protocol, "reason", reason)
		http.Error(w, "forbidden", http.StatusUnauthorized)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (p *Proxy) internal(req authRequest) bool {
	if req.User == mtx.ViewerUser && auth.Equal(req.Password, p.secret) {
		return req.Action == "read" || req.Action == "playback"
	}
	return (req.User == mtx.InternalUser && auth.Equal(req.Password, p.secret)) || auth.Equal(req.Token, p.secret)
}

func (p *Proxy) checkPublish(r *http.Request, req authRequest) (bool, string) {
	if publishFailures.Blocked(req.IP) {
		return false, "too many failed attempts"
	}
	slug, ok := strings.CutPrefix(req.Path, "live/")
	if !ok || slug == "" || strings.Contains(slug, "/") {
		return false, "not a channel path"
	}
	// Read through to the database rather than the cache, so a rotated key or
	// an "end stream" block applies to the very next reconnect.
	ch, err := p.Store.ChannelBySlug(r.Context(), slug)
	if errors.Is(err, store.ErrNotFound) {
		publishFailures.Fail(req.IP)
		return false, "unknown channel"
	}
	if err != nil {
		return false, err.Error()
	}
	if ch.PublishBlocked(time.Now()) {
		return false, "publishing paused"
	}
	if !keyMatches(ch.StreamKey, req) {
		publishFailures.Fail(req.IP)
		return false, "wrong stream key"
	}
	return true, ""
}

// keyMatches accepts the stream key wherever an encoder can put it: the
// password (RTSP, SRT streamid), a bearer token (WHIP), or the query string
// (RTMP stream key "slug?key=...").
func keyMatches(key string, req authRequest) bool {
	candidates := []string{req.Password, req.Token}
	if q, err := url.ParseQuery(req.Query); err == nil {
		candidates = append(candidates, q.Get("key"), q.Get("pass"), q.Get("token"))
	}
	match := false
	for _, c := range candidates {
		if c != "" && auth.Equal(c, key) {
			match = true
		}
	}
	return match
}

// WHIP lets a broadcaster publish over WebRTC — from OBS's WHIP output or from
// the browser studio — at /ingest/whip/{slug}, authenticated with the stream
// key as a bearer token. It is a signalling proxy only; media goes straight to
// MediaMTX over UDP.
func (p *Proxy) WHIP(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	rest := r.PathValue("rest")
	if rest == "" {
		rest = "whip"
	}
	if !safeName(slug) {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodOptions {
		w.Header().Set("Accept-Post", "application/sdp")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !signalling("whip", r.Method, rest) {
		http.NotFound(w, r)
		return
	}
	ch, err := p.Store.ChannelBySlug(r.Context(), slug)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// Creating a session needs the key. The session URL MediaMTX hands back is
	// itself unguessable, so trickle (PATCH) and teardown (DELETE) on it are
	// accepted without one — not every client resends the bearer.
	if r.Method == http.MethodPost {
		ip := p.ClientIP(r)
		if publishFailures.Blocked(ip) {
			http.Error(w, "too many failed attempts", http.StatusTooManyRequests)
			return
		}
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" || !auth.Equal(token, ch.StreamKey) {
			publishFailures.Fail(ip)
			w.Header().Set("WWW-Authenticate", `Bearer realm="freestage"`)
			http.Error(w, "invalid stream key", http.StatusUnauthorized)
			return
		}
		if ch.PublishBlocked(time.Now()) {
			http.Error(w, "publishing is paused for this channel", http.StatusForbidden)
			return
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	target := *p.webrtc
	target.Path += "/" + ch.MediaPath() + "/" + rest
	p.serve(w, r, &upstream{
		target:     &target,
		auth:       basicAuth(mtx.InternalUser, p.secret),
		fromPrefix: "/" + ch.MediaPath() + "/",
		toPrefix:   "/ingest/whip/" + ch.Slug + "/",
	})
}
