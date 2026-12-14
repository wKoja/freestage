// Package billing sells memberships through the creator's Stripe account and
// mirrors their state locally.
//
// Stripe owns the money and the subscription lifecycle (trials, dunning,
// proration, cancellation, tax, receipts, the customer portal). This package
// owns only the mapping from a Stripe price to a tier and from a Stripe
// customer to an account, and keeps a local copy of each subscription so that
// access checks never wait on Stripe.
//
// The account is the creator's own. Freestage never holds the money: members
// pay the creator directly, the creator is merchant of record, and Stripe's
// own receipts, dunning and tax settings apply unchanged.
package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stripe/stripe-go/v87"
	"github.com/stripe/stripe-go/v87/webhook"

	"freestage/internal/access"
	"freestage/internal/mail"
	"freestage/internal/store"
)

var (
	ErrDisabled      = errors.New("payments are not configured on this site")
	ErrNotForSale    = errors.New("that membership is not available")
	ErrAlreadyMember = errors.New("you already have a membership")
	ErrNoCustomer    = errors.New("no billing account yet")
	// ErrSignature means a webhook did not come from Stripe (or not with this
	// site's signing secret).
	ErrSignature = errors.New("invalid Stripe webhook signature")
	// ErrWebhookNotReady means the webhook endpoint is still being registered;
	// answering 5xx makes Stripe deliver the event again later.
	ErrWebhookNotReady = errors.New("stripe webhook is not registered yet")
)

type Service struct {
	Store *store.Store
	// WebhookSecret verifies events from an endpoint the creator added by hand
	// (STRIPE_WEBHOOK_SECRET). When empty, RegisterWebhook creates the endpoint
	// and keeps its secret instead.
	WebhookSecret string
	Access        *access.Service
	Log           *slog.Logger
	// URL builds an absolute public URL.
	URL func(path string) string
	// SiteName is used in emails.
	SiteName func(ctx context.Context) string
	// Notify tells staff about something that happened.
	Notify func(ctx context.Context, kind, text, link string)
	// SettingsKey encrypts the secrets kept in settings (see package sealed).
	SettingsKey []byte
	// APIBase is Stripe's API address, empty for the real one; tests point it
	// at a fake.
	APIBase string
	// Background lives as long as the app. Work a request starts but
	// shouldn't wait for (registering the webhook) runs on it.
	Background context.Context

	stripe   atomic.Pointer[stripe.Client] // nil when payments are not configured
	resyncMu sync.Mutex                    // one resync at a time
	regMu    sync.Mutex                    // one webhook registration at a time
	keyMu    sync.Mutex                    // one key change (save, remove, switch) at a time
	mu       sync.Mutex
	webhook  WebhookStatus
	secret   string // signing secret of the endpoint RegisterWebhook manages
}

func (s *Service) Enabled() bool { return s.client() != nil }

// client is the Stripe client for the creator's account, or nil. Read it once
// per operation: the studio can swap it at any time.
func (s *Service) client() *stripe.Client { return s.stripe.Load() }

// SetClient switches payments to another Stripe client, or off with nil.
func (s *Service) SetClient(c *stripe.Client) { s.stripe.Store(c) }

// NewStripeClient builds an SDK client for the creator's account. baseURL is
// empty for Stripe itself; tests point it at a fake.
func NewStripeClient(secretKey, baseURL string, log *slog.Logger) *stripe.Client {
	cfg := &stripe.BackendConfig{
		HTTPClient:        &http.Client{Timeout: 20 * time.Second},
		MaxNetworkRetries: stripe.Int64(2),
		LeveledLogger:     sdkLogger{log},
	}
	if baseURL != "" {
		cfg.URL = stripe.String(baseURL)
	}
	return stripe.NewClient(secretKey, stripe.WithBackends(stripe.NewBackendsWithConfig(cfg)))
}

// sdkLogger sends the SDK's own logging to debug level: every failed call is
// already returned as an error and logged where it is handled.
type sdkLogger struct{ log *slog.Logger }

