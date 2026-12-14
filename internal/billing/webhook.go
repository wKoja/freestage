package billing

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v87"

	"freestage/internal/sealed"
)

// WebhookEvents are the events memberships need.
var WebhookEvents = []string{
	"checkout.session.completed",
	"customer.subscription.created",
	"customer.subscription.updated",
	"customer.subscription.deleted",
	"customer.subscription.paused",
	"customer.subscription.resumed",
	"invoice.paid",
}

const (
	settingWebhookID = "stripe.webhook_id"
	// settingWebhookSecret is the endpoint's signing secret, sealed with
	// SettingsKey. Earlier versions kept it in plain text under
	// settingPlainWebhookSecret; MigrateSettings moves it.
	settingWebhookSecret      = "stripe.webhook_secret_enc"
	settingPlainWebhookSecret = "stripe.webhook_secret"
	// managedKey marks endpoints this site created, so a lost secret can be
	// replaced without touching endpoints the creator made for other tools.
	managedKey = "freestage_managed"
)

// ErrWebhookAddress means Stripe could not deliver to this site's address, so
// registering would fail on every attempt.
var ErrWebhookAddress = errors.New("stripe can only send webhooks to a public https:// address")

// WebhookStatus says how Stripe reaches this site, for the studio.
type WebhookStatus struct {
	Manual     bool   // STRIPE_WEBHOOK_SECRET: an endpoint the creator added by hand
	EndpointID string // set once RegisterWebhook succeeded
	Err        string // why registering failed, if it did
}

