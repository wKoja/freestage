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
	"freestage/internal/sealed"
	"freestage/internal/store"
)

var testSettingsKey = sealed.Key([]byte("test-instance-secret-0123456789abcdef"))

// fakeStripe answers the calls billing makes through the SDK, recording each
// request with its form body.
type fakeStripe struct {
	mu       sync.Mutex
	objects  map[string]map[string]any // GET-able objects by path, e.g. /v1/subscriptions/sub_1
	webhooks map[string]map[string]any
	calls    []string
	n        int
	// subs is what GET /v1/subscriptions lists, two to a page.
	subs     []map[string]any
	listed   int // subscription pages served
	failPage int // answer this page (1-based) with a 500
	// accounts maps API keys to the account GET /v1/account reports; other
	// keys get a 401, or a 403 when listed in noAccountRead.
	accounts      map[string]string
	noAccountRead map[string]bool
	failPrices    bool // answer POST /v1/prices with a 403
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
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch {
	case r.Method == "GET" && path == "/v1/account":
		if acct, ok := f.accounts[key]; ok {
			fmt.Fprintf(w, `{"id":%q,"object":"account"}`, acct)
		} else if f.noAccountRead[key] {
			w.WriteHeader(403)
			io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"The provided key does not have the required permissions"}}`)
		} else {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"Invalid API Key provided"}}`)
		}
	case r.Method == "POST" && path == "/v1/products":
		fmt.Fprintf(w, `{"id":"prod_%d"}`, f.n)
	case r.Method == "POST" && path == "/v1/prices" && f.failPrices:
		w.WriteHeader(403)
		io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"The provided key does not have the required permissions"}}`)
	case r.Method == "POST" && path == "/v1/prices":
		fmt.Fprintf(w, `{"id":"price_%d","unit_amount":%s,"currency":%q}`, f.n, r.Form.Get("unit_amount"), r.Form.Get("currency"))
	case r.Method == "POST" && (strings.HasPrefix(path, "/v1/prices/") || strings.HasPrefix(path, "/v1/products/")):
		io.WriteString(w, `{}`)
	case r.Method == "POST" && path == "/v1/customers":
		io.WriteString(w, `{"id":"cus_1"}`)
	case r.Method == "POST" && path == "/v1/checkout/sessions":
		io.WriteString(w, `{"id":"cs_1","url":"https://checkout.stripe.com/c/pay/cs_1"}`)

	case path == "/v1/subscriptions" && r.Method == "GET":
		f.listed++
		if f.listed == f.failPage {
			w.WriteHeader(500)
			io.WriteString(w, `{"error":{"type":"api_error","message":"try again"}}`)
			return
		}
		start := 0
		if after := r.Form.Get("starting_after"); after != "" {
			for i, sub := range f.subs {
				if sub["id"] == after {
					start = i + 1
				}
			}
		}
		end := min(start+2, len(f.subs))
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "url": path, "has_more": end < len(f.subs), "data": f.subs[start:end]})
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
	fake := &fakeStripe{objects: map[string]map[string]any{}, webhooks: map[string]map[string]any{},
		accounts: map[string]string{"sk_test": "acct_1", "sk_test_good": "acct_1", "sk_live_good": "acct_1", "rk_test_good": "acct_1",
			"sk_test_other": "acct_2"},
		noAccountRead: map[string]bool{"rk_live_narrow": true}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	f := &fixture{st: st, fake: fake}
	f.svc = &Service{
		Store: st, WebhookSecret: "whsec_test", SettingsKey: testSettingsKey,
		Access: access.NewService(st), Log: log,
		URL:      func(p string) string { return "https://site.example" + p },
		SiteName: func(context.Context) string { return "Site" },
		Notify:   func(_ context.Context, kind, text, _ string) { f.notes = append(f.notes, kind+": "+text) },
		APIBase:  srv.URL,
	}
	f.svc.SetClient(NewStripeClient("sk_test", srv.URL, log))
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
	again := &Service{Store: f.st, SettingsKey: testSettingsKey, Log: f.svc.Log, URL: f.svc.URL}
	again.SetClient(f.svc.client())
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
	local := &Service{Store: f.st, SettingsKey: testSettingsKey, Log: f.svc.Log, URL: func(p string) string { return "http://localhost:8080" + p }}
	local.SetClient(f.svc.client())
	if err := local.RegisterWebhook(ctx); !errors.Is(err, ErrWebhookAddress) || local.Webhook().Err == "" {
		t.Fatalf("local address: %v", err)
	}
}

func TestSetClientTurnsPaymentsOnAndOff(t *testing.T) {
	f := newFixture(t)
	c := f.svc.client()
	f.svc.SetClient(nil)
	if f.svc.Enabled() {
		t.Fatal("enabled without a client")
	}
	// Requests read the client while the studio swaps it.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				f.svc.Enabled()
				f.svc.client()
			}
		}
	}()
	f.svc.SetClient(c)
	on := f.svc.Enabled()
	f.svc.SetClient(nil)
	off := !f.svc.Enabled()
	close(stop)
	wg.Wait()
	if !on || !off {
		t.Fatalf("on = %v, off = %v", on, off)
	}
	// With payments off, calls fail cleanly instead of panicking.
	if _, err := f.svc.CreateTier(context.Background(), TierInput{Name: "A", Rank: 1, MonthlyCents: 500}, "usd"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("CreateTier without a client: %v", err)
	}
	if err := f.svc.SyncSubscription(context.Background(), "sub_1"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("SyncSubscription without a client: %v", err)
	}
}

func TestWebhookSecretIsStoredSealed(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.svc.WebhookSecret = ""
	if err := f.svc.RegisterWebhook(ctx); err != nil {
		t.Fatal(err)
	}
	id := f.svc.Webhook().EndpointID
	kv, _ := f.st.Settings(ctx)
	if _, ok := kv["stripe.webhook_secret"]; ok {
		t.Fatal("webhook secret stored in plain text")
	}
	if got, err := sealed.Open(testSettingsKey, kv["stripe.webhook_secret_enc"]); err != nil || got != "whsec_"+id {
		t.Fatalf("sealed secret = %q, %v", got, err)
	}
}

func TestPlainWebhookSecretIsMigrated(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.svc.WebhookSecret = ""
	// An endpoint registered by an earlier version, which kept its secret in
	// plain text. A stale sealed value (from before a rollback) loses to it.
	f.fake.webhooks["we_old"] = map[string]any{"id": "we_old", "url": "https://site.example/webhooks/stripe", "status": "enabled",
		"enabled_events": WebhookEvents, "metadata": map[string]string{managedKey: "1"}}
	stale, _ := sealed.Seal(testSettingsKey, "whsec_stale")
	f.st.SetSettings(ctx, map[string]string{"stripe.webhook_id": "we_old", "stripe.webhook_secret": "whsec_old",
		"stripe.webhook_secret_enc": stale})

	if err := f.svc.MigrateSettings(ctx); err != nil {
		t.Fatal(err)
	}
	kv, _ := f.st.Settings(ctx)
	if _, ok := kv["stripe.webhook_secret"]; ok {
		t.Fatal("plain secret still stored")
	}
	if got, err := sealed.Open(testSettingsKey, kv["stripe.webhook_secret_enc"]); err != nil || got != "whsec_old" {
		t.Fatalf("migrated secret = %q, %v", got, err)
	}

	// The endpoint is reused and its events still verify.
	if err := f.svc.RegisterWebhook(ctx); err != nil {
		t.Fatal(err)
	}
	if f.svc.Webhook().EndpointID != "we_old" || len(f.fake.webhooks) != 1 {
		t.Fatalf("status %+v, endpoints %v", f.svc.Webhook(), f.fake.webhooks)
	}
	f.fake.put("/v1/invoices/in_1", map[string]any{"id": "in_1", "amount_paid": 0})
	body, sig := event("evt_old", "invoice.paid", "in_1", stripe.APIVersion, "whsec_old")
	if err := f.svc.HandleWebhook(ctx, body, sig); err != nil {
		t.Fatalf("event signed with the migrated secret: %v", err)
	}
}

// subscription is a Stripe subscription to price for user.
func subscription(id string, userID int64, priceID, status string) map[string]any {
	return map[string]any{
		"id": id, "object": "subscription", "status": status, "cancel_at_period_end": false,
		"metadata": map[string]string{"freestage_user_id": fmt.Sprint(userID)},
		"items": map[string]any{"object": "list", "data": []any{map[string]any{
			"id": "si_" + id, "current_period_end": time.Now().Add(30 * 24 * time.Hour).Unix(),
			"price": map[string]any{"id": priceID, "unit_amount": 500, "currency": "usd", "recurring": map[string]any{"interval": "month"}},
		}}},
	}
}

// resyncFixture has a tier and n members with active Stripe memberships
// sub_0…sub_n-1; Stripe lists the first onStripe of them.
func resyncFixture(t *testing.T, n, onStripe int) (*fixture, []*store.User) {
	t.Helper()
	f := newFixture(t)
	ctx := context.Background()
	tier, err := f.svc.CreateTier(ctx, TierInput{Name: "Supporter", Rank: 1, MonthlyCents: 500}, "usd")
	if err != nil {
		t.Fatal(err)
	}
	price, _ := f.st.ActiveTierPrice(ctx, tier.ID, "month")
	var users []*store.User
	for i := range n {
		u, _ := f.st.CreateUser(ctx, fmt.Sprintf("fan%d@example.com", i), "", "h", store.RoleMember)
		users = append(users, u)
		id := fmt.Sprintf("sub_%d", i)
		if _, err := f.st.UpsertStripeMembership(ctx, store.StripeMembership{UserID: u.ID, TierID: tier.ID, SubscriptionID: id,
			PriceID: price.StripePriceID, Status: "active", Interval: "month", AmountCents: 500, Currency: "usd"}); err != nil {
			t.Fatal(err)
		}
		if i < onStripe {
			f.fake.subs = append(f.fake.subs, subscription(id, u.ID, price.StripePriceID, "active"))
		}
	}
	return f, users
}

func activeCount(t *testing.T, f *fixture) int {
	t.Helper()
	ids, err := f.st.ActiveStripeSubscriptionIDs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(ids)
}

func TestResyncMirrorsEverySubscription(t *testing.T) {
	f, _ := resyncFixture(t, 0, 0)
	ctx := context.Background()
	tiers, _ := f.st.Tiers(ctx, false)
	price, _ := f.st.ActiveTierPrice(ctx, tiers[0].ID, "month")
	var us []*store.User
	for i := range 3 {
		u, _ := f.st.CreateUser(ctx, fmt.Sprintf("new%d@example.com", i), "", "h", store.RoleMember)
		us = append(us, u)
	}
	f.fake.subs = []map[string]any{
		subscription("sub_a", us[0].ID, price.StripePriceID, "active"),
		subscription("sub_b", us[1].ID, price.StripePriceID, "trialing"),
		subscription("sub_c", us[2].ID, price.StripePriceID, "canceled"),
		subscription("sub_other", us[0].ID, "price_of_something_else", "active"),
	}
	res, err := f.svc.Resync(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Synced != 3 || res.Ended != 0 || res.Held != 0 || res.Err != "" || res.At.IsZero() {
		t.Fatalf("result = %+v", res)
	}
	if f.fake.listed != 2 || !strings.Contains(strings.Join(f.fake.calls, "\n"), "GET /v1/subscriptions status=all") {
		t.Fatalf("should list every page with status=all: %v", f.fake.calls)
	}
	for i, want := range []bool{true, true, false} {
		_, err := f.st.ActiveMembership(ctx, us[i].ID)
		if (err == nil) != want {
			t.Fatalf("member %d active = %v, want %v", i, err == nil, want)
		}
	}
	if last := f.svc.LastResync(ctx); last.Synced != 3 || !last.At.Equal(res.At) {
		t.Fatalf("last resync = %+v", last)
	}
}

func TestResyncEndsMembershipsStripeNoLongerHas(t *testing.T) {
	f, users := resyncFixture(t, 2, 1)
	ctx := context.Background()
	res, err := f.svc.Resync(ctx, false)
	if err != nil || res.Synced != 1 || res.Ended != 1 || res.Held != 0 {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if _, err := f.st.ActiveMembership(ctx, users[0].ID); err != nil {
		t.Fatalf("member still on Stripe lost access: %v", err)
	}
	if _, err := f.st.ActiveMembership(ctx, users[1].ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("member Stripe no longer has kept access: %v", err)
	}
	ms, _ := f.st.UserMemberships(ctx, users[1].ID)
	if len(ms) != 1 || ms[0].Status != "canceled" || ms[0].CurrentPeriodEnd == nil {
		t.Fatalf("ended membership = %+v", ms)
	}
	log, _ := f.st.AuditLog(ctx, 10, 0)
	if len(log) != 1 || log[0].Action != "membership.end" || log[0].Subject != "fan1@example.com" || !strings.Contains(log[0].Detail, "sub_1") {
		t.Fatalf("audit = %+v", log)
	}
}

func TestResyncHoldsWhenItWouldEndMost(t *testing.T) {
	f, _ := resyncFixture(t, 8, 3) // A = 8, E = 5: 2E > A
	ctx := context.Background()
	res, err := f.svc.Resync(ctx, false)
	if err != nil || res.Held != 5 || res.Ended != 0 {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if n := activeCount(t, f); n != 8 {
		t.Fatalf("%d active after a held resync, want 8", n)
	}
	want := "Stripe no longer has 5 active memberships; none were ended. Check that the Stripe key belongs to the right account."
	if len(f.notes) == 0 || !strings.HasSuffix(f.notes[len(f.notes)-1], want) {
		t.Fatalf("notes = %v", f.notes)
	}
	if f.svc.LastResync(ctx).Held != 5 {
		t.Fatal("held count not recorded")
	}
}

func TestResyncEndsHalfWithoutHolding(t *testing.T) {
	f, _ := resyncFixture(t, 10, 5) // A = 10, E = 5: 2E = A, not more
	res, err := f.svc.Resync(context.Background(), false)
	if err != nil || res.Ended != 5 || res.Held != 0 {
		t.Fatalf("result = %+v, %v", res, err)
	}
}

func TestForcedResyncEndsHeldMemberships(t *testing.T) {
	f, _ := resyncFixture(t, 8, 3)
	res, err := f.svc.Resync(context.Background(), true)
	if err != nil || res.Ended != 5 || res.Held != 0 {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if n := activeCount(t, f); n != 3 {
		t.Fatalf("%d active, want 3", n)
	}
}

func TestResyncEndsNothingWhenListingFails(t *testing.T) {
	f, _ := resyncFixture(t, 6, 6)
	f.fake.subs = f.fake.subs[:4] // two gone from Stripe…
	f.fake.failPage = 2           // …but the list breaks before the end
	ctx := context.Background()
	res, err := f.svc.Resync(ctx, true)
	if err == nil || res.Err == "" || res.Ended != 0 {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if n := activeCount(t, f); n != 6 {
		t.Fatalf("%d active after a failed resync, want 6", n)
	}
	if f.svc.LastResync(ctx).Err == "" {
		t.Fatal("failure not recorded")
	}
}

func TestCheckKey(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, bad := range []string{"", "pk_live_abc", "whsec_abc", "sk_"} {
		if _, err := f.svc.CheckKey(ctx, bad); !errors.Is(err, ErrKeyFormat) {
			t.Errorf("%q: %v, want ErrKeyFormat", bad, err)
		}
	}
	if f.fake.count("GET /v1/account") != 0 {
		t.Fatal("malformed keys should not reach Stripe")
	}
	if _, err := f.svc.CheckKey(ctx, "sk_live_wrong"); !errors.Is(err, ErrKeyRejected) {
		t.Errorf("unknown key: %v", err)
	}
	if _, err := f.svc.CheckKey(ctx, "rk_live_narrow"); !errors.Is(err, ErrKeyNoAccount) {
		t.Errorf("restricted key without account access: %v", err)
	}
	for key, want := range map[string]KeyInfo{
		" sk_live_good ": {AccountID: "acct_1", Live: true},
		"sk_test_good":   {AccountID: "acct_1"},
		"rk_test_good":   {AccountID: "acct_1"},
	} {
		if got, err := f.svc.CheckKey(ctx, key); err != nil || got != want {
			t.Errorf("%q: %+v, %v; want %+v", key, got, err, want)
		}
	}
}

// catalogue gives the fixture a tier sold on acct_1 in test mode, and a
// member with a Stripe customer and an active membership.
func catalogue(t *testing.T, f *fixture) (*store.Tier, *store.User) {
	t.Helper()
	ctx := context.Background()
	f.st.SetSettings(ctx, map[string]string{"stripe.account_id": "acct_1", "stripe.livemode": "0"})
	tier, err := f.svc.CreateTier(ctx, TierInput{Name: "Supporter", Rank: 1, MonthlyCents: 500, YearlyCents: 5000}, "usd")
	if err != nil {
		t.Fatal(err)
	}
	price, _ := f.st.ActiveTierPrice(ctx, tier.ID, "month")
	u, _ := f.st.CreateUser(ctx, "fan@example.com", "", "h", store.RoleMember)
	f.st.SetStripeCustomer(ctx, u.ID, "cus_old")
	f.st.UpsertStripeMembership(ctx, store.StripeMembership{UserID: u.ID, TierID: tier.ID, SubscriptionID: "sub_old",
		PriceID: price.StripePriceID, Status: "active", Interval: "month", AmountCents: 500, Currency: "usd"})
	return tier, u
}

func TestIsSwitch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// Nothing sold yet: any key is fine.
	f.st.SetSettings(ctx, map[string]string{"stripe.account_id": "acct_1", "stripe.livemode": "0"})
	if sw, err := f.svc.IsSwitch(ctx, KeyInfo{AccountID: "acct_2"}); err != nil || sw {
		t.Fatalf("empty catalogue: %v %v", sw, err)
	}
	catalogue(t, f)
	for info, want := range map[KeyInfo]bool{
		{AccountID: "acct_1"}:             false,
		{AccountID: "acct_1", Live: true}: true, // test and live share the account id
		{AccountID: "acct_2"}:             true,
	} {
		if sw, err := f.svc.IsSwitch(ctx, info); err != nil || sw != want {
			t.Errorf("%+v: %v %v, want %v", info, sw, err, want)
		}
	}
}

func TestFinishSwitchRecreatesTheCatalogue(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	tier, u := catalogue(t, f)
	oldProduct := tier.StripeProductID
	oldMonth, _ := f.st.ActiveTierPrice(ctx, tier.ID, "month")
	archived, _ := f.svc.CreateTier(ctx, TierInput{Name: "Old", Rank: 2, MonthlyCents: 900}, "usd")
	f.svc.ArchiveTier(ctx, archived.ID)
	f.st.SetSettings(ctx, map[string]string{"stripe.switch_pending": "1"})
	f.svc.SetClient(NewStripeClient("sk_live_good", f.svc.APIBase, f.svc.Log))

	if err := f.svc.FinishSwitch(ctx, KeyInfo{AccountID: "acct_1", Live: true}); err != nil {
		t.Fatal(err)
	}
	tier, _ = f.st.TierByID(ctx, tier.ID)
	month, err := f.st.ActiveTierPrice(ctx, tier.ID, "month")
	year, _ := f.st.ActiveTierPrice(ctx, tier.ID, "year")
	if tier.StripeProductID == "" || tier.StripeProductID == oldProduct || err != nil ||
		month.StripePriceID == oldMonth.StripePriceID || month.AmountCents != 500 || year == nil {
		t.Fatalf("tier %+v, month %+v (%v), year %+v", tier, month, err, year)
	}
	if a, _ := f.st.TierByID(ctx, archived.ID); a.StripeProductID != "" {
		t.Fatalf("archived tier recreated: %+v", a)
	}
	if u, _ = f.st.UserByID(ctx, u.ID); u.StripeCustomerID != "" {
		t.Fatalf("customer id kept: %q", u.StripeCustomerID)
	}
	if _, err := f.st.ActiveMembership(ctx, u.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("membership billed through the old mode still active: %v", err)
	}
	kv, _ := f.st.Settings(ctx)
	if kv["stripe.account_id"] != "acct_1" || kv["stripe.livemode"] != "1" || kv["stripe.switch_pending"] != "" {
		t.Fatalf("settings = %v", kv)
	}
}

func TestStartupKeyForAnotherModeWaitsForTheOwner(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	catalogue(t, f)
	f.svc.SetClient(NewStripeClient("sk_live_good", f.svc.APIBase, f.svc.Log))
	if err := f.svc.NoteStartupKey(ctx, "sk_live_good"); err != nil {
		t.Fatal(err)
	}
	kv, _ := f.st.Settings(ctx)
	if kv["stripe.switch_pending"] != "1" || kv["stripe.livemode"] != "0" {
		t.Fatalf("settings = %v", kv)
	}
	if len(f.notes) == 0 || !strings.Contains(f.notes[len(f.notes)-1], "Finish switching") {
		t.Fatalf("notes = %v", f.notes)
	}
	if st := f.svc.Status(ctx); !st.SwitchPending || st.AccountID != "acct_1" || st.Live {
		t.Fatalf("status = %+v", st)
	}
	// Nobody confirmed the switch: the member billed in test mode keeps access.
	u, _ := f.st.UserByEmail(ctx, "fan@example.com")
	if _, err := f.st.ActiveMembership(ctx, u.ID); err != nil {
		t.Fatalf("membership ended before the owner finished the switch: %v", err)
	}
}

func TestResyncWhileSwitchPendingEndsNothing(t *testing.T) {
	f, _ := resyncFixture(t, 3, 1)
	ctx := context.Background()
	f.st.SetSettings(ctx, map[string]string{"stripe.switch_pending": "1"})
	res, err := f.svc.Resync(ctx, false)
	if err != nil || res.Ended != 0 || res.Held != 2 {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if n := activeCount(t, f); n != 3 {
		t.Fatalf("%d active, want 3", n)
	}
}

func TestFinishSwitchFailureLeavesTheCatalogue(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	tier, u := catalogue(t, f)
	month, _ := f.st.ActiveTierPrice(ctx, tier.ID, "month")
	f.fake.failPrices = true // a restricted key that may not create prices
	if err := f.svc.FinishSwitch(ctx, KeyInfo{AccountID: "acct_1", Live: true}); err == nil {
		t.Fatal("no error")
	}
	after, _ := f.st.TierByID(ctx, tier.ID)
	m, err := f.st.ActiveTierPrice(ctx, tier.ID, "month")
	if after.StripeProductID != tier.StripeProductID || err != nil || m.StripePriceID != month.StripePriceID {
		t.Fatalf("catalogue changed: %+v %+v %v", after, m, err)
	}
	if u, _ = f.st.UserByID(ctx, u.ID); u.StripeCustomerID != "cus_old" {
		t.Fatalf("customer id = %q", u.StripeCustomerID)
	}
	if _, err := f.st.ActiveMembership(ctx, u.ID); err != nil {
		t.Fatalf("membership ended by a failed switch: %v", err)
	}
}

// The owner's phone losing signal mid-switch must not leave it half done.
func TestKeyChangesOutliveTheRequest(t *testing.T) {
	f := newFixture(t)
	tier, _ := catalogue(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.svc.FinishSwitch(ctx, KeyInfo{AccountID: "acct_1", Live: true}); err != nil {
		t.Fatalf("switch with a cancelled request: %v", err)
	}
	if after, _ := f.st.TierByID(context.Background(), tier.ID); after.StripeProductID == tier.StripeProductID {
		t.Fatal("tier not recreated")
	}
}

func TestFinishSwitchTwiceRecreatesOnce(t *testing.T) {
	f := newFixture(t)
	catalogue(t, f)
	before := f.fake.count("POST /v1/products ")
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { f.svc.FinishSwitch(context.Background(), KeyInfo{AccountID: "acct_1", Live: true}) })
	}
	wg.Wait()
	if n := f.fake.count("POST /v1/products ") - before; n != 1 {
		t.Fatalf("%d products created, want 1", n)
	}
}

// A resync queued behind a key change runs with the new key.
func TestQueuedResyncUsesTheCurrentClient(t *testing.T) {
	f := newFixture(t)
	other := &fakeStripe{objects: map[string]map[string]any{}, webhooks: map[string]map[string]any{}}
	srv := httptest.NewServer(other)
	t.Cleanup(srv.Close)
	f.svc.resyncMu.Lock()
	done := make(chan struct{})
	go func() { f.svc.Resync(context.Background(), false); close(done) }()
	time.Sleep(50 * time.Millisecond) // let it queue on the lock
	f.svc.SetClient(NewStripeClient("sk_test_other", srv.URL, f.svc.Log))
	f.svc.resyncMu.Unlock()
	<-done
	if other.listed != 1 || f.fake.listed != 0 {
		t.Fatalf("listed: new account %d, previous %d", other.listed, f.fake.listed)
	}
}

func TestFirstStartupKeyIsRemembered(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.svc.NoteStartupKey(ctx, "sk_live_good"); err != nil {
		t.Fatal(err)
	}
	kv, _ := f.st.Settings(ctx)
	if kv["stripe.account_id"] != "acct_1" || kv["stripe.livemode"] != "1" || kv["stripe.switch_pending"] != "" {
		t.Fatalf("settings = %v", kv)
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
