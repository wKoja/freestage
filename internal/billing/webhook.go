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

	"github.com/stripe/stripe-go/v87"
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
	settingWebhookID     = "stripe.webhook_id"
	settingWebhookSecret = "stripe.webhook_secret"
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
	if !s.Enabled() || s.WebhookSecret != "" {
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
	if id, secret := kv[settingWebhookID], kv[settingWebhookSecret]; id != "" && secret != "" {
		// Verify events with the known secret straight away, even if Stripe's
		// API is unreachable for the check below.
		s.setWebhook(id, secret, nil)
		ep, err := s.Stripe.V1WebhookEndpoints.Retrieve(ctx, id, nil)
		switch {
		case err == nil:
			if ep.URL != target || ep.Status != "enabled" || !hasEvents(ep.EnabledEvents) {
				if _, err := s.Stripe.V1WebhookEndpoints.Update(ctx, id, &stripe.WebhookEndpointUpdateParams{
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
	for ep, err := range s.Stripe.V1WebhookEndpoints.List(ctx, &stripe.WebhookEndpointListParams{}).All(ctx) {
		if err != nil {
			return s.setWebhook("", "", err)
		}
		if ep.Metadata[managedKey] == "1" && ep.URL == target {
			if _, err := s.Stripe.V1WebhookEndpoints.Delete(ctx, ep.ID, nil); err != nil && !isNotFound(err) {
				return s.setWebhook("", "", err)
			}
		}
	}
	ep, err := s.Stripe.V1WebhookEndpoints.Create(ctx, &stripe.WebhookEndpointCreateParams{
		URL:           stripe.String(target),
		EnabledEvents: stripe.StringSlice(WebhookEvents),
		APIVersion:    stripe.String(stripe.APIVersion),
		Description:   stripe.String("Freestage memberships"),
		Metadata:      map[string]string{managedKey: "1"},
	})
	if err != nil {
		return s.setWebhook("", "", err)
	}
	if err := s.Store.SetSettings(ctx, map[string]string{settingWebhookID: ep.ID, settingWebhookSecret: ep.Secret}); err != nil {
		return s.setWebhook("", "", err)
	}
	s.Log.Info("stripe webhook endpoint registered", "endpoint", ep.ID, "url", target)
	return s.setWebhook(ep.ID, ep.Secret, nil)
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