func (l sdkLogger) Debugf(format string, v ...any) {
	l.log.Debug(fmt.Sprintf(format, v...), "component", "stripe")
}
func (l sdkLogger) Infof(format string, v ...any)  { l.Debugf(format, v...) }
func (l sdkLogger) Warnf(format string, v ...any)  { l.Debugf(format, v...) }
func (l sdkLogger) Errorf(format string, v ...any) { l.Debugf(format, v...) }

func isNotFound(err error) bool {
	var se *stripe.Error
	return errors.As(err, &se) && se.HTTPStatusCode == http.StatusNotFound
}

// TierInput is the editable part of a tier.
type TierInput struct {
	Name         string
	Description  string
	Perks        string
	Rank         int
	MonthlyCents int64
	YearlyCents  int64
}

// ZeroDecimal reports whether Stripe counts a currency in whole units (¥500
// is 500) rather than hundredths ($5.00 is 500).
func ZeroDecimal(currency string) bool {
	switch strings.ToLower(currency) {
	case "jpy", "krw":
		return true
	}
	return false
}

// Validate checks a tier priced in currency. Prices are in minor units and
// must be at least 100 of them: 1.00, or ¥100.
func (in TierInput) Validate(currency string) error {
	least := "1.00"
	if ZeroDecimal(currency) {
		least = "100"
	}
	switch {
	case in.Name == "":
		return errors.New("name is required")
	case in.Rank < 1:
		return errors.New("rank must be 1 or more")
	case in.MonthlyCents < 100:
		return errors.New("monthly price must be at least " + least)
	case in.YearlyCents != 0 && in.YearlyCents < 100:
		return errors.New("yearly price must be at least " + least + ", or empty for no yearly option")
	}
	return nil
}

func createProduct(ctx context.Context, c *stripe.Client, name, description string, tierID int64) (*stripe.Product, error) {
	p := &stripe.ProductCreateParams{Name: stripe.String(name)}
	if description != "" {
		p.Description = stripe.String(description)
	}
	if tierID != 0 {
		p.AddMetadata("freestage_tier_id", strconv.FormatInt(tierID, 10))
	}
	return c.V1Products.Create(ctx, p)
}

func updateProduct(ctx context.Context, c *stripe.Client, t *store.Tier, active bool) error {
	p := &stripe.ProductUpdateParams{Name: stripe.String(t.Name), Active: stripe.Bool(active)}
	if t.Description != "" {
		p.Description = stripe.String(t.Description)
	} else {
		p.UnsetFields = []stripe.ProductUpdateParamsUnsetField{stripe.ProductUpdateParamsUnsetFieldDescription}
	}
	_, err := c.V1Products.Update(ctx, t.StripeProductID, p)
	return err
}

func archivePrice(ctx context.Context, c *stripe.Client, id string) error {
	_, err := c.V1Prices.Update(ctx, id, &stripe.PriceUpdateParams{Active: stripe.Bool(false)})
	return err
}

// CreateTier creates a tier and its Stripe product and prices.
func (s *Service) CreateTier(ctx context.Context, in TierInput, currency string) (*store.Tier, error) {
	c := s.client()
	if c == nil {
		return nil, ErrDisabled
	}
	if err := in.Validate(currency); err != nil {
		return nil, err
	}
	prod, err := createProduct(ctx, c, in.Name, in.Description, 0)
	if err != nil {
		return nil, err
	}
	t, err := s.Store.CreateTier(ctx, &store.Tier{
		Name: in.Name, Description: in.Description, Perks: in.Perks, Rank: in.Rank,
		MonthlyCents: in.MonthlyCents, YearlyCents: in.YearlyCents, Currency: currency, StripeProductID: prod.ID,
	})
	if err != nil {
		return nil, err
	}
	return t, s.syncPrices(ctx, c, t)
}

