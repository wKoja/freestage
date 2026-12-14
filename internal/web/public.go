package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"freestage/internal/access"
	"freestage/internal/auth"
	"freestage/internal/billing"
	"freestage/internal/live"
	"freestage/internal/playback"
	"freestage/internal/store"
	"freestage/internal/web/views"
)

func (s *Server) visibleChannels(r *http.Request) ([]views.ChannelCard, error) {
	chans, err := s.Store.ListChannels(r.Context())
	if err != nil {
		return nil, err
	}
	staff := currentUser(r).IsStaff()
	var live, idle []views.ChannelCard
	for _, ch := range chans {
		if ch.Access == store.AccessPrivate && !staff {
			continue
		}
		c := views.ChannelCard{Channel: ch, Status: s.Live.Status(ch.ID)}
		if c.Status.Live {
			live = append(live, c)
		} else {
			idle = append(idle, c)
		}
	}
	return append(live, idle...), nil
}

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if owner, err := s.Store.HasOwner(ctx); err == nil && !owner {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	cards, err := s.visibleChannels(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	replays, err := s.Store.Replays(ctx, 0, 9)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// Replays of private channels are not listed publicly.
	visible := map[int64]bool{}
	for _, c := range cards {
		visible[c.Channel.ID] = true
	}
	var shown []store.Broadcast
	for _, b := range replays {
		if visible[b.ChannelID] {
			shown = append(shown, b)
		}
	}
	tiers, err := s.Store.Tiers(ctx, false)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.ok(w, r, views.Home(s.page(w, r, ""), views.HomeData{Channels: cards, Replays: shown, Tiers: tiers}))
}

// channelForViewer loads a channel and hides private ones from non-staff.
func (s *Server) channelForViewer(w http.ResponseWriter, r *http.Request) (*store.Channel, access.Viewer, bool) {
	ch, err := s.Store.ChannelBySlug(r.Context(), r.PathValue("slug"))
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.serverError(w, r, err)
		} else {
			s.notFound(w, r)
		}
		return nil, access.Viewer{}, false
	}
	v, err := s.Access.Viewer(r.Context(), currentUser(r))
	if err != nil {
		s.serverError(w, r, err)
		return nil, v, false
	}
	if ch.Access == store.AccessPrivate && !v.User.IsStaff() {
		s.notFound(w, r)
		return nil, v, false
	}
	return ch, v, true
}

// upgradeTiers lists the tiers that would unlock ch.
func (s *Server) upgradeTiers(r *http.Request, ch *store.Channel) []store.Tier {
	tiers, err := s.Store.Tiers(r.Context(), false)
	if err != nil {
		return nil
	}
	var out []store.Tier
	for _, t := range tiers {
		if t.Rank >= ch.RequiredTierRank {
			out = append(out, t)
		}
	}
	return out
}

func (s *Server) channelPage(w http.ResponseWriter, r *http.Request) {
	ch, v, ok := s.channelForViewer(w, r)
	if !ok {
		return
	}
	replays, err := s.Store.Replays(r.Context(), ch.ID, 12)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	canWatch := access.CanWatch(v, ch)
	p := s.page(w, r, ch.Title)
	p.Description = ch.Description
	s.ok(w, r, views.Channel(p, views.ChannelData{
		Channel:  ch,
		Status:   s.Live.Status(ch.ID),
		CanWatch: canWatch,
		Chat:     ch.ChatMode != store.ChatOff && canWatch,
		Replays:  replays,
		Tiers:    s.upgradeTiers(r, ch),
	}))
}

