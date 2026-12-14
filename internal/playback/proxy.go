package playback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"freestage/internal/access"
	"freestage/internal/live"
	"freestage/internal/mtx"
	"freestage/internal/store"
)

// Proxy serves media to viewers and is MediaMTX's authorization hook.
type Proxy struct {
	Signer   *Signer
	Store    *store.Store
	Access   *access.Service
	Live     *live.Tracker
	Log      *slog.Logger
	ClientIP func(*http.Request) string

	secret   string
	hls      *url.URL
	webrtc   *url.URL
	playback *url.URL
	rp       *httputil.ReverseProxy
	client   *http.Client // for the proxy's own calls to the playback server

	cmu   sync.Mutex
	cache map[int64]cachedChannel
}

type cachedChannel struct {
	ch  *store.Channel
	exp time.Time
}

type upstream struct {
	target *url.URL
	auth   string // value for the Authorization header
	// rewriteLocation maps an upstream Location prefix to a public one, for
	// WebRTC session URLs.
	fromPrefix, toPrefix string
	cors                 bool
	countFor             int64 // channel to meter bytes against, 0 for none
}

type upstreamKey struct{}

func NewProxy(secret, hlsURL, webrtcURL, playbackURL string) (*Proxy, error) {
	p := &Proxy{secret: secret, cache: map[int64]cachedChannel{}}
	var err error
	if p.hls, err = url.Parse(strings.TrimRight(hlsURL, "/")); err != nil {
		return nil, err
	}
	if p.webrtc, err = url.Parse(strings.TrimRight(webrtcURL, "/")); err != nil {
		return nil, err
	}
	if p.playback, err = url.Parse(strings.TrimRight(playbackURL, "/")); err != nil {
		return nil, err
	}
	transport := &http.Transport{
		Proxy:               nil, // MediaMTX is always on a private address
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        1024,
		MaxIdleConnsPerHost: 1024,
		IdleConnTimeout:     90 * time.Second,
		// LL-HLS blocking playlist reloads are held open by MediaMTX until the
		// next part exists, so headers can legitimately take seconds.
		ResponseHeaderTimeout: 60 * time.Second,
	}
	p.client = &http.Client{Transport: transport, Timeout: 10 * time.Second}
	p.rp = &httputil.ReverseProxy{
		Transport: transport,
		// Flush every write: LL-HLS parts are delivered while being produced,
		// and buffering them defeats the low latency. This is the fix for the
		// previous proxy, which held whole responses in memory.
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			u := pr.In.Context().Value(upstreamKey{}).(*upstream)
			pr.Out.URL = u.target
			pr.Out.Host = u.target.Host
			h := pr.Out.Header
			// Nothing about the viewer's browser session reaches MediaMTX, and
			// dropping Origin keeps its CORS checks out of the way: access
			// control has already happened here.
			for _, k := range []string{"Cookie", "Origin", "Referer", "Authorization", "X-Forwarded-For", "Forwarded"} {
				h.Del(k)
			}
			h.Set("Authorization", u.auth)
		},
		ModifyResponse: func(resp *http.Response) error {
			u := resp.Request.Context().Value(upstreamKey{}).(*upstream)
			h := resp.Header
			h.Del("Set-Cookie")
			for k := range h {
				if strings.HasPrefix(k, "Access-Control-") {
					h.Del(k)
				}
			}
			if u.cors {
				h.Set("Access-Control-Allow-Origin", "*")
			}
			if loc := h.Get("Location"); loc != "" && u.fromPrefix != "" {
				// Resolve first: MediaMTX may answer with a relative session URL.
				if lu, err := resp.Request.URL.Parse(loc); err == nil {
					if rest, ok := strings.CutPrefix(lu.Path, u.fromPrefix); ok {
						h.Set("Location", u.toPrefix+rest)
					}
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return // the viewer went away
			}
			// The upstream path, not the viewer's: that one holds a playback token.
			u := r.Context().Value(upstreamKey{}).(*upstream)
			p.Log.Warn("media upstream error", "upstream", u.target.Path, "err", err)
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	return p, nil
}

// serve proxies r to u, metering the response body.
func (p *Proxy) serve(w http.ResponseWriter, r *http.Request, u *upstream) {
	cw := &countingWriter{ResponseWriter: w}
	p.rp.ServeHTTP(cw, r.WithContext(context.WithValue(r.Context(), upstreamKey{}, u)))
	if u.countFor != 0 {
		p.Live.AddEgress(u.countFor, cw.n)
	}
}

// channel returns a briefly cached channel. Access settings are therefore
// enforced within a few seconds of an edit.
func (p *Proxy) channel(ctx context.Context, id int64) (*store.Channel, error) {
	now := time.Now()
	p.cmu.Lock()
	if c, ok := p.cache[id]; ok && now.Before(c.exp) {
		p.cmu.Unlock()
		return c.ch, nil
	}
	p.cmu.Unlock()
	ch, err := p.Store.ChannelByID(ctx, id)
	if err != nil {
		return nil, err
	}
	p.cmu.Lock()
	p.cache[id] = cachedChannel{ch: ch, exp: now.Add(5 * time.Second)}
	p.cmu.Unlock()
	return ch, nil
}

// authorize checks a playback token and the access rules behind it.
func (p *Proxy) authorize(w http.ResponseWriter, r *http.Request) (Claims, *store.Channel, bool) {
	claims, err := p.Signer.Verify(r.PathValue("token"), time.Now())
	if err != nil {
		// 403 for both: the player fetches a fresh token on any 403.
		http.Error(w, err.Error(), http.StatusForbidden)
		return claims, nil, false
	}
	ch, err := p.channel(r.Context(), claims.ChannelID)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return claims, nil, false
	}
	if err != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return claims, nil, false
	}
	v, err := p.Access.ViewerByID(r.Context(), claims.UserID)
	if err != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return claims, nil, false
	}
	if !access.CanWatch(v, ch) {
		http.Error(w, "membership required", http.StatusForbidden)
		return claims, nil, false
	}
	if p.Live.EgressBlocked() && !v.User.IsStaff() {
		w.Header().Set("Retry-After", "3600")
		http.Error(w, "delivery budget exhausted", http.StatusServiceUnavailable)
		return claims, nil, false
	}
	return claims, ch, true
}