// UpdateTier saves changes. A changed price creates a new Stripe price and
// retires the old one; existing members stay on the price they signed up at.
func (s *Service) UpdateTier(ctx context.Context, id int64, in TierInput) error {
	c := s.client()
	if c == nil {
		return ErrDisabled
	}
	t, err := s.Store.TierByID(ctx, id)
	if err != nil {
		return err
	}
	if t.ArchivedAt != nil {
		// Saving would reactivate its Stripe product and prices.
		return errors.New("this tier is archived; create a new one instead")
	}
	if err := in.Validate(t.Currency); err != nil {
		return err
	}
	t.Name, t.Description, t.Perks, t.Rank = in.Name, in.Description, in.Perks, in.Rank
	t.MonthlyCents, t.YearlyCents = in.MonthlyCents, in.YearlyCents
	if t.StripeProductID == "" {
		prod, err := createProduct(ctx, c, t.Name, t.Description, t.ID)
		if err != nil {
			return err
		}
		t.StripeProductID = prod.ID
	} else if err := updateProduct(ctx, c, t, true); err != nil {
		return err
	}
	if err := s.Store.UpdateTier(ctx, t); err != nil {
		return err
	}
	return s.syncPrices(ctx, c, t)
}

// ArchiveTier stops selling a tier. Current members keep it until they cancel.
func (s *Service) ArchiveTier(ctx context.Context, id int64) error {
	t, err := s.Store.TierByID(ctx, id)
	if err != nil {
		return err
	}
	if c := s.client(); c != nil && t.StripeProductID != "" {
		for _, iv := range []string{"month", "year"} {
			if p, err := s.Store.ActiveTierPrice(ctx, t.ID, iv); err == nil {
				if err := archivePrice(ctx, c, p.StripePriceID); err != nil {
					return err
				}
				if err := s.Store.DeactivateTierPrice(ctx, p.StripePriceID); err != nil {
					return err
				}
			}
		}
		if err := updateProduct(ctx, c, t, false); err != nil {
			return err
		}
	}
	return s.Store.ArchiveTier(ctx, id)
}

func createPrice(ctx context.Context, c *stripe.Client, product, currency, interval string, amount int64) (*stripe.Price, error) {
	return c.V1Prices.Create(ctx, &stripe.PriceCreateParams{
		Product:    stripe.String(product),
		UnitAmount: stripe.Int64(amount),
		Currency:   stripe.String(currency),
		Recurring:  &stripe.PriceCreateRecurringParams{Interval: stripe.String(interval)},
	})
}

// syncPrices makes the active Stripe prices match the tier's amounts.
func (s *Service) syncPrices(ctx context.Context, c *stripe.Client, t *store.Tier) error {
	for _, want := range []struct {
		interval string
		amount   int64
	}{{"month", t.MonthlyCents}, {"year", t.YearlyCents}} {
		cur, err := s.Store.ActiveTierPrice(ctx, t.ID, want.interval)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if cur != nil && cur.AmountCents == want.amount && cur.Currency == t.Currency {
			continue
		}
		if cur != nil {
			if err := archivePrice(ctx, c, cur.StripePriceID); err != nil {
				return err
			}
			if err := s.Store.DeactivateTierPrice(ctx, cur.StripePriceID); err != nil {
				return err
			}
		}
		if want.amount == 0 {
			continue
		}
		p, err := createPrice(ctx, c, t.StripeProductID, t.Currency, want.interval, want.amount)
		if err != nil {
			return err
		}
		if err := s.Store.AddTierPrice(ctx, store.TierPrice{StripePriceID: p.ID, TierID: t.ID, Interval: want.interval,
			AmountCents: want.amount, Currency: t.Currency, Active: true}); err != nil {
			return err
		}
	}
	return nil
}