func (s *Server) replayPage(w http.ResponseWriter, r *http.Request) {
	ch, v, ok := s.channelForViewer(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	b, err := s.Store.BroadcastByID(r.Context(), id)
	if err != nil || b.ChannelID != ch.ID || !(b.HasReplay() || (v.User.IsAdmin() && b.Recorded && b.EndedAt != nil &&
		b.ReplayState != store.ReplayDeleted)) {
		s.notFound(w, r)
		return
	}
	// "More from" is the channel's other replays: fetch one extra in case the
	// one being watched is among them.
	recent, _ := s.Store.Replays(r.Context(), ch.ID, 9)
	more := make([]store.Broadcast, 0, len(recent))
	for _, o := range recent {
		if o.ID != b.ID && len(more) < 8 {
			more = append(more, o)
		}
	}
	parts, err := s.Proxy.ReplayParts(r.Context(), ch, b)
	if err != nil {
		// The player still tries the first part, and says so if it can't.
		s.Log.Warn("list replay parts", "broadcast", b.ID, "err", err)
		parts = make([]playback.ReplayPart, 1)
	}
	p := s.page(w, r, replayTitle(b, ch))
	p.Description = ch.Description
	durations := make([]float64, len(parts))
	for i, part := range parts {
		durations[i] = part.Duration
	}
	s.ok(w, r, views.Replay(p, views.ReplayData{Channel: ch, Broadcast: b, CanWatch: access.CanWatch(v, ch), More: more,
		Durations: durations}))
}

func replayTitle(b *store.Broadcast, ch *store.Channel) string {
	if b.Title != "" {
		return b.Title
	}
	return ch.Title + " — " + b.StartedAt.Format("Jan 2, 2006")
}

func (s *Server) embedPage(w http.ResponseWriter, r *http.Request) {
	ch, v, ok := s.channelForViewer(w, r)
	if !ok {
		return
	}
	s.ok(w, r, views.Embed(s.page(w, r, ch.Title), views.EmbedData{
		Channel: ch, Status: s.Live.Status(ch.ID), CanWatch: access.CanWatch(v, ch),
	}))
}

func (s *Server) membershipPage(w http.ResponseWriter, r *http.Request) {
	tiers, err := s.Store.Tiers(r.Context(), false)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var current *store.Membership
	if u := currentUser(r); u != nil {
		if m, err := s.Store.ActiveMembership(r.Context(), u.ID); err == nil {
			current = m
		}
	}
	s.ok(w, r, views.Membership(s.page(w, r, "Membership"), views.MembershipData{Tiers: tiers, Current: current}))
}

func (s *Server) join(w http.ResponseWriter, r *http.Request) {
	tierID, _ := strconv.ParseInt(r.FormValue("tier"), 10, 64)
	interval := r.FormValue("interval")
	u := currentUser(r)
	if u == nil {
		next := fmt.Sprintf("/membership?tier=%d&interval=%s", tierID, interval)
		http.Redirect(w, r, "/signup?next="+url.QueryEscape(next), http.StatusSeeOther)
		return
	}
	checkout, err := s.Billing.Checkout(r.Context(), u, tierID, interval)
	switch {
	case errors.Is(err, billing.ErrAlreadyMember):
		s.redirectFlash(w, r, "/account", "error", "You already have a membership. Change tier from Manage billing.")
	case errors.Is(err, billing.ErrNotForSale), errors.Is(err, billing.ErrDisabled):
		s.redirectFlash(w, r, "/membership", "error", err.Error())
	case err != nil:
		s.Log.Error("checkout", "err", err)
		s.redirectFlash(w, r, "/membership", "error", "Couldn't start checkout. Please try again.")
	default:
		http.Redirect(w, r, checkout, http.StatusSeeOther)
	}
}

// themeCSS carries the creator's accent colour. It is a stylesheet rather
// than an inline style so the CSP can forbid inline styles outright.
func (s *Server) themeCSS(w http.ResponseWriter, r *http.Request) {
	site := s.siteSettings(r.Context())
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=60")
	fmt.Fprintf(w, ":root{--accent:%s;--accent-ink:%s}\n", site.Accent, accentInk(site.Accent))
}

// accentInk is the text colour for buttons on the accent: the dark ink the
// default amber was designed with, or white when that reads better.
func accentInk(accent string) string {
	const ink = "#161412"
	l := luminance(accent)
	if (l+0.05)/(luminance(ink)+0.05) >= 1.05/(l+0.05) {
		return ink
	}
	return "#ffffff"
}

// luminance is the WCAG relative luminance of a #rrggbb colour.
func luminance(hex string) float64 {
	var rgb [3]float64
	for i := range rgb {
		v, _ := strconv.ParseUint(hex[1+2*i:3+2*i], 16, 8)
		c := float64(v) / 255
		if c <= 0.04045 {
			c /= 12.92
		} else {
			c = math.Pow((c+0.055)/1.055, 2.4)
		}
		rgb[i] = c
	}
	return 0.2126*rgb[0] + 0.7152*rgb[1] + 0.0722*rgb[2]
}

// policy serves one of the site's policies, once it is written in the studio.
func (s *Server) policy(title string, text func(views.Site) string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body := text(s.siteSettings(r.Context()))
		if body == "" {
			s.notFound(w, r)
			return
		}
		s.ok(w, r, views.Policy(s.page(w, r, title), title, body))
	}
}

