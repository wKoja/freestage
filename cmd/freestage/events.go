package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"freestage/internal/chat"
	"freestage/internal/config"
	"freestage/internal/mail"
	"freestage/internal/recordings"
	"freestage/internal/store"
	"freestage/internal/web"
)

// liveEmailCooldown limits go-live emails to one per channel per window, so
// a flaky encoder that reconnects every few minutes doesn't spam the list.
const liveEmailCooldown = 3 * time.Hour

// events turns broadcast lifecycle changes into notifications, chat notices
// and emails.
type events struct {
	st    *store.Store
	srv   *web.Server
	cfg   *config.Config
	log   *slog.Logger
	chat  *chat.Hub
	prune *recordings.Pruner
}

func (e *events) siteName(ctx context.Context) string { return e.srv.SiteName(ctx) }

func (e *events) note(ctx context.Context, kind, text, link string) {
	if err := e.st.AddNotification(ctx, kind, text, link); err != nil {
		e.log.Error("add notification", "err", err)
	}
}

func (e *events) started(ctx context.Context, ch store.Channel, b *store.Broadcast) {
	e.note(ctx, "live_started", ch.Title+" went live", fmt.Sprintf("/studio/channels/%d", ch.ID))
	if e.chat != nil {
		e.chat.System(ch.ID, "We're live!")
	}
	won, err := e.st.ClaimLiveNotification(ctx, ch.ID, liveEmailCooldown)
	if err != nil {
		e.log.Error("claim live notification", "err", err)
		return
	}
	if won {
		// Off the tracker's goroutine: the recipient list can be long.
		go e.emailAudience(ch, b)
	}
}

func (e *events) emailAudience(ch store.Channel, b *store.Broadcast) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	recipients, err := e.st.LiveNotificationRecipients(ctx, &ch)
	if err != nil {
		e.log.Error("live notification recipients", "err", err)
		return
	}
	if len(recipients) == 0 {
		return
	}
	site := e.siteName(ctx)
	link := e.cfg.URL("/c/" + ch.Slug)
	msgs := make([]store.Outgoing, 0, len(recipients))
	for _, r := range recipients {
		m := mail.WentLive(site, ch.Title, b.Title, link, e.srv.UnsubscribeURL(r.UserID))
		msgs = append(msgs, store.Outgoing{To: r.Email, Subject: m.Subject, Body: m.Body})
	}
	if err := e.st.EnqueueMails(ctx, msgs); err != nil {
		e.log.Error("enqueue go-live emails", "err", err)
		return
	}
	e.log.Info("go-live emails queued", "channel", ch.Slug, "recipients", len(msgs))
}

func (e *events) ended(ctx context.Context, ch store.Channel, b *store.Broadcast) {
	e.note(ctx, "live_ended", fmt.Sprintf("%s ended after %s · peak %d watching",
		ch.Title, b.Duration().Round(time.Minute), b.PeakViewers), "/studio/broadcasts")
	if e.chat != nil {
		e.chat.System(ch.ID, "The stream has ended. Thanks for watching!")
	}
	if e.prune.Enabled() {
		go func() {
			if err := e.prune.Run(ctx); err != nil && ctx.Err() == nil {
				e.log.Error("prune recordings", "err", err)
			}
		}()
	}
}

func (e *events) budgetAlert(ctx context.Context, percent int, used, budget int64) {
	text := fmt.Sprintf("Delivery is at %d%% of this month's budget (%.1f of %.0f GB)",
		percent, float64(used)/(1<<30), float64(budget)/(1<<30))
	if percent >= 100 && e.cfg.Limits.EgressHardCap {
		text += " — playback is paused until next month"
	}
	e.note(ctx, "budget", text, "/studio")
	admins, err := e.st.AdminRecipients(ctx)
	if err != nil {
		e.log.Error("admin recipients", "err", err)
		return
	}
	m := mail.StaffAlert(e.siteName(ctx), text, e.cfg.URL("/studio"))
	msgs := make([]store.Outgoing, 0, len(admins))
	for _, a := range admins {
		msgs = append(msgs, store.Outgoing{To: a.Email, Subject: m.Subject, Body: m.Body})
	}
	if err := e.st.EnqueueMails(ctx, msgs); err != nil {
		e.log.Error("enqueue budget alert", "err", err)
	}
}