// Checkout starts a Stripe Checkout session and returns its URL.
func (s *Service) Checkout(ctx context.Context, u *store.User, tierID int64, interval string) (string, error) {
	c := s.client()
	if c == nil {
		return "", ErrDisabled
	}
	if interval != "year" {
		interval = "month"
	}
	t, err := s.Store.TierByID(ctx, tierID)
	if err != nil || t.ArchivedAt != nil {
		return "", ErrNotForSale
	}
	price, err := s.Store.ActiveTierPrice(ctx, tierID, interval)
	if err != nil {
		return "", ErrNotForSale
	}
	// One paid subscription per member. Changing tier happens in the Stripe
	// portal, which prorates; a second checkout would double-bill.
	ms, err := s.Store.UserMemberships(ctx, u.ID)
	if err != nil {
		return "", err
	}
	for i := range ms {
		if ms[i].Source == store.SourceStripe && ms[i].Active(time.Now()) {
			return "", ErrAlreadyMember
		}
	}
	customer, err := s.ensureCustomer(ctx, c, u)
	if err != nil {
		return "", err
	}
	uid, tid := strconv.FormatInt(u.ID, 10), strconv.FormatInt(tierID, 10)
	meta := map[string]string{"freestage_user_id": uid, "freestage_tier_id": tid}
	sess, err := c.V1CheckoutSessions.Create(ctx, &stripe.CheckoutSessionCreateParams{
		Mode:                stripe.String(string(stripe.CheckoutSessionModeSubscription)),
		Customer:            stripe.String(customer),
		LineItems:           []*stripe.CheckoutSessionCreateLineItemParams{{Price: stripe.String(price.StripePriceID), Quantity: stripe.Int64(1)}},
		SuccessURL:          stripe.String(s.URL("/account/welcome?session_id={CHECKOUT_SESSION_ID}")),
		CancelURL:           stripe.String(s.URL("/membership")),
		ClientReferenceID:   stripe.String(uid),
		Metadata:            meta,
		SubscriptionData:    &stripe.CheckoutSessionCreateSubscriptionDataParams{Metadata: meta},
		AllowPromotionCodes: stripe.Bool(true),
	})
	if err != nil {
		return "", err
	}
	return sess.URL, nil
}

func (s *Service) ensureCustomer(ctx context.Context, sc *stripe.Client, u *store.User) (string, error) {
	if u.StripeCustomerID != "" {
		return u.StripeCustomerID, nil
	}
	p := &stripe.CustomerCreateParams{Email: stripe.String(u.Email)}
	if u.Name != "" {
		p.Name = stripe.String(u.Name)
	}
	p.AddMetadata("freestage_user_id", strconv.FormatInt(u.ID, 10))
	// A double-submitted checkout must not create two customers. The key
	// includes the email because replaying a key with different parameters is
	// an error, and a member may change address within the key's lifetime.
	p.SetIdempotencyKey(fmt.Sprintf("customer-%d-%x", u.ID, emailHash(u.Email)))
	c, err := sc.V1Customers.Create(ctx, p)
	if err != nil {
		return "", err
	}
	if err := s.Store.SetStripeCustomer(ctx, u.ID, c.ID); err != nil {
		return "", err
	}
	u.StripeCustomerID = c.ID
	return c.ID, nil
}

// CompleteCheckout syncs the subscription behind a finished checkout right
// away, so a member returning from Stripe has access before the webhook
// arrives. The webhook still runs and is idempotent with this.
func (s *Service) CompleteCheckout(ctx context.Context, u *store.User, sessionID string) error {
	c := s.client()
	if c == nil || sessionID == "" {
		return nil
	}
	sess, err := c.V1CheckoutSessions.Retrieve(ctx, sessionID, nil)
	if err != nil {
		return err
	}
	if sess.ClientReferenceID != strconv.FormatInt(u.ID, 10) || sess.Subscription == nil {
		return nil
	}
	return s.SyncSubscription(ctx, sess.Subscription.ID)
}

// Portal returns a Stripe customer portal URL for managing the membership.
func (s *Service) Portal(ctx context.Context, u *store.User) (string, error) {
	c := s.client()
	if c == nil {
		return "", ErrDisabled
	}
	if u.StripeCustomerID == "" {
		return "", ErrNoCustomer
	}
	p, err := c.V1BillingPortalSessions.Create(ctx, &stripe.BillingPortalSessionCreateParams{
		Customer:  stripe.String(u.StripeCustomerID),
		ReturnURL: stripe.String(s.URL("/account")),
	})
	if err != nil {
		return "", err
	}
	return p.URL, nil
}