func (s *Server) robots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	io.WriteString(w, "User-agent: *\nDisallow: /studio\nDisallow: /account\nDisallow: /media/\nDisallow: /api/\n")
}

// --- Player API ----------------------------------------------------------------

type playResponse struct {
	HLS       string      `json:"hls"`
	AudioHLS  string      `json:"audio_hls,omitempty"`
	WHEP      string      `json:"whep"`
	AudioWHEP string      `json:"audio_whep,omitempty"`
	Replay    string      `json:"replay"` // append a broadcast id
	Expires   int64       `json:"expires"`
	Status    live.Status `json:"status"`
}

// playToken issues a signed playback token if the caller may watch.
func (s *Server) playToken(w http.ResponseWriter, r *http.Request) {
	if !s.playLimiter.Allow(s.clientKey(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "slow down"})
		return
	}
	ch, err := s.Store.ChannelBySlug(r.Context(), r.PathValue("slug"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such channel"})
		return
	}
	u := currentUser(r)
	v, err := s.Access.Viewer(r.Context(), u)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "try again"})
		return
	}
	if !access.CanWatch(v, ch) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "membership required", "join": "/membership"})
		return
	}
	var uid int64
	if u != nil {
		uid = u.ID
	}
	exp := time.Now().Add(s.Proxy.Signer.TTL())
	tok := s.Proxy.Signer.Sign(playback.Claims{ChannelID: ch.ID, UserID: uid, SID: auth.NewID(8), Expires: exp})
	base := "/media/" + tok
	resp := playResponse{
		HLS:     base + "/hls/live/index.m3u8",
		WHEP:    base + "/rtc/live/whep",
		Replay:  base + "/replay/",
		Expires: exp.Unix(),
		Status:  s.Live.Status(ch.ID),
	}
	if ch.AudioRendition {
		resp.AudioHLS = base + "/hls/audio/index.m3u8"
		resp.AudioWHEP = base + "/rtc/audio/whep"
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) channelStatus(w http.ResponseWriter, r *http.Request) {
	ch, err := s.Store.ChannelBySlug(r.Context(), r.PathValue("slug"))
	if err != nil || (ch.Access == store.AccessPrivate && !currentUser(r).IsStaff()) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such channel"})
		return
	}
	writeJSON(w, http.StatusOK, s.Live.Status(ch.ID))
}

// channelEvents streams status changes as server-sent events, so a waiting
// page starts playing the moment the broadcaster goes live.
func (s *Server) channelEvents(w http.ResponseWriter, r *http.Request) {
	ch, err := s.Store.ChannelBySlug(r.Context(), r.PathValue("slug"))
	if err != nil || (ch.Access == store.AccessPrivate && !currentUser(r).IsStaff()) {
		http.NotFound(w, r)
		return
	}
	release, ok := s.hold(w, r)
	if !ok {
		return
	}
	defer release()
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	updates, cancel := s.Live.Subscribe(ch.ID)
	defer cancel()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case st := <-updates:
			b, _ := json.Marshal(st)
			if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
				return
			}
		case <-ping.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
		}
		if err := rc.Flush(); err != nil {
			return
		}
	}
}

func (s *Server) chatSocket(w http.ResponseWriter, r *http.Request) {
	ch, err := s.Store.ChannelBySlug(r.Context(), r.PathValue("slug"))
	if err != nil || ch.ChatMode == store.ChatOff {
		http.NotFound(w, r)
		return
	}
	release, ok := s.hold(w, r)
	if !ok {
		return
	}
	defer release()
	s.Chat.Serve(w, r, ch, currentUser(r), currentSessionHash(r))
}

// --- Operations --------------------------------------------------------------

func (s *Server) stripeWebhook(w http.ResponseWriter, r *http.Request) {
	if !s.Billing.Enabled() {
		http.NotFound(w, r)
		return
	}
	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
		return
	}
	err = s.Billing.HandleWebhook(r.Context(), payload, r.Header.Get("Stripe-Signature"))
	switch {
	case errors.Is(err, billing.ErrWebhookNotReady):
		http.Error(w, "not ready", http.StatusServiceUnavailable)
	case errors.Is(err, billing.ErrSignature):
		s.Log.Warn("stripe webhook signature rejected", "ip", s.clientIP(r), "err", err)
		http.Error(w, "bad signature", http.StatusBadRequest)
	case err != nil:
		s.Log.Error("stripe webhook", "err", err)
		http.Error(w, "retry later", http.StatusInternalServerError)
	default:
		w.WriteHeader(http.StatusOK)
	}
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.Ping(r.Context()); err != nil {
		s.Log.Error("health check", "err", err)
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	io.WriteString(w, "ok\n")
}

// metrics exposes Prometheus text format. A hosting operator scrapes egress
// from here to bill a managed deployment; a self-hoster can graph it.
//
// It is off unless FREESTAGE_METRICS_TOKEN is set. Judging "local" requests
// by address can't be made safe: behind a proxy on this host that forwards
// no client address, every visitor looks local.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.MetricsToken == "" {
		http.NotFound(w, r)
		return
	}
	if !auth.Equal(r.Header.Get("Authorization"), "Bearer "+s.Cfg.MetricsToken) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	ctx := r.Context()
	var b strings.Builder
	chans, _ := s.Store.ListChannels(ctx)
	b.WriteString("# HELP freestage_channel_live Whether the channel is on air.\n# TYPE freestage_channel_live gauge\n")
	for _, ch := range chans {
		st := s.Live.Status(ch.ID)
		fmt.Fprintf(&b, "freestage_channel_live{channel=%q} %d\n", ch.Slug, b2i(st.Live))
	}
	b.WriteString("# HELP freestage_channel_viewers Current audience.\n# TYPE freestage_channel_viewers gauge\n")
	for _, ch := range chans {
		fmt.Fprintf(&b, "freestage_channel_viewers{channel=%q} %d\n", ch.Slug, s.Live.Status(ch.ID).Viewers)
	}
	budget, _ := s.Live.Budget()
	fmt.Fprintf(&b, "# HELP freestage_egress_month_bytes Bytes delivered this calendar month (UTC).\n"+
		"# TYPE freestage_egress_month_bytes gauge\nfreestage_egress_month_bytes %d\n", s.Live.MonthEgress())
	fmt.Fprintf(&b, "# HELP freestage_egress_budget_bytes Monthly delivery budget, 0 if none.\n"+
		"# TYPE freestage_egress_budget_bytes gauge\nfreestage_egress_budget_bytes %d\n", budget)
	if ms, err := s.Store.MemberStats(ctx); err == nil {
		fmt.Fprintf(&b, "# HELP freestage_members_active Members with access.\n# TYPE freestage_members_active gauge\n"+
			"freestage_members_active %d\n", ms.Active)
		fmt.Fprintf(&b, "# HELP freestage_mrr_cents Monthly recurring revenue in minor units.\n# TYPE freestage_mrr_cents gauge\n"+
			"freestage_mrr_cents %d\n", ms.MRRCents)
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	io.WriteString(w, b.String())
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
