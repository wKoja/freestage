package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v87"
	"github.com/stripe/stripe-go/v87/webhook"

	"freestage/internal/access"
	"freestage/internal/store"
)

// fakeStripe answers the calls billing makes through the SDK, recording each
// request with its form body.
type fakeStripe struct {
	mu       sync.Mutex
	objects  map[string]map[string]any // GET-able objects by path, e.g. /v1/subscriptions/sub_1
	webhooks map[string]map[string]any
	calls    []string
	n        int
}

func (f *fakeStripe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r.ParseForm()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path+" "+r.Form.Encode())
	f.n++
	w.Header().Set("Content-Type", "application/json")
	notFound := func() {
		w.WriteHeader(404)
		io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"No such object"}}`)
	}
	path := r.URL.Path
	switch {
	case r.Method == "POST" && path == "/v1/products":
		fmt.Fprintf(w, `{"id":"prod_%d"}`, f.n)
	case r.Method == "POST" && path == "/v1/prices":
		fmt.Fprintf(w, `{"id":"price_%d","unit_amount":%s,"currency":%q}`, f.n, r.Form.Get("unit_amount"), r.Form.Get("currency"))
	case r.Method == "POST" && (strings.HasPrefix(path, "/v1/prices/") || strings.HasPrefix(path, "/v1/products/")):
		io.WriteString(w, `{}`)
	case r.Method == "POST" && path == "/v1/customers":
		io.WriteString(w, `{"id":"cus_1"}`)
	case r.Method == "POST" && path == "/v1/checkout/sessions":
		io.WriteString(w, `{"id":"cs_1","url":"https://checkout.stripe.com/c/pay/cs_1"}`)

	case path == "/v1/webhook_endpoints" && r.Method == "GET":
		var data []any
		for _, ep := range f.webhooks {
			data = append(data, ep)
		}
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "url": path, "has_more": false, "data": data})
	case path == "/v1/webhook_endpoints" && r.Method == "POST":
		id := fmt.Sprintf("we_%d", f.n)
		ep := map[string]any{"id": id, "url": r.Form.Get("url"), "status": "enabled", "api_version": r.Form.Get("api_version"),
			"enabled_events": formList(r, "enabled_events"), "metadata": map[string]string{managedKey: r.Form.Get("metadata[" + managedKey + "]")}}
		f.webhooks[id] = ep
		withSecret := map[string]any{"secret": "whsec_" + id}
		for k, v := range ep {
			withSecret[k] = v
		}
		json.NewEncoder(w).Encode(withSecret)
	case strings.HasPrefix(path, "/v1/webhook_endpoints/"):
		id := strings.TrimPrefix(path, "/v1/webhook_endpoints/")
		ep, ok := f.webhooks[id]
		if !ok {
			notFound()
			return
		}
		switch r.Method {
		case "DELETE":
			delete(f.webhooks, id)
			fmt.Fprintf(w, `{"id":%q,"deleted":true}`, id)
			return
		case "POST":
			if u := r.Form.Get("url"); u != "" {
				ep["url"] = u
			}
			if ev := formList(r, "enabled_events"); len(ev) > 0 {
				ep["enabled_events"] = ev
			}
		}
		json.NewEncoder(w).Encode(ep)

	case r.Method == "GET":
		obj, ok := f.objects[path]
		if !ok {
			notFound()
			return
		}
		json.NewEncoder(w).Encode(obj)
	default:
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"message":"unhandled"}}`)
	}
}

// formList reads an array parameter, which the SDK sends as name[0], name[1]...
func formList(r *http.Request, name string) []string {
	var out []string
	for i := 0; ; i++ {
		v, ok := r.Form[fmt.Sprintf("%s[%d]", name, i)]
		if !ok {
			return out
		}
		out = append(out, v...)
	}
}

func (f *fakeStripe) put(path string, obj map[string]any) {
	f.mu.Lock()
	f.objects[path] = obj
	f.mu.Unlock()
}

func (f *fakeStripe) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