// HandleWebhook verifies and applies one Stripe event. A returned error makes
// the handler answer 5xx so Stripe retries; signature failures are reported
// as ErrSignature.
func (s *Service) HandleWebhook(ctx context.Context, payload []byte, signature string) error {
	secret := s.webhookSecret()
	if secret == "" {
		return ErrWebhookNotReady
	}
	// Only the event's ID, type and object ID are read from the payload; every
	// object is then fetched from the API at the SDK's version. So an endpoint
	// on another API version (one the creator added by hand) works unchanged.
	ev, err := webhook.ConstructEventWithOptions(payload, signature, secret, webhook.ConstructEventOptions{
		Tolerance:                5 * time.Minute,
		IgnoreAPIVersionMismatch: true,
	})
	if err != nil {
		for _, sig := range []error{stripe.ErrWebhookInvalidHeader, stripe.ErrWebhookNoValidSignature,
			stripe.ErrWebhookNotSigned, stripe.ErrWebhookTooOld} {
			if errors.Is(err, sig) {
				return fmt.Errorf("%w: %v", ErrSignature, err)
			}
		}
		return err
	}
	fresh, err := s.Store.ClaimStripeEvent(ctx, ev.ID, string(ev.Type))
	if err != nil {
		return err
	}
	if !fresh {
		return nil
	}
	if err := s.handle(ctx, &ev); err != nil {
		if rerr := s.Store.ReleaseStripeEvent(ctx, ev.ID); rerr != nil {
			s.Log.Error("release stripe event", "err", rerr)
		}
		return err
	}
	return nil
}