// HLS serves /media/{token}/hls/{variant}/{file}: playlists, segments, parts.
func (p *Proxy) HLS(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	if !safeName(file) {
		http.NotFound(w, r)
		return
	}
	claims, ch, ok := p.authorize(w, r)
	if !ok {
		return
	}
	path, ok := variantPath(ch, r.PathValue("variant"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !p.Live.Touch(ch.ID, claims.SID, p.ClientIP(r)) {
		http.Error(w, "this playback link is in use from too many places", http.StatusTooManyRequests)
		return
	}
	target := *p.hls
	target.Path += "/" + path + "/" + file
	target.RawQuery = r.URL.RawQuery // LL-HLS _HLS_msn / _HLS_part directives
	p.serve(w, r, &upstream{
		target:   &target,
		auth:     "Bearer " + p.secret, // matches MediaMTX's hlsCDNSecret
		cors:     true,
		countFor: ch.ID,
	})
}

// WHEP proxies WebRTC playback signalling: POST /media/{token}/rtc/{variant}/whep
// creates a session; PATCH and DELETE address the session URL it returns.
// Media itself flows over UDP directly between MediaMTX and the viewer.
func (p *Proxy) WHEP(w http.ResponseWriter, r *http.Request) {
	rest := r.PathValue("rest")
	if r.Method == http.MethodOptions {
		w.Header().Set("Accept-Post", "application/sdp")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !signalling("whep", r.Method, rest) {
		http.NotFound(w, r)
		return
	}
	_, ch, ok := p.authorize(w, r)
	if !ok {
		return
	}
	variant := r.PathValue("variant")
	if _, ok := variantPath(ch, variant); !ok {
		http.NotFound(w, r)
		return
	}
	// Audio-only reads the same source as video: the player asks for the
	// audio track alone. (The audio-only rendition is AAC, for HLS.)
	path := ch.MediaPath()
	if p.Live.Status(ch.ID).NeedsOpus() {
		path = ch.RTCPath()
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	target := *p.webrtc
	target.Path += "/" + path + "/" + rest
	p.serve(w, r, &upstream{
		target:     &target,
		auth:       basicAuth(mtx.ViewerUser, p.secret),
		fromPrefix: "/" + path + "/",
		toPrefix:   "/media/" + r.PathValue("token") + "/rtc/" + variant + "/",
	})
}

// signalling accepts only the requests a WHIP or WHEP client makes: POST to
// the endpoint to create a session, then PATCH (trickle ICE) and DELETE on
// the session URL MediaMTX returned. Anything else would reach other parts of
// MediaMTX's WebRTC server; a viewer POSTing to .../whip would publish.
func signalling(endpoint, method, rest string) bool {
	switch method {
	case http.MethodPost:
		return rest == endpoint
	case http.MethodPatch, http.MethodDelete:
		session, ok := strings.CutPrefix(rest, endpoint+"/")
		return ok && safeName(session)
	}
	return false
}

// Replay streams a recorded broadcast from MediaMTX's playback server.
func (p *Proxy) Replay(w http.ResponseWriter, r *http.Request) {
	claims, ch, ok := p.authorize(w, r)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("broadcast"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := p.Store.BroadcastByID(r.Context(), id)
	if err != nil || b.ChannelID != ch.ID || b.EndedAt == nil || !b.Recorded {
		http.NotFound(w, r)
		return
	}
	download := r.URL.Query().Get("download") == "1"
	if b.ReplayState != store.ReplayPublished || download {
		// Hidden replays stay watchable by staff, so they can review before
		// publishing. Downloading the file is for staff too.
		v, _ := p.Access.ViewerByID(r.Context(), claims.UserID)
		if b.ReplayState == store.ReplayDeleted || !v.User.IsStaff() {
			http.NotFound(w, r)
			return
		}
	}
	parts, err := p.ReplayParts(r.Context(), ch, b)
	if err != nil {
		p.Log.Warn("list replay parts", "broadcast", b.ID, "err", err)
		http.Error(w, "unavailable", http.StatusBadGateway)
		return
	}
	n := 0
	if s := r.URL.Query().Get("part"); s != "" {
		if n, err = strconv.Atoi(s); err != nil {
			n = -1
		}
	}
	if n < 0 || n >= len(parts) {
		http.NotFound(w, r)
		return
	}
	// t starts t seconds into the part. MediaMTX generates the file as it
	// sends it and can't serve byte ranges, so this is how the player seeks
	// past what it has downloaded.
	offset := 0.0
	if s := r.URL.Query().Get("t"); s != "" {
		if offset, err = strconv.ParseFloat(s, 64); err != nil || !(offset >= 0 && offset < parts[n].Duration) {
			http.NotFound(w, r)
			return
		}
	}
	format := "fmp4"
	if download {
		format = "mp4"
		name := ch.Slug + "-" + b.StartedAt.Format("2006-01-02-1504")
		if len(parts) > 1 {
			name += "-part" + strconv.Itoa(n+1)
		}
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.mp4"`)
	}
	q := url.Values{
		"path":     {ch.MediaPath()},
		"start":    {parts[n].Start.Add(time.Duration(offset * float64(time.Second))).Format(time.RFC3339Nano)},
		"duration": {strconv.FormatFloat(parts[n].Duration-offset, 'f', -1, 64)},
		"format":   {format},
	}
	target := *p.playback
	target.Path += "/get"
	target.RawQuery = q.Encode()
	p.serve(w, r, &upstream{
		target:   &target,
		auth:     basicAuth(mtx.ViewerUser, p.secret),
		cors:     true,
		countFor: ch.ID,
	})
}

// ReplayPart is one unbroken stretch of a broadcast's recording. A broadcast
// whose encoder reconnected within the grace period has several, and MediaMTX
// can't serve across the gap between them, so players take them in turn.
type ReplayPart struct {
	Start    time.Time `json:"start"`
	Duration float64   `json:"duration"` // seconds
}

// ReplayParts lists a finished broadcast's recorded stretches in order, as
// MediaMTX's playback server reports them. It has to: a request starting in
// the gap after an earlier recording is refused outright.
func (p *Proxy) ReplayParts(ctx context.Context, ch *store.Channel, b *store.Broadcast) ([]ReplayPart, error) {
	from, to := b.RecordingWindow()
	u := *p.playback
	u.Path += "/list"
	u.RawQuery = url.Values{
		"path":  {ch.MediaPath()},
		"start": {from.Format(time.RFC3339Nano)},
		"end":   {to.Format(time.RFC3339Nano)},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", basicAuth(mtx.ViewerUser, p.secret))
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil // nothing recorded in the window, or it has expired
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("playback list: HTTP %d", resp.StatusCode)
	}
	var parts []ReplayPart
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parts); err != nil {
		return nil, fmt.Errorf("playback list: %w", err)
	}
	return parts, nil
}

func variantPath(ch *store.Channel, variant string) (string, bool) {
	switch variant {
	case "live":
		return ch.MediaPath(), true
	case "audio":
		return ch.AudioPath(), ch.AudioRendition
	}
	return "", false
}

// safeName accepts the file names MediaMTX generates (index.m3u8,
// video1_stream.m3u8, seg12.mp4, part3.mp4, init.mp4).
func safeName(s string) bool {
	if s == "" || len(s) > 128 || s[0] == '.' {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return !strings.Contains(s, "..")
}

func basicAuth(user, pass string) string {
	r := &http.Request{Header: http.Header{}}
	r.SetBasicAuth(user, pass)
	return r.Header.Get("Authorization")
}

type countingWriter struct {
	http.ResponseWriter
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n += int64(n)
	return n, err
}

func (c *countingWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }
