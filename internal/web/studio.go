package web

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/a-h/templ"

	"freestage/internal/auth"
	"freestage/internal/billing"
	"freestage/internal/playback"
	"freestage/internal/recordings"
	"freestage/internal/store"
	"freestage/internal/web/views"
)

func pathID(r *http.Request, name string) int64 {
	id, _ := strconv.ParseInt(r.PathValue(name), 10, 64)
	return id
}

// --- Dashboard -----------------------------------------------------------------

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := time.Now().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)

	cards, err := s.visibleChannels(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if !currentUser(r).IsAdmin() {
		// A moderator's dashboard is what's on air; the rest is for admins.
		s.ok(w, r, views.Dashboard(s.page(w, r, "Studio"), views.DashboardData{LiveOverview: s.liveOverview(cards)}))
		return
	}
	members, _ := s.Store.MemberStats(ctx)
	revenue, _ := s.Store.RevenueSince(ctx, now.AddDate(0, 0, -30))
	month, _ := s.Store.UsageSince(ctx, monthStart.Format("2006-01-02"))
	daily, _ := s.Store.DailyUsageSince(ctx, now.AddDate(0, 0, -29).Format("2006-01-02"))
	broadcasts, _ := s.Store.Broadcasts(ctx, 0, 8, 0)
	payments, _ := s.Store.RecentPayments(ctx, 6)
	notes, _ := s.Store.Notifications(ctx, 6)
	tiers, _ := s.Store.Tiers(ctx, false)
	site := s.siteSettings(ctx)
	budget, hardCap := s.Live.Budget()

	checklist := []views.ChecklistItem{
		{Done: len(cards) > 0, Text: "Create a channel and copy its ingest URL into your encoder", Link: "/studio/channels/new"},
		{Done: len(broadcasts) > 0, Text: "Go live once to check your setup", Link: "/studio/channels"},
		{Done: s.Billing.Enabled(), Text: "Connect Stripe (STRIPE_SECRET_KEY) to sell memberships", Link: "/studio/settings"},
		{Done: len(tiers) > 0, Text: "Create a membership tier", Link: "/studio/tiers/new"},
		{Done: s.Cfg.SMTP.Enabled(), Text: "Configure email (SMTP_URL) for go-live alerts and password resets", Link: "/studio/settings"},
	}
	pending := 0
	for _, c := range checklist {
		if !c.Done {
			pending++
		}
	}

	s.ok(w, r, views.Dashboard(s.page(w, r, "Studio"), views.DashboardData{
		LiveOverview: s.liveOverview(cards),
		Members:      members,
		Revenue:      revenue[site.Currency],
		Month:        month,
		Egress:       s.Live.MonthEgress(),
		Budget:       budget,
		HardCap:      hardCap,
		Chart:        usageChart(daily, now),
		Broadcasts:   broadcasts,
		Payments:     payments,
		Notes:        notes,
		Checklist:    checklist,
		Pending:      pending,
	}))
}

func (s *Server) liveOverview(cards []views.ChannelCard) views.LiveOverview {
	live, viewers := s.Live.LiveCount()
	return views.LiveOverview{Channels: cards, LiveChannels: live, Viewers: viewers}
}

// dashboardLive answers the dashboard's channel panel as it polls.
func (s *Server) dashboardLive(w http.ResponseWriter, r *http.Request) {
	cards, err := s.visibleChannels(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.ok(w, r, views.LiveFragment(s.fragmentPage(r), s.liveOverview(cards)))
}

func usageChart(days []store.DailyUsage, now time.Time) views.Chart {
	const n, h, bw, gap = 30, 80.0, 8.0, 2.0
	byDay := map[string]int64{}
	var max, total int64
	for _, d := range days {
		byDay[d.Day] = d.BytesOut
		total += d.BytesOut
		if d.BytesOut > max {
			max = d.BytesOut
		}
	}
	c := views.Chart{W: n * (bw + gap), H: h, Max: views.Bytes(max), Total: views.Bytes(total)}
	for i := 0; i < n; i++ {
		day := now.AddDate(0, 0, i-(n-1))
		v := byDay[day.Format("2006-01-02")]
		bh := 0.0
		if max > 0 {
			bh = math.Max(float64(v)/float64(max)*h, 0)
		}
		if v > 0 && bh < 2 {
			bh = 2
		}
		c.Bars = append(c.Bars, views.ChartBar{X: float64(i) * (bw + gap), Y: h - bh, H: bh,
			Label: day.Format("Jan 2") + ": " + views.Bytes(v)})
	}
	return c
}

// --- Channels ------------------------------------------------------------------

var slugRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,38}[a-z0-9])?$`)

var reservedSlugs = map[string]bool{"new": true, "api": true, "admin": true, "studio": true, "live": true, "audio": true}

var audioBitrates = []int{64, 96, 128, 192, 256}

func (s *Server) parseChannel(r *http.Request, creating bool) (store.ChannelInput, error) {
	in := store.ChannelInput{
		Slug:           strings.ToLower(strings.TrimSpace(r.FormValue("slug"))),
		Title:          strings.TrimSpace(r.FormValue("title")),
		Description:    strings.TrimSpace(r.FormValue("description")),
		Access:         r.FormValue("access"),
		ChatMode:       r.FormValue("chat_mode"),
		Record:         r.FormValue("record") == "on",
		AudioRendition: r.FormValue("audio_rendition") == "on",
	}
	in.AudioKbps, _ = strconv.Atoi(r.FormValue("audio_kbps"))
	in.Sort, _ = strconv.Atoi(r.FormValue("sort"))
	if creating && (!slugRe.MatchString(in.Slug) || reservedSlugs[in.Slug]) {
		return in, errors.New("the address must be 1–40 lowercase letters, digits or dashes")
	}
	if in.Title == "" || len(in.Title) > 100 {
		return in, errors.New("give the channel a title (up to 100 characters)")
	}
	if len(in.Description) > 4000 {
		return in, errors.New("the description is too long")
	}
	switch in.Access {
	case store.AccessPublic, store.AccessMembers, store.AccessPrivate:
	default:
		return in, errors.New("choose who can watch")
	}
	switch in.ChatMode {
	case store.ChatOff, store.ChatSignedIn, store.ChatMembers:
	default:
		in.ChatMode = store.ChatSignedIn
	}
	if in.Access == store.AccessMembers {
		if id, err := strconv.ParseInt(r.FormValue("required_tier"), 10, 64); err == nil && id > 0 {
			in.RequiredTierID = &id
		}
	}
	valid := false
	for _, b := range audioBitrates {
		valid = valid || b == in.AudioKbps
	}
	if !valid {
		in.AudioKbps = 128
	}
	return in, nil
}

func (s *Server) channelsList(w http.ResponseWriter, r *http.Request) {
	cards, err := s.visibleChannels(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.ok(w, r, views.Channels(s.page(w, r, "Channels"), cards))
}

func (s *Server) channelForm(r *http.Request, ch *store.Channel, in store.ChannelInput, errMsg string) views.ChannelForm {
	tiers, _ := s.Store.Tiers(r.Context(), true)
	return views.ChannelForm{Channel: ch, Input: in, Tiers: tiers, Bitrates: audioBitrates, Error: errMsg}
}

func (s *Server) channelNew(w http.ResponseWriter, r *http.Request) {
	in := store.ChannelInput{Access: store.AccessPublic, ChatMode: store.ChatSignedIn, Record: true, AudioKbps: 128}
	s.ok(w, r, views.ChannelNew(s.page(w, r, "New channel"), s.channelForm(r, nil, in, "")))
}

func (s *Server) channelCreate(w http.ResponseWriter, r *http.Request) {
	in, err := s.parseChannel(r, true)
	fail := func(msg string) {
		s.render(w, r, http.StatusUnprocessableEntity,
			views.ChannelNew(s.page(w, r, "New channel"), s.channelForm(r, nil, in, msg)))
	}
	if err != nil {
		fail(capitalize(err.Error()) + ".")
		return
	}
	if max := s.Cfg.Limits.MaxChannels; max > 0 {
		if n, _ := s.Store.CountChannels(r.Context()); n >= max {
			fail(fmt.Sprintf("This site is limited to %d channels.", max))
			return
		}
	}
	ch, err := s.Store.CreateChannel(r.Context(), in, auth.NewStreamKey())
	if store.IsUniqueViolation(err) {
		fail("That address is taken.")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.Live.Reconcile()
	s.audit(r, "channel.create", ch.Slug, "")
	s.redirectFlash(w, r, fmt.Sprintf("/studio/channels/%d", ch.ID), "ok", "Channel created. Point your encoder at the ingest URL below.")
}

func (s *Server) loadChannel(w http.ResponseWriter, r *http.Request) (*store.Channel, bool) {
	ch, err := s.Store.ChannelByID(r.Context(), pathID(r, "id"))
	if err != nil {
		s.notFound(w, r)
		return nil, false
	}
	return ch, true
}

func (s *Server) ingest(ch *store.Channel) views.Ingest {
	return views.Ingest{
		RTMPServer: s.Cfg.RTMPURL(),
		StreamKey:  ch.Slug + "?key=" + ch.StreamKey,
		SRT:        s.Cfg.SRTURL(ch.Slug, ch.StreamKey),
		WHIP:       s.Cfg.URL("/ingest/whip/" + ch.Slug),
		Secret:     ch.StreamKey,
	}
}

func (s *Server) statusOf(ch *store.Channel) views.ChannelStatus {
	return views.ChannelStatus{Channel: ch, Status: s.Live.Status(ch.ID), Blocked: ch.PublishBlocked(time.Now())}
}

func (s *Server) channelEditData(r *http.Request, ch *store.Channel, in store.ChannelInput, errMsg string) views.ChannelEditData {
	broadcasts, _ := s.Store.Broadcasts(r.Context(), ch.ID, 5, 0)
	return views.ChannelEditData{
		ChannelForm:   s.channelForm(r, ch, in, errMsg),
		ChannelStatus: s.statusOf(ch),
		Ingest:        s.ingest(ch),
		Broadcasts:    broadcasts,
		EmbedCode: fmt.Sprintf(`<iframe src="%s" width="640" height="360" allow="autoplay; fullscreen" allowfullscreen style="border:0"></iframe>`,
			s.Cfg.URL("/embed/"+ch.Slug)),
	}
}

func inputOf(ch *store.Channel) store.ChannelInput {
	return store.ChannelInput{Slug: ch.Slug, Title: ch.Title, Description: ch.Description, Access: ch.Access,
		RequiredTierID: ch.RequiredTierID, ChatMode: ch.ChatMode, Record: ch.Record,
		AudioRendition: ch.AudioRendition, AudioKbps: ch.AudioKbps, Sort: ch.Sort}
}

func (s *Server) channelEdit(w http.ResponseWriter, r *http.Request) {
	ch, ok := s.loadChannel(w, r)
	if !ok {
		return
	}
	s.ok(w, r, views.ChannelEdit(s.page(w, r, ch.Title), s.channelEditData(r, ch, inputOf(ch), "")))
}

// channelStatusPanel answers the status panel's poll. The panel says which
// state it shows; while that is still current there is nothing to swap, and
// 204 tells htmx to leave the panel (and any playing player) alone.
func (s *Server) channelStatusPanel(w http.ResponseWriter, r *http.Request) {
	ch, ok := s.loadChannel(w, r)
	if !ok {
		return
	}
	st := s.statusOf(ch)
	if r.URL.Query().Get("state") == st.State() {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.ok(w, r, views.ChannelStatusPanel(st))
}

func (s *Server) channelUpdate(w http.ResponseWriter, r *http.Request) {
	ch, ok := s.loadChannel(w, r)
	if !ok {
		return
	}
	in, err := s.parseChannel(r, false)
	if err != nil {
		s.render(w, r, http.StatusUnprocessableEntity,
			views.ChannelEdit(s.page(w, r, ch.Title), s.channelEditData(r, ch, in, capitalize(err.Error())+".")))
		return
	}
	if err := s.Store.UpdateChannel(r.Context(), ch.ID, in); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.Live.Reconcile()
	s.audit(r, "channel.update", ch.Slug, "access="+in.Access)
	msg := "Saved."
	if s.Live.Status(ch.ID).Live && (in.Record != ch.Record || in.AudioRendition != ch.AudioRendition) {
		msg = "Saved. Recording and audio-only changes apply from the next time you go live."
	}
	s.redirectFlash(w, r, fmt.Sprintf("/studio/channels/%d", ch.ID), "ok", msg)
}

func (s *Server) channelRotateKey(w http.ResponseWriter, r *http.Request) {
	ch, ok := s.loadChannel(w, r)
	if !ok {
		return
	}
	if err := s.Store.SetStreamKey(r.Context(), ch.ID, auth.NewStreamKey()); err != nil {
		s.serverError(w, r, err)
		return
	}
	// The current publisher authenticated with the old key; disconnect it so
	// the old key stops working now rather than at the next reconnect.
	if err := s.Live.Kick(r.Context(), ch.ID); err != nil {
		s.Log.Warn("kick after key rotation", "err", err)
	}
	s.audit(r, "channel.rotate_key", ch.Slug, "")
	s.redirectFlash(w, r, fmt.Sprintf("/studio/channels/%d", ch.ID), "ok", "New stream key issued. Update your encoder.")
}

// channelEnd stops a broadcast. Kicking alone would not: encoders reconnect
// on their own within seconds. So publishing is paused for a few minutes
// first, which gives the broadcaster time to stop their encoder.
func (s *Server) channelEnd(w http.ResponseWriter, r *http.Request) {
	ch, ok := s.loadChannel(w, r)
	if !ok {
		return
	}
	until := time.Now().Add(5 * time.Minute).UTC()
	if err := s.Store.SetPublishBlock(r.Context(), ch.ID, &until); err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.Live.Kick(r.Context(), ch.ID); err != nil {
		s.Log.Warn("kick", "err", err)
	}
	s.audit(r, "channel.end", ch.Slug, "")
	s.redirectFlash(w, r, fmt.Sprintf("/studio/channels/%d", ch.ID), "ok",
		"Broadcast ended. Publishing is paused for 5 minutes so your encoder can't reconnect.")
}

func (s *Server) channelAllow(w http.ResponseWriter, r *http.Request) {
	ch, ok := s.loadChannel(w, r)
	if !ok {
		return
	}
	if err := s.Store.SetPublishBlock(r.Context(), ch.ID, nil); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirectFlash(w, r, fmt.Sprintf("/studio/channels/%d", ch.ID), "ok", "Publishing allowed again.")
}

func (s *Server) channelDelete(w http.ResponseWriter, r *http.Request) {
	ch, ok := s.loadChannel(w, r)
	if !ok {
		return
	}
	if r.FormValue("confirm") != ch.Slug {
		s.redirectFlash(w, r, fmt.Sprintf("/studio/channels/%d", ch.ID), "error", "Type the channel address to confirm deletion.")
		return
	}
	_ = s.Live.Kick(r.Context(), ch.ID)
	if err := s.Store.DeleteChannel(r.Context(), ch.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.Live.Reconcile()
	s.audit(r, "channel.delete", ch.Slug, "")
	s.redirectFlash(w, r, "/studio/channels", "ok", "Channel deleted. Its recordings expire on the normal retention schedule.")
}

func (s *Server) goLive(w http.ResponseWriter, r *http.Request) {
	ch, ok := s.loadChannel(w, r)
	if !ok {
		return
	}
	s.ok(w, r, views.GoLive(s.page(w, r, "Go live — "+ch.Title), views.GoLiveData{Channel: ch, Ingest: s.ingest(ch)}))
}

// --- Broadcasts -------------------------------------------------------------

func (s *Server) broadcastsList(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(page, 0)
	list, err := s.Store.Broadcasts(r.Context(), 0, 50, page*50)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := views.BroadcastsData{Broadcasts: list, Page: page, More: len(list) == 50}
	if dir := s.Cfg.RecordingsDir; dir != "" {
		u, err := recordings.Measure(dir)
		d.Storage = &views.Storage{Used: u.Total, Max: s.Cfg.Limits.RecordingMaxBytes(), Free: u.Free, Err: errString(err)}
	}
	s.ok(w, r, views.Broadcasts(s.page(w, r, "Broadcasts"), d))
}

func (s *Server) broadcastUpdate(w http.ResponseWriter, r *http.Request) {
	b, err := s.Store.BroadcastByID(r.Context(), pathID(r, "id"))
	if err != nil {
		s.notFound(w, r)
		return
	}
	msg := "Saved."
	if title := r.FormValue("title"); r.Form.Has("title") {
		if err := s.Store.SetBroadcastTitle(r.Context(), b.ID, strings.TrimSpace(title)); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	switch state := r.FormValue("replay"); state {
	case store.ReplayPublished, store.ReplayHidden:
		if !b.Recorded || b.ReplayState == store.ReplayDeleted {
			break // nothing left to show
		}
		if err := s.Store.SetReplayState(r.Context(), b.ID, state); err != nil {
			s.serverError(w, r, err)
			return
		}
	case store.ReplayDeleted:
		if err := s.Store.SetReplayState(r.Context(), b.ID, state); err != nil {
			s.serverError(w, r, err)
			return
		}
		if b.Recorded && b.EndedAt != nil {
			go s.deleteRecording(b)
		}
		s.audit(r, "replay.delete", b.ChannelSlug, strconv.FormatInt(b.ID, 10))
		msg = "Recording deleted."
	}
	if !htmx(r) {
		s.redirectFlash(w, r, "/studio/broadcasts", "ok", msg)
		return
	}
	// In place: the updated row (none, once deleted) and the message.
	var row templ.Component = templ.NopComponent
	if b, err = s.Store.BroadcastByID(r.Context(), b.ID); err == nil && b.ReplayState != store.ReplayDeleted {
		row = views.BroadcastRow(currentUser(r).IsAdmin(), *b)
	}
	s.ok(w, r, templ.Join(row, views.FlashOOB(views.Flash{Kind: "ok", Msg: msg})))
}

// broadcastDownload sends staff to the recording as an MP4 file, through a
// playback token like any viewer's. A broadcast recorded in several parts
// (the encoder reconnected) gets a page listing each part's file.
func (s *Server) broadcastDownload(w http.ResponseWriter, r *http.Request) {
	b, err := s.Store.BroadcastByID(r.Context(), pathID(r, "id"))
	if err != nil || !b.Recorded || b.EndedAt == nil || b.ReplayState == store.ReplayDeleted {
		s.notFound(w, r)
		return
	}
	ch, err := s.Store.ChannelByID(r.Context(), b.ChannelID)
	if err != nil {
		s.notFound(w, r)
		return
	}
	parts, err := s.Proxy.ReplayParts(r.Context(), ch, b)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	path := "/studio/broadcasts/" + strconv.FormatInt(b.ID, 10) + "/download"
	part := r.URL.Query().Get("part")
	if part == "" && len(parts) > 1 {
		d := views.BroadcastDownloadData{Broadcast: b}
		for i, part := range parts {
			d.Parts = append(d.Parts, views.DownloadPart{Start: part.Start,
				Length: time.Duration(part.Duration * float64(time.Second)), URL: path + "?part=" + strconv.Itoa(i)})
		}
		s.ok(w, r, views.BroadcastDownload(s.page(w, r, "Download "+replayTitle(b, ch)), d))
		return
	}
	n := 0
	if part != "" {
		if n, err = strconv.Atoi(part); err != nil {
			n = -1
		}
	}
	if n < 0 || n >= len(parts) {
		s.notFound(w, r)
		return
	}
	// Checked once, when the download starts: it needn't outlive the redirect.
	tok := s.Proxy.Signer.Sign(playback.Claims{ChannelID: b.ChannelID, UserID: currentUser(r).ID, SID: auth.NewID(8),
		Expires: time.Now().Add(2 * time.Minute)})
	http.Redirect(w, r, "/media/"+tok+"/replay/"+strconv.FormatInt(b.ID, 10)+"?download=1&part="+strconv.Itoa(n), http.StatusSeeOther)
}

// deleteRecording removes a deleted replay's recording segments.
func (s *Server) deleteRecording(b *store.Broadcast) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := recordings.DeleteBroadcast(ctx, s.MTX, b); err != nil {
		s.Log.Warn("delete recording", "broadcast", b.ID, "err", err)
	}
}

// --- Tiers ------------------------------------------------------------------

var thousands = regexp.MustCompile(`,\d{3}(\D|$)`)

// parseMoney reads a price typed in major units (4.99) as minor units (499).
// A zero-decimal currency has no minor unit: 500 is ¥500.
func parseMoney(v, currency string) (int64, error) {
	v = strings.TrimSpace(strings.TrimLeft(v, "$€£¥"))
	if v == "" {
		return 0, nil
	}
	unit, example := 100.0, "5 or 4.99"
	if billing.ZeroDecimal(currency) {
		unit, example = 1, "500"
	}
	// A comma is a decimal comma (4,99), but 1,200 could mean 1200 or 1.2:
	// refuse thousands separators rather than guess.
	if thousands.MatchString(v) {
		return 0, errors.New("write the price without thousands separators, like " + example)
	}
	f, err := strconv.ParseFloat(strings.ReplaceAll(v, ",", "."), 64)
	if err != nil || f < 0 || f*unit > 10_000_000 {
		return 0, errors.New("enter a price like " + example)
	}
	return int64(math.Round(f * unit)), nil
}

func parseTier(r *http.Request, currency string) (billing.TierInput, error) {
	in := billing.TierInput{
		Name:        strings.TrimSpace(r.FormValue("name")),
		Description: strings.TrimSpace(r.FormValue("description")),
		Perks:       strings.TrimSpace(r.FormValue("perks")),
	}
	in.Rank, _ = strconv.Atoi(r.FormValue("rank"))
	var err error
	if in.MonthlyCents, err = parseMoney(r.FormValue("monthly"), currency); err != nil {
		return in, err
	}
	if in.YearlyCents, err = parseMoney(r.FormValue("yearly"), currency); err != nil {
		return in, err
	}
	return in, in.Validate(currency)
}

func (s *Server) tiersList(w http.ResponseWriter, r *http.Request) {
	tiers, err := s.Store.Tiers(r.Context(), true)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.ok(w, r, views.Tiers(s.page(w, r, "Membership tiers"), views.TiersData{Tiers: tiers, Payments: s.Billing.Enabled()}))
}

func (s *Server) tierNew(w http.ResponseWriter, r *http.Request) {
	tiers, _ := s.Store.Tiers(r.Context(), false)
	in := billing.TierInput{Rank: len(tiers) + 1}
	s.ok(w, r, s.tierView(w, r, "New tier", nil, in, ""))
}

func (s *Server) tierCreate(w http.ResponseWriter, r *http.Request) {
	currency := s.siteSettings(r.Context()).Currency
	in, err := parseTier(r, currency)
	if err == nil {
		_, err = s.Billing.CreateTier(r.Context(), in, currency)
	}
	if err != nil {
		s.render(w, r, http.StatusUnprocessableEntity, s.tierView(w, r, "New tier", nil, in, capitalize(err.Error())))
		return
	}
	s.audit(r, "tier.create", in.Name, "")
	s.redirectFlash(w, r, "/studio/tiers", "ok", "Tier created and published to Stripe.")
}

func (s *Server) tierEdit(w http.ResponseWriter, r *http.Request) {
	t, err := s.Store.TierByID(r.Context(), pathID(r, "id"))
	if err != nil {
		s.notFound(w, r)
		return
	}
	in := billing.TierInput{Name: t.Name, Description: t.Description, Perks: t.Perks, Rank: t.Rank,
		MonthlyCents: t.MonthlyCents, YearlyCents: t.YearlyCents}
	s.ok(w, r, s.tierView(w, r, t.Name, t, in, ""))
}

func (s *Server) tierView(w http.ResponseWriter, r *http.Request, title string, t *store.Tier, in billing.TierInput, errMsg string) templ.Component {
	currency := s.siteSettings(r.Context()).Currency
	if t != nil {
		currency = t.Currency
	}
	return views.Tier(s.page(w, r, title), views.TierData{Tier: t, Input: in, Payments: s.Billing.Enabled(),
		Currency: currency, Error: errMsg})
}

func (s *Server) tierUpdate(w http.ResponseWriter, r *http.Request) {
	t, err := s.Store.TierByID(r.Context(), pathID(r, "id"))
	if err != nil {
		s.notFound(w, r)
		return
	}
	in, err := parseTier(r, t.Currency)
	if err == nil {
		err = s.Billing.UpdateTier(r.Context(), t.ID, in)
	}
	if err != nil {
		s.render(w, r, http.StatusUnprocessableEntity, s.tierView(w, r, t.Name, t, in, capitalize(err.Error())))
		return
	}
	s.audit(r, "tier.update", in.Name, "")
	s.redirectFlash(w, r, "/studio/tiers", "ok", "Saved. Existing members keep the price they joined at.")
}

func (s *Server) tierArchive(w http.ResponseWriter, r *http.Request) {
	t, err := s.Store.TierByID(r.Context(), pathID(r, "id"))
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := s.Billing.ArchiveTier(r.Context(), t.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.audit(r, "tier.archive", t.Name, "")
	s.redirectFlash(w, r, "/studio/tiers", "ok", "Tier archived. Current members keep it until they cancel.")
}

// --- Members ------------------------------------------------------------------

func (s *Server) membersList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	staffOnly := r.URL.Query().Get("staff") == "1"
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(page, 0)
	// Moderators find people by name; email addresses are for admins.
	private := currentUser(r).IsAdmin()
	rows, err := s.Store.ListUsers(r.Context(), q, private, staffOnly, 50, page*50)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	results := views.MemberResults{Rows: rows, Q: q, Staff: staffOnly, Page: page, More: len(rows) == 50, Private: private}
	if htmx(r) {
		s.ok(w, r, views.MemberResultsList(results))
		return
	}
	stats, _ := s.Store.MemberStats(r.Context())
	total, _ := s.Store.CountUsers(r.Context())
	s.ok(w, r, views.Members(s.page(w, r, "Members"), views.MembersData{MemberResults: results, Stats: stats, Total: total}))
}

func (s *Server) memberDetail(w http.ResponseWriter, r *http.Request) {
	u, err := s.Store.UserByID(r.Context(), pathID(r, "id"))
	if err != nil {
		s.notFound(w, r)
		return
	}
	ms, err := s.Store.UserMemberships(r.Context(), u.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	tiers, _ := s.Store.Tiers(r.Context(), false)
	private := currentUser(r).IsAdmin()
	title := u.PublicName()
	if private {
		title = u.DisplayName()
	}
	s.ok(w, r, views.Member(s.page(w, r, title), views.MemberData{
		Member: u, Memberships: ms, Tiers: tiers, Now: time.Now(), Private: private,
		Roles: []string{store.RoleMember, store.RoleModerator, store.RoleAdmin, store.RoleOwner},
	}))
}

func memberURL(id int64) string { return fmt.Sprintf("/studio/members/%d", id) }

func (s *Server) memberComp(w http.ResponseWriter, r *http.Request) {
	uid := pathID(r, "id")
	tierID, _ := strconv.ParseInt(r.FormValue("tier"), 10, 64)
	if _, err := s.Store.TierByID(r.Context(), tierID); err != nil {
		s.redirectFlash(w, r, memberURL(uid), "error", "Choose a tier.")
		return
	}
	var until *time.Time
	if v := r.FormValue("until"); v != "" {
		t, err := time.Parse("2006-01-02", v)
		if err != nil || t.Before(time.Now()) {
			s.redirectFlash(w, r, memberURL(uid), "error", "The end date must be in the future.")
			return
		}
		until = &t
	}
	if err := s.Billing.GrantComp(r.Context(), uid, tierID, until, strings.TrimSpace(r.FormValue("note"))); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.audit(r, "member.comp", strconv.FormatInt(uid, 10), r.FormValue("tier"))
	s.redirectFlash(w, r, memberURL(uid), "ok", "Complimentary membership granted.")
}

func (s *Server) memberRevoke(w http.ResponseWriter, r *http.Request) {
	uid := pathID(r, "id")
	m, err := s.Store.MembershipByID(r.Context(), pathID(r, "mid"))
	if err != nil || m.UserID != uid || m.Source != store.SourceComp {
		s.notFound(w, r)
		return
	}
	if err := s.Billing.RevokeComp(r.Context(), m); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.audit(r, "member.revoke_comp", strconv.FormatInt(uid, 10), "")
	s.redirectFlash(w, r, memberURL(uid), "ok", "Complimentary membership revoked.")
}

func (s *Server) memberRole(w http.ResponseWriter, r *http.Request) {
	uid := pathID(r, "id")
	role := r.FormValue("role")
	switch role {
	case store.RoleMember, store.RoleModerator, store.RoleAdmin, store.RoleOwner:
	default:
		s.redirectFlash(w, r, memberURL(uid), "error", "Unknown role.")
		return
	}
	if uid == currentUser(r).ID && role != store.RoleOwner {
		s.redirectFlash(w, r, memberURL(uid), "error", "Make someone else owner before giving up the role yourself.")
		return
	}
	if err := s.Store.SetRole(r.Context(), uid, role); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.Access.Forget(uid)
	s.audit(r, "member.role", strconv.FormatInt(uid, 10), role)
	s.redirectFlash(w, r, memberURL(uid), "ok", "Role updated.")
}

func (s *Server) setDisabled(w http.ResponseWriter, r *http.Request, disabled bool) {
	uid := pathID(r, "id")
	target, err := s.Store.UserByID(r.Context(), uid)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if target.IsOwner() || uid == currentUser(r).ID {
		s.redirectFlash(w, r, memberURL(uid), "error", "Owners and your own account can't be disabled.")
		return
	}
	if err := s.Store.SetDisabled(r.Context(), uid, disabled); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.Access.Forget(uid)
	s.audit(r, map[bool]string{true: "member.disable", false: "member.enable"}[disabled], target.Email, "")
	msg := "Account enabled."
	if disabled {
		msg = "Account disabled and signed out. Their Stripe subscription is unchanged — cancel it in Stripe if needed."
	}
	s.redirectFlash(w, r, memberURL(uid), "ok", msg)
}

func (s *Server) memberDisable(w http.ResponseWriter, r *http.Request) { s.setDisabled(w, r, true) }
func (s *Server) memberEnable(w http.ResponseWriter, r *http.Request)  { s.setDisabled(w, r, false) }

func (s *Server) memberChatBan(w http.ResponseWriter, r *http.Request) {
	uid := pathID(r, "id")
	target, err := s.Store.UserByID(r.Context(), uid)
	if err != nil || target.IsStaff() {
		s.notFound(w, r)
		return
	}
	var until *time.Time
	if days, _ := strconv.Atoi(r.FormValue("days")); days > 0 {
		t := time.Now().AddDate(0, 0, days).UTC()
		until = &t
	}
	if err := s.Store.SetChatBan(r.Context(), uid, until); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.Access.Forget(uid) // open chat sockets re-read the viewer on their next message
	s.audit(r, "member.chat_ban", target.Email, r.FormValue("days")+" days")
	msg := "Chat ban lifted."
	if until != nil {
		msg = "Banned from chat until " + until.Format("Jan 2") + "."
	}
	s.redirectFlash(w, r, memberURL(uid), "ok", msg)
}

// --- Settings & activity ------------------------------------------------------

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request) {
	s.ok(w, r, views.Settings(s.page(w, r, "Settings"), s.settingsData(r)))
}

func (s *Server) settingsData(r *http.Request) views.SettingsData {
	ctx := r.Context()
	tiers, _ := s.Store.Tiers(ctx, true)
	_, mtxErr := s.MTX.Paths(ctx)
	budget, hardCap := s.Live.Budget()
	wh := s.Billing.Webhook()
	st := s.Billing.Status(ctx)
	return views.SettingsData{
		CanChangeCurrency: len(tiers) == 0,
		Currencies:        []string{"usd", "eur", "gbp", "cad", "aud", "brl", "jpy"},
		Stripe:            s.Billing.Enabled(),
		Webhook: views.WebhookInfo{URL: s.Cfg.URL("/webhooks/stripe"), Events: billing.WebhookEvents,
			Manual: wh.Manual, EndpointID: wh.EndpointID, Err: wh.Err},
		SMTP:             s.Cfg.SMTP.Enabled(),
		MediaMTXError:    errString(mtxErr),
		Budget:           budget,
		HardCap:          hardCap,
		Retention:        s.Cfg.Limits.RecordingRetentionDays,
		MaxChannels:      s.Cfg.Limits.MaxChannels,
		IsOwner:          currentUser(r).IsOwner(),
		StripeEnv:        s.Cfg.Stripe.Enabled(),
		StripeAccount:    st.AccountID,
		StripeLive:       st.Live,
		StripeSaved:      st.Saved,
		StripeUnreadable: st.Unreadable,
		SwitchPending:    st.SwitchPending,
		Resync:           s.Billing.LastResync(ctx),
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// maxPolicy caps the terms and the privacy policy, in characters.
const maxPolicy = 50_000

func (s *Server) settingsSave(w http.ResponseWriter, r *http.Request) {
	kv := map[string]string{
		"site.name":          strings.TrimSpace(r.FormValue("name")),
		"site.tagline":       strings.TrimSpace(r.FormValue("tagline")),
		"site.about":         strings.TrimSpace(r.FormValue("about")),
		"site.support_email": strings.TrimSpace(r.FormValue("support_email")),
	}
	if kv["site.name"] == "" || len(kv["site.name"]) > 80 {
		s.redirectFlash(w, r, "/studio/settings", "error", "The site name must be 1–80 characters.")
		return
	}
	kv["site.terms"], kv["site.privacy"] = strings.TrimSpace(r.FormValue("terms")), strings.TrimSpace(r.FormValue("privacy"))
	if utf8.RuneCountInString(kv["site.terms"]) > maxPolicy || utf8.RuneCountInString(kv["site.privacy"]) > maxPolicy {
		s.redirectFlash(w, r, "/studio/settings", "error", "The terms and the privacy policy can each be up to 50,000 characters.")
		return
	}
	if a := strings.TrimSpace(r.FormValue("accent")); hexColor.MatchString(a) {
		kv["site.accent"] = strings.ToLower(a)
	}
	if c := strings.ToLower(r.FormValue("currency")); c != "" {
		// Stripe prices are fixed to a currency, so it can't change once a
		// tier has been sold in one.
		if tiers, _ := s.Store.Tiers(r.Context(), true); len(tiers) == 0 && len(c) == 3 {
			kv["site.currency"] = c
		}
	}
	if err := s.Store.SetSettings(r.Context(), kv); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.invalidateSite()
	s.audit(r, "settings.update", "", "")
	s.redirectFlash(w, r, "/studio/settings", "ok", "Settings saved.")
}

// studioKey guards the routes that change the Stripe key saved in the
// studio: owner-only, and gone while STRIPE_SECRET_KEY decides instead.
func (s *Server) studioKey(h http.HandlerFunc) http.HandlerFunc {
	return s.owner(func(w http.ResponseWriter, r *http.Request) {
		if s.Cfg.Stripe.Enabled() {
			s.notFound(w, r)
			return
		}
		h(w, r)
	})
}

func keyMessage(err error) string {
	switch {
	case errors.Is(err, billing.ErrKeyFormat):
		return "That isn't a Stripe secret key. It starts with sk_live_ or sk_test_ (rk_ for a restricted key)."
	case errors.Is(err, billing.ErrKeyRejected):
		return "Stripe didn't accept that key. Copy it again from your Stripe dashboard."
	case errors.Is(err, billing.ErrKeyNoAccount):
		return "That restricted key can't read the account it belongs to. Give it read access to account details, or use the secret key."
	}
	return "Couldn't reach Stripe to check the key. Try again in a moment."
}

func modeName(live bool) string {
	if live {
		return "live mode"
	}
	return "test mode"
}

func (s *Server) stripeKeySave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	key := r.FormValue("key")
	refuse := func(status int, msg string, confirm bool) {
		d := s.settingsData(r)
		d.KeyError, d.ConfirmSwitch = msg, confirm
		s.render(w, r, status, views.Settings(s.page(w, r, "Settings"), d))
	}
	info, err := s.Billing.CheckKey(ctx, key)
	if err != nil {
		if !errors.Is(err, billing.ErrKeyFormat) && !errors.Is(err, billing.ErrKeyRejected) && !errors.Is(err, billing.ErrKeyNoAccount) {
			s.Log.Warn("check stripe key", "err", err)
		}
		refuse(http.StatusUnprocessableEntity, keyMessage(err), false)
		return
	}
	if r.FormValue("confirm_switch") == "" {
		switching, err := s.Billing.IsSwitch(ctx, info)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		if switching {
			// The key isn't echoed back into the page: the owner pastes it again.
			refuse(http.StatusConflict, "", true)
			return
		}
	}
	err = s.Billing.SaveKey(ctx, key, info)
	s.audit(r, "stripe.key_save", info.AccountID, modeName(info.Live))
	if err != nil {
		s.Log.Error("save stripe key", "err", err)
		s.redirectFlash(w, r, "/studio/settings", "error", "Couldn't finish setting up the key: "+err.Error())
		return
	}
	s.redirectFlash(w, r, "/studio/settings", "ok", "Stripe key saved. Payments are on.")
}

func (s *Server) stripeKeyRemove(w http.ResponseWriter, r *http.Request) {
	if err := s.Billing.RemoveKey(r.Context()); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.audit(r, "stripe.key_remove", "", "")
	s.redirectFlash(w, r, "/studio/settings", "ok", "Stripe key removed. Payments are off.")
}

// stripeSwitch finishes moving onto the account or mode of a key that
// changed while the site was down.
func (s *Server) stripeSwitch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	key := s.Cfg.Stripe.SecretKey
	if key == "" {
		key, _ = s.Billing.StoredKey(ctx)
	}
	if key == "" || !s.Billing.Status(ctx).SwitchPending {
		http.Redirect(w, r, "/studio/settings", http.StatusSeeOther)
		return
	}
	info, err := s.Billing.CheckKey(ctx, key)
	if err != nil {
		s.redirectFlash(w, r, "/studio/settings", "error", keyMessage(err))
		return
	}
	err = s.Billing.FinishSwitch(ctx, info)
	s.audit(r, "stripe.switch", info.AccountID, modeName(info.Live))
	if err != nil {
		s.Log.Error("finish stripe switch", "err", err)
		s.redirectFlash(w, r, "/studio/settings", "error", "Couldn't finish switching: "+err.Error())
		return
	}
	s.redirectFlash(w, r, "/studio/settings", "ok", "Switched. Your tiers were recreated on the new account.")
}

func (s *Server) stripeResync(w http.ResponseWriter, r *http.Request) {
	s.resync(w, r, false)
}

func (s *Server) stripeResyncForce(w http.ResponseWriter, r *http.Request) {
	if r.FormValue("confirm") == "" {
		s.redirectFlash(w, r, "/studio/settings", "error", "Tick the box to confirm ending those memberships.")
		return
	}
	s.resync(w, r, true)
}

func (s *Server) resync(w http.ResponseWriter, r *http.Request, force bool) {
	res, err := s.Billing.Resync(r.Context(), force)
	if errors.Is(err, billing.ErrDisabled) {
		s.redirectFlash(w, r, "/studio/settings", "error", "Payments are off.")
		return
	}
	action := "stripe.resync"
	if force {
		action = "stripe.resync_force"
	}
	s.audit(r, action, "", fmt.Sprintf("%d synced, %d ended, %d held", res.Synced, res.Ended, res.Held))
	switch {
	case err != nil:
		s.redirectFlash(w, r, "/studio/settings", "error", "The resync stopped: "+res.Err)
	case res.Held > 0:
		s.redirectFlash(w, r, "/studio/settings", "error", fmt.Sprintf("Stripe no longer has %d active memberships; none were ended.", res.Held))
	default:
		s.redirectFlash(w, r, "/studio/settings", "ok", fmt.Sprintf("Resynced with Stripe: %d synced, %d ended.", res.Synced, res.Ended))
	}
}

func (s *Server) activity(w http.ResponseWriter, r *http.Request) {
	notes, err := s.Store.Notifications(r.Context(), 50)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var log []store.AuditEntry
	if currentUser(r).IsAdmin() {
		log, _ = s.Store.AuditLog(r.Context(), 100, 0)
	}
	s.ok(w, r, views.Activity(s.page(w, r, "Activity"), views.ActivityData{Notes: notes, Log: log}))
}

func (s *Server) markRead(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.MarkNotificationsRead(r.Context()); err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/studio/activity", http.StatusSeeOther)
}