func (s *Service) Webhook() WebhookStatus {
	if s.WebhookSecret != "" {
		return WebhookStatus{Manual: true}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.webhook
}

func (s *Service) webhookSecret() string {
	if s.WebhookSecret != "" {
		return s.WebhookSecret
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.secret
}

func (s *Service) setWebhook(id, secret string, err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.webhook.Err = err.Error()
		return err
	}
	s.webhook, s.secret = WebhookStatus{EndpointID: id}, secret
	return nil
}

// RegisterWebhook makes the creator's Stripe account send this site the events
// memberships need, so connecting Stripe takes only the secret key.
//
// It keeps one endpoint, remembered in settings with its signing secret
// (Stripe reveals a secret only when the endpoint is created). On later starts
// it repairs that endpoint's URL and events if they drifted, and recreates it
// if it was deleted in the dashboard.
func (s *Service) RegisterWebhook(ctx context.Context) error {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	c := s.client()
	if c == nil || s.WebhookSecret != "" {
		return nil
	}
	target := s.URL("/webhooks/stripe")
	if !publicHTTPS(target) {
		return s.setWebhook("", "", fmt.Errorf("%w, and this site is at %s; set STRIPE_WEBHOOK_SECRET instead "+
			"(for local testing, from `stripe listen --forward-to`)", ErrWebhookAddress, target))
	}
	kv, err := s.Store.Settings(ctx)
	if err != nil {
		return s.setWebhook("", "", err)
	}
	// A secret sealed under another instance secret can't be read, which is
	// the same as having lost it: the endpoint is replaced below.
	secret, _ := sealed.Open(s.SettingsKey, kv[settingWebhookSecret])
	if id := kv[settingWebhookID]; id != "" && secret != "" {
		// Verify events with the known secret straight away, even if Stripe's
		// API is unreachable for the check below.
		s.setWebhook(id, secret, nil)
		ep, err := c.V1WebhookEndpoints.Retrieve(ctx, id, nil)
		switch {
		case err == nil:
			if ep.URL != target || ep.Status != "enabled" || !hasEvents(ep.EnabledEvents) {
				if _, err := c.V1WebhookEndpoints.Update(ctx, id, &stripe.WebhookEndpointUpdateParams{
					URL:           stripe.String(target),
					EnabledEvents: stripe.StringSlice(WebhookEvents),
					Disabled:      stripe.Bool(false),
				}); err != nil {
					return s.setWebhook("", "", err)
				}
				s.Log.Info("stripe webhook endpoint updated", "endpoint", id, "url", target)
			}
			return s.setWebhook(id, secret, nil)
		case !isNotFound(err):
			return s.setWebhook("", "", err)
		}
		// Deleted in the dashboard, or a different Stripe account or mode
		// (test vs live) than when it was created: make a new one.
	}

	// Endpoints this site made before but whose secret is gone (a database
	// restored from an older backup) can never be verified; replace them.
	for ep, err := range c.V1WebhookEndpoints.List(ctx, &stripe.WebhookEndpointListParams{}).All(ctx) {
		if err != nil {
			return s.setWebhook("", "", err)
		}
		if ep.Metadata[managedKey] == "1" && ep.URL == target {
			if _, err := c.V1WebhookEndpoints.Delete(ctx, ep.ID, nil); err != nil && !isNotFound(err) {
				return s.setWebhook("", "", err)
			}
		}
	}
	ep, err := c.V1WebhookEndpoints.Create(ctx, &stripe.WebhookEndpointCreateParams{
		URL:           stripe.String(target),
		EnabledEvents: stripe.StringSlice(WebhookEvents),
		APIVersion:    stripe.String(stripe.APIVersion),
		Description:   stripe.String("Freestage memberships"),
		Metadata:      map[string]string{managedKey: "1"},
	})
	if err != nil {
		return s.setWebhook("", "", err)
	}
	enc, err := sealed.Seal(s.SettingsKey, ep.Secret)
	if err != nil {
		return s.setWebhook("", "", err)
	}
	if err := s.Store.SetSettings(ctx, map[string]string{settingWebhookID: ep.ID, settingWebhookSecret: enc}); err != nil {
		return s.setWebhook("", "", err)
	}
	s.Log.Info("stripe webhook endpoint registered", "endpoint", ep.ID, "url", target)
	return s.setWebhook(ep.ID, ep.Secret, nil)
}

// KeepWebhookRegistered registers the webhook endpoint, retrying while
// Stripe is unreachable. Until it succeeds Stripe holds events and
// redelivers them.
func (s *Service) KeepWebhookRegistered(ctx context.Context) {
	wait := time.Minute
	for {
		err := s.RegisterWebhook(ctx)
		if err == nil || ctx.Err() != nil {
			return
		}
		if errors.Is(err, ErrWebhookAddress) {
			s.Log.Warn("stripe webhook not registered", "err", err)
			return
		}
		s.Log.Error("register stripe webhook", "err", err, "retry_in", wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, 30*time.Minute)
	}
}

// MigrateSettings seals a webhook secret an earlier version stored in plain
// text. Run it before RegisterWebhook. A plain value always wins over a
// sealed one: it can only be there if an older version ran since, and that
// version registered the endpoint it holds.
func (s *Service) MigrateSettings(ctx context.Context) error {
	kv, err := s.Store.Settings(ctx)
	if err != nil {
		return err
	}
	plain, ok := kv[settingPlainWebhookSecret]
	if !ok {
		return nil
	}
	if plain != "" {
		enc, err := sealed.Seal(s.SettingsKey, plain)
		if err != nil {
			return err
		}
		if err := s.Store.SetSettings(ctx, map[string]string{settingWebhookSecret: enc}); err != nil {
			return err
		}
	}
	return s.Store.DeleteSettings(ctx, settingPlainWebhookSecret)
}

func hasEvents(enabled []string) bool {
	if slices.Contains(enabled, "*") {
		return true
	}
	for _, e := range WebhookEvents {
		if !slices.Contains(enabled, e) {
			return false
		}
	}
	return true
}

// publicHTTPS reports whether Stripe could deliver to u: https, and not a
// loopback, private or link-local address.
func publicHTTPS(u string) bool {
	p, err := url.Parse(u)
	if err != nil || p.Scheme != "https" {
		return false
	}
	host := strings.ToLower(p.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return !(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified())
	}
	return true
}

func emailHash(email string) []byte {
	sum := sha256.Sum256([]byte(email))
	return sum[:6]
}