type fixture struct {
	svc   *Service
	st    *store.Store
	fake  *fakeStripe
	notes []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	fake := &fakeStripe{objects: map[string]map[string]any{}, webhooks: map[string]map[string]any{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	f := &fixture{st: st, fake: fake}
	f.svc = &Service{
		Store: st, Stripe: NewStripeClient("sk_test", srv.URL, log), WebhookSecret: "whsec_test",
		Access: access.NewService(st), Log: log,
		URL:      func(p string) string { return "https://site.example" + p },
		SiteName: func(context.Context) string { return "Site" },
		Notify:   func(_ context.Context, kind, text, _ string) { f.notes = append(f.notes, kind+": "+text) },
	}
	return f
}

// event builds a signed webhook delivery. apiVersion is the endpoint's, which
// may differ from the SDK's.
func event(id, typ, objectID, apiVersion, secret string) ([]byte, string) {
	body, _ := json.Marshal(map[string]any{"id": id, "object": "event", "type": typ, "api_version": apiVersion,
		"created": time.Now().Unix(), "data": map[string]any{"object": map[string]any{"id": objectID}}})
	signed := webhook.GenerateTestSignedPayload(&webhook.UnsignedPayload{Payload: body, Secret: secret, Timestamp: time.Now()})
	return body, signed.Header
}

func (f *fixture) webhook(t *testing.T, id, typ, objectID string) error {
	t.Helper()
	body, sig := event(id, typ, objectID, stripe.APIVersion, "whsec_test")
	return f.svc.HandleWebhook(context.Background(), body, sig)
}

func TestTierPriceChangeGrandfathersOldPrice(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	tier, err := f.svc.CreateTier(ctx, TierInput{Name: "Supporter", Description: "Back the show", Rank: 1, MonthlyCents: 500, YearlyCents: 5000}, "usd")
	if err != nil {
		t.Fatal(err)
	}
	month, _ := f.st.ActiveTierPrice(ctx, tier.ID, "month")
	if month == nil || month.AmountCents != 500 {
		t.Fatalf("monthly price = %+v", month)
	}
	old := month.StripePriceID

	if err := f.svc.UpdateTier(ctx, tier.ID, TierInput{Name: "Supporter", Rank: 1, MonthlyCents: 700, YearlyCents: 5000}); err != nil {
		t.Fatal(err)
	}
	month, _ = f.st.ActiveTierPrice(ctx, tier.ID, "month")
	if month.AmountCents != 700 || month.StripePriceID == old {
		t.Fatalf("expected a new 7.00 price, got %+v", month)
	}
	// Subscriptions on the retired price must still resolve to the tier.
	if p, err := f.st.TierPriceByStripeID(ctx, old); err != nil || p.TierID != tier.ID || p.Active {
		t.Fatalf("old price should remain mapped but inactive: %+v %v", p, err)
	}
	// The yearly price did not change and must not be re-created.
	if n := f.fake.count("POST /v1/prices "); n != 3 {
		t.Fatalf("price creations = %d, want 3 (month, year, new month)", n)
	}
	// Clearing the description unsets it on the product rather than leaving
	// the old text on Stripe's checkout page.
	if f.fake.count("POST /v1/products/prod_1 active=true&description=&name=Supporter") != 1 {
		t.Fatalf("product update should unset the description; calls = %v", f.fake.calls)
	}
}

func TestSubscriptionLifecycleViaWebhooks(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	tier, _ := f.svc.CreateTier(ctx, TierInput{Name: "Supporter", Rank: 1, MonthlyCents: 500}, "usd")
	price, _ := f.st.ActiveTierPrice(ctx, tier.ID, "month")
	u, _ := f.st.CreateUser(ctx, "fan@example.com", "Fan", "h", store.RoleMember)

	url, err := f.svc.Checkout(ctx, u, tier.ID, "month")
	if err != nil || !strings.HasPrefix(url, "https://checkout.stripe.com/") {
		t.Fatalf("checkout: %q %v", url, err)
	}
	u, _ = f.st.UserByID(ctx, u.ID)
	if u.StripeCustomerID != "cus_1" {
		t.Fatalf("customer not linked: %q", u.StripeCustomerID)
	}
	if f.fake.count("POST /v1/checkout/sessions ") != 1 || !strings.Contains(f.fake.calls[len(f.fake.calls)-1], "subscription_data%5Bmetadata%5D%5Bfreestage_user_id%5D") {
		t.Fatalf("checkout should carry the member's id into the subscription: %v", f.fake.calls)
	}

	sub := map[string]any{
		"id": "sub_1", "object": "subscription", "customer": "cus_1", "status": "active", "cancel_at_period_end": false,
		"metadata": map[string]string{"freestage_user_id": fmt.Sprint(u.ID)},
		"items": map[string]any{"object": "list", "data": []any{map[string]any{
			"id":                 "si_1",
			"current_period_end": time.Now().Add(30 * 24 * time.Hour).Unix(),
			"price":              map[string]any{"id": price.StripePriceID, "unit_amount": 500, "currency": "usd", "recurring": map[string]any{"interval": "month"}},
		}}},
	}
	f.fake.put("/v1/subscriptions/sub_1", sub)
	f.fake.put("/v1/checkout/sessions/cs_1", map[string]any{"id": "cs_1", "mode": "subscription",
		"client_reference_id": fmt.Sprint(u.ID), "customer": "cus_1", "subscription": "sub_1",
		"metadata": map[string]string{"freestage_user_id": fmt.Sprint(u.ID)}})
	if err := f.webhook(t, "evt_1", "checkout.session.completed", "cs_1"); err != nil {
		t.Fatal(err)
	}
	m, err := f.st.ActiveMembership(ctx, u.ID)
	if err != nil || m.TierID != tier.ID || m.AmountCents != 500 || m.CurrentPeriodEnd == nil {
		t.Fatalf("membership after checkout: %+v %v", m, err)
	}
	if len(f.notes) != 1 || !strings.HasPrefix(f.notes[0], "member_joined") {
		t.Fatalf("notes = %v", f.notes)
	}
	if mails, _ := f.st.DueMail(ctx, 10); len(mails) != 1 || !strings.Contains(mails[0].Subject, "Welcome") {
		t.Fatalf("welcome email not queued: %+v", mails)
	}

	// A second checkout while active would double-bill.
	if _, err := f.svc.Checkout(ctx, u, tier.ID, "month"); !errors.Is(err, ErrAlreadyMember) {
		t.Fatalf("second checkout: %v", err)
	}

	// Redelivery of the same event is a no-op.
	if err := f.webhook(t, "evt_1", "checkout.session.completed", "cs_1"); err != nil {
		t.Fatal(err)
	}
	if len(f.notes) != 1 {
		t.Fatalf("duplicate delivery announced twice: %v", f.notes)
	}

	// Cancellation arrives from an endpoint on an older API version (one the
	// creator added by hand). Only the ID is taken from it; the subscription
	// is re-read from the API.
	sub["status"] = "canceled"
	body, sig := event("evt_2", "customer.subscription.deleted", "sub_1", "2024-06-20", "whsec_test")
	if err := f.svc.HandleWebhook(ctx, body, sig); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ActiveMembership(ctx, u.ID); err != store.ErrNotFound {
		t.Fatalf("canceled membership still active: %v", err)
	}
	if !strings.HasPrefix(f.notes[len(f.notes)-1], "member_left") {
		t.Fatalf("notes = %v", f.notes)
	}

	// Payments are recorded once per invoice.
	f.fake.put("/v1/invoices/in_1", map[string]any{"id": "in_1", "customer": "cus_1", "amount_paid": 500, "currency": "usd",
		"status_transitions": map[string]any{"paid_at": time.Now().Unix()}})
	f.webhook(t, "evt_3", "invoice.paid", "in_1")
	f.webhook(t, "evt_4", "invoice.paid", "in_1")
	if ps, _ := f.st.RecentPayments(ctx, 10); len(ps) != 1 || ps[0].UserEmail != "fan@example.com" {
		t.Fatalf("payments = %+v", ps)
	}

	// Invoices of customers who aren't members here (the account may sell
	// other things) aren't revenue of this site.
	f.fake.put("/v1/invoices/in_2", map[string]any{"id": "in_2", "customer": "cus_other", "amount_paid": 9900, "currency": "usd"})
	f.webhook(t, "evt_5", "invoice.paid", "in_2")
	if ps, _ := f.st.RecentPayments(ctx, 10); len(ps) != 1 {
		t.Fatalf("a stranger's invoice was recorded: %+v", ps)
	}
}

// A Payment Link on the same Stripe account lets its buyer pick
// client_reference_id; only sessions this site created link a customer.
func TestForeignCheckoutLinksNoCustomer(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	victim, _ := f.st.CreateUser(ctx, "victim@example.com", "", "h", store.RoleMember)
	f.fake.put("/v1/subscriptions/sub_x", map[string]any{"id": "sub_x", "object": "subscription", "customer": "cus_x",
		"status": "active", "items": map[string]any{"object": "list", "data": []any{}}})
	f.fake.put("/v1/checkout/sessions/cs_x", map[string]any{"id": "cs_x", "mode": "subscription",
		"client_reference_id": fmt.Sprint(victim.ID), "customer": "cus_x", "subscription": "sub_x"})
	if err := f.webhook(t, "evt_x", "checkout.session.completed", "cs_x"); err != nil {
		t.Fatal(err)
	}
	if u, _ := f.st.UserByID(ctx, victim.ID); u.StripeCustomerID != "" {
		t.Fatalf("a foreign checkout linked customer %q to the victim", u.StripeCustomerID)
	}
}

func TestWebhookRejectsBadSignature(t *testing.T) {
	f := newFixture(t)
	body, sig := event("evt_x", "invoice.paid", "in_1", stripe.APIVersion, "whsec_wrong")
	if err := f.svc.HandleWebhook(context.Background(), body, sig); !errors.Is(err, ErrSignature) {
		t.Fatalf("wrong secret: %v", err)
	}
	if err := f.svc.HandleWebhook(context.Background(), body, ""); !errors.Is(err, ErrSignature) {
		t.Fatalf("unsigned: %v", err)
	}
}

func TestUnknownSubscriptionsAreIgnored(t *testing.T) {
	f := newFixture(t)
	// Another product on the same Stripe account: not ours, nothing to retry.
	f.fake.put("/v1/subscriptions/sub_other", map[string]any{"id": "sub_other", "customer": "cus_9", "status": "active",
		"items": map[string]any{"data": []any{map[string]any{"price": map[string]any{"id": "price_elsewhere"}}}}})
	if err := f.webhook(t, "evt_9", "customer.subscription.created", "sub_other"); err != nil {
		t.Fatalf("foreign subscription should be ignored without error: %v", err)
	}
	// A subscription Stripe no longer knows is not retried either.
	if err := f.webhook(t, "evt_10", "customer.subscription.updated", "sub_gone"); err != nil {
		t.Fatalf("missing subscription: %v", err)
	}
}

func TestRegisterWebhook(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.svc.WebhookSecret = "" // no hand-made endpoint: freestage registers its own

	body, sig := event("evt_early", "invoice.paid", "in_1", stripe.APIVersion, "whsec_test")
	if err := f.svc.HandleWebhook(ctx, body, sig); !errors.Is(err, ErrWebhookNotReady) {
		t.Fatalf("before registration: %v", err)
	}

	if err := f.svc.RegisterWebhook(ctx); err != nil {
		t.Fatal(err)
	}
	st := f.svc.Webhook()
	if st.EndpointID == "" || st.Manual || len(f.fake.webhooks) != 1 {
		t.Fatalf("status = %+v, endpoints = %v", st, f.fake.webhooks)
	}
	ep := f.fake.webhooks[st.EndpointID]
	if ep["url"] != "https://site.example/webhooks/stripe" || ep["api_version"] != stripe.APIVersion ||
		len(ep["enabled_events"].([]string)) != len(WebhookEvents) {
		t.Fatalf("endpoint = %+v", ep)
	}
	// Events signed with the endpoint's secret are now accepted.
	f.fake.put("/v1/invoices/in_1", map[string]any{"id": "in_1", "amount_paid": 0})
	body, sig = event("evt_ok", "invoice.paid", "in_1", stripe.APIVersion, "whsec_"+st.EndpointID)
	if err := f.svc.HandleWebhook(ctx, body, sig); err != nil {
		t.Fatalf("event from the registered endpoint: %v", err)
	}

	// A restart reuses the endpoint rather than creating another, and puts
	// back events someone removed in the dashboard.
	ep["enabled_events"] = []string{"invoice.paid"}
	again := &Service{Store: f.st, Stripe: f.svc.Stripe, Log: f.svc.Log, URL: f.svc.URL}
	if err := again.RegisterWebhook(ctx); err != nil {
		t.Fatal(err)
	}
	if again.Webhook().EndpointID != st.EndpointID || len(f.fake.webhooks) != 1 ||
		len(f.fake.webhooks[st.EndpointID]["enabled_events"].([]string)) != len(WebhookEvents) {
		t.Fatalf("restart: status %+v, endpoints %v", again.Webhook(), f.fake.webhooks)
	}

	// Deleted in the dashboard: a new one replaces it.
	delete(f.fake.webhooks, st.EndpointID)
	if err := again.RegisterWebhook(ctx); err != nil {
		t.Fatal(err)
	}
	if id := again.Webhook().EndpointID; id == st.EndpointID || len(f.fake.webhooks) != 1 {
		t.Fatalf("after deletion: %q, endpoints %v", id, f.fake.webhooks)
	}

	// Stripe can't reach a local address, so nothing is registered.
	local := &Service{Store: f.st, Stripe: f.svc.Stripe, Log: f.svc.Log, URL: func(p string) string { return "http://localhost:8080" + p }}
	if err := local.RegisterWebhook(ctx); !errors.Is(err, ErrWebhookAddress) || local.Webhook().Err == "" {
		t.Fatalf("local address: %v", err)
	}
}

func TestPublicHTTPS(t *testing.T) {
	for u, want := range map[string]bool{
		"https://live.example.com/webhooks/stripe": true,
		"http://live.example.com/webhooks/stripe":  false,
		"https://localhost:8080/x":                 false,
		"https://127.0.0.1/x":                      false,
		"https://192.168.1.10/x":                   false,
		"https://203.0.113.7/x":                    true,
	} {
		if got := publicHTTPS(u); got != want {
			t.Errorf("publicHTTPS(%q) = %v, want %v", u, got, want)
		}
	}
}