func (s *Service) handle(ctx context.Context, ev *stripe.Event) error {
	var obj struct {
		ID string `json:"id"`
	}
	if ev.Data == nil || json.Unmarshal(ev.Data.Raw, &obj) != nil || obj.ID == "" {
		return nil
	}
	c := s.client()
	if c == nil {
		return ErrDisabled // answered 5xx: Stripe delivers it again once payments are back
	}
	switch ev.Type {
	case "checkout.session.completed":
		cs, err := c.V1CheckoutSessions.Retrieve(ctx, obj.ID, nil)
		if err != nil {
			return err
		}
		if cs.Mode != stripe.CheckoutSessionModeSubscription || cs.Subscription == nil {
			return nil
		}
		// Only sessions this site created link a customer: a Payment Link on
		// the same Stripe account lets the buyer set client_reference_id, but
		// not the session's metadata.
		ref := cs.ClientReferenceID
		if uid, err := strconv.ParseInt(ref, 10, 64); err == nil && cs.Customer != nil && cs.Metadata["freestage_user_id"] == ref {
			if u, err := s.Store.UserByID(ctx, uid); err == nil && u.StripeCustomerID == "" {
				if err := s.Store.SetStripeCustomer(ctx, uid, cs.Customer.ID); err != nil {
					return err
				}
			}
		}
		return s.SyncSubscription(ctx, cs.Subscription.ID)

	case "customer.subscription.created", "customer.subscription.updated", "customer.subscription.deleted",
		"customer.subscription.paused", "customer.subscription.resumed":
		// Re-read rather than trusting the payload: events can arrive out of
		// order, and the current object is always right.
		return s.SyncSubscription(ctx, obj.ID)

	case "invoice.paid":
		inv, err := c.V1Invoices.Retrieve(ctx, obj.ID, nil)
		if err != nil {
			return err
		}
		if inv.AmountPaid <= 0 {
			return nil
		}
		// Only members' payments count: the Stripe account may sell other
		// things, and their invoices would inflate the revenue figures.
		if inv.Customer == nil {
			return nil
		}
		u, err := s.Store.UserByStripeCustomer(ctx, inv.Customer.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		p := store.Payment{InvoiceID: inv.ID, UserID: &u.ID, AmountCents: inv.AmountPaid, Currency: string(inv.Currency),
			PaidAt: time.Unix(ev.Created, 0)}
		if inv.StatusTransitions != nil && inv.StatusTransitions.PaidAt != 0 {
			p.PaidAt = time.Unix(inv.StatusTransitions.PaidAt, 0)
		}
		return s.Store.RecordPayment(ctx, p)
	}
	return nil
}

// SyncSubscription mirrors one Stripe subscription into memberships.
func (s *Service) SyncSubscription(ctx context.Context, id string) error {
	c := s.client()
	if c == nil {
		return ErrDisabled
	}
	sub, err := c.V1Subscriptions.Retrieve(ctx, id, nil)
	if isNotFound(err) {
		s.Log.Warn("stripe subscription not found", "subscription", id)
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.syncSubscription(ctx, sub)
	return err
}

// syncSubscription mirrors sub, reporting whether it is one of this site's
// memberships (a price it sells, a member it knows).
func (s *Service) syncSubscription(ctx context.Context, sub *stripe.Subscription) (bool, error) {
	id := sub.ID
	if sub.Items == nil || len(sub.Items.Data) == 0 || sub.Items.Data[0].Price == nil {
		return false, nil
	}
	item := sub.Items.Data[0]
	price := item.Price
	tierID := int64(0)
	if tp, err := s.Store.TierPriceByStripeID(ctx, price.ID); err == nil {
		tierID = tp.TierID
	} else if v, err := strconv.ParseInt(sub.Metadata["freestage_tier_id"], 10, 64); err == nil {
		tierID = v
	}
	if tierID == 0 {
		// A subscription to something this site does not sell (another product
		// on the same Stripe account). Not ours; nothing to retry.
		s.Log.Info("ignoring subscription for unknown price", "subscription", id, "price", price.ID)
		return false, nil
	}
	var u *store.User
	if uid, err := strconv.ParseInt(sub.Metadata["freestage_user_id"], 10, 64); err == nil {
		u, _ = s.Store.UserByID(ctx, uid)
	}
	if u == nil && sub.Customer != nil {
		u, _ = s.Store.UserByStripeCustomer(ctx, sub.Customer.ID)
	}
	if u == nil {
		s.Log.Warn("subscription for unknown customer", "subscription", id)
		return false, nil
	}
	interval := "month"
	if price.Recurring != nil && price.Recurring.Interval == stripe.PriceRecurringIntervalYear {
		interval = "year"
	}
	var periodEnd *time.Time
	if item.CurrentPeriodEnd != 0 {
		t := time.Unix(item.CurrentPeriodEnd, 0).UTC()
		periodEnd = &t
	}
	status := string(sub.Status)
	prev, err := s.Store.UpsertStripeMembership(ctx, store.StripeMembership{
		UserID: u.ID, TierID: tierID, SubscriptionID: sub.ID, PriceID: price.ID, Status: status,
		Interval: interval, AmountCents: price.UnitAmount, Currency: string(price.Currency),
		CurrentPeriodEnd: periodEnd, CancelAtPeriodEnd: sub.CancelAtPeriodEnd,
	})
	if err != nil {
		return false, err
	}
	s.Access.Forget(u.ID)
	s.announce(ctx, u, tierID, prev, status)
	return true, nil
}

func grants(status string) bool {
	return status == "active" || status == "trialing" || status == "past_due"
}

func (s *Service) announce(ctx context.Context, u *store.User, tierID int64, prev, cur string) {
	tierName := ""
	if t, err := s.Store.TierByID(ctx, tierID); err == nil {
		tierName = t.Name
	}
	link := fmt.Sprintf("/studio/members/%d", u.ID)
	switch {
	case grants(cur) && !grants(prev):
		s.Notify(ctx, "member_joined", fmt.Sprintf("New %s member: %s", tierName, u.Email), link)
		site := s.SiteName(ctx)
		m := mail.WelcomeMember(site, tierName, s.URL("/account"))
		if err := s.Store.EnqueueMail(ctx, u.Email, m.Subject, m.Body); err != nil {
			s.Log.Error("enqueue welcome", "err", err)
		}
	case grants(prev) && !grants(cur):
		s.Notify(ctx, "member_left", fmt.Sprintf("Membership ended: %s (%s)", u.Email, tierName), link)
	case cur == "past_due" && prev != "past_due":
		s.Notify(ctx, "payment_failed", fmt.Sprintf("Payment failed for %s; Stripe is retrying", u.Email), link)
	}
}

// GrantComp gives a member complimentary access.
func (s *Service) GrantComp(ctx context.Context, userID, tierID int64, until *time.Time, note string) error {
	if err := s.Store.GrantComp(ctx, userID, tierID, until, note); err != nil {
		return err
	}
	s.Access.Forget(userID)
	return nil
}

func (s *Service) RevokeComp(ctx context.Context, m *store.Membership) error {
	if err := s.Store.RevokeComp(ctx, m.ID); err != nil {
		return err
	}
	s.Access.Forget(m.UserID)
	return nil
}
