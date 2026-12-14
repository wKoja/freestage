package billing

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v87"

	"freestage/internal/sealed"
	"freestage/internal/store"
)

const (
	settingSecretKey     = "stripe.secret_key" // sealed with SettingsKey
	settingAccountID     = "stripe.account_id" // account of the last key used
	settingLivemode      = "stripe.livemode"   // "1" when that key was a live one
	settingSwitchPending = "stripe.switch_pending"
)

var (
	// ErrKeyFormat means the text isn't a Stripe secret or restricted key.
	ErrKeyFormat = errors.New("not a Stripe secret key")
	// ErrKeyRejected means Stripe doesn't know the key.
	ErrKeyRejected = errors.New("stripe did not accept the key")
	// ErrKeyNoAccount means a restricted key may not read its own account.
	ErrKeyNoAccount = errors.New("the key may not read its Stripe account")
)

var keyPattern = regexp.MustCompile(`^[sr]k_(live|test)_[A-Za-z0-9]+$`)

// KeyInfo is the Stripe account and mode a key belongs to. Test and live
// mode share one account id.
type KeyInfo struct {
	AccountID string
	Live      bool
}

// CheckKey asks Stripe which account key belongs to, which also proves the
// key works.
func (s *Service) CheckKey(ctx context.Context, key string) (KeyInfo, error) {
	key = strings.TrimSpace(key)
	m := keyPattern.FindStringSubmatch(key)
	if m == nil {
		return KeyInfo{}, ErrKeyFormat
	}
	acct, err := NewStripeClient(key, s.APIBase, s.Log).V1Accounts.Retrieve(ctx, nil)
	var se *stripe.Error
	switch {
	case errors.As(err, &se) && se.HTTPStatusCode == 401:
		return KeyInfo{}, ErrKeyRejected
	case errors.As(err, &se) && se.HTTPStatusCode == 403:
		return KeyInfo{}, ErrKeyNoAccount
	case err != nil:
		return KeyInfo{}, err
	case acct.ID == "":
		return KeyInfo{}, errors.New("stripe returned no account id")
	}
	return KeyInfo{AccountID: acct.ID, Live: m[1] == "live"}, nil
}

// KeyStatus is what the studio shows about the Stripe connection.
type KeyStatus struct {
	AccountID     string // of the last key used
	Live          bool
	Saved         bool // a key was saved in the studio
	Unreadable    bool // …but can't be decrypted: the instance secret changed
	SwitchPending bool // the key in use is for another account or mode than the tiers
}

func (s *Service) Status(ctx context.Context) KeyStatus {
	kv, err := s.Store.Settings(ctx)
	if err != nil {
		s.Log.Error("read stripe settings", "err", err)
		return KeyStatus{}
	}
	st := KeyStatus{AccountID: kv[settingAccountID], Live: kv[settingLivemode] == "1",
		Saved: kv[settingSecretKey] != "", SwitchPending: kv[settingSwitchPending] != ""}
	if st.Saved {
		_, err := sealed.Open(s.SettingsKey, kv[settingSecretKey])
		st.Unreadable = err != nil
	}
	return st
}

// StoredKey returns the key saved in the studio, "" if none. readable is
// false when one is saved but can't be decrypted.
func (s *Service) StoredKey(ctx context.Context) (key string, readable bool) {
	kv, err := s.Store.Settings(ctx)
	if err != nil {
		s.Log.Error("read stripe settings", "err", err)
		return "", true
	}
	if kv[settingSecretKey] == "" {
		return "", true
	}
	key, err = sealed.Open(s.SettingsKey, kv[settingSecretKey])
	if err != nil {
		return "", false
	}
	return key, true
}

// IsSwitch reports whether info is another account or mode than the one the
// tiers and members' Stripe ids were made in.
func (s *Service) IsSwitch(ctx context.Context, info KeyInfo) (bool, error) {
	kv, err := s.Store.Settings(ctx)
	if err != nil {
		return false, err
	}
	if !otherAccount(kv, info) {
		return false, nil
	}
	return s.Store.HasStripeCatalog(ctx)
}

// otherAccount reports whether info differs from the stored account or mode.
// With none stored (the first key, or one set before this was recorded)
// there is nothing to compare with.
func otherAccount(kv map[string]string, info KeyInfo) bool {
	acct := kv[settingAccountID]
	return acct != "" && (acct != info.AccountID || (kv[settingLivemode] == "1") != info.Live)
}

func (s *Service) rememberAccount(ctx context.Context, info KeyInfo) error {
	mode := "0"
	if info.Live {
		mode = "1"
	}
	if err := s.Store.SetSettings(ctx, map[string]string{settingAccountID: info.AccountID, settingLivemode: mode}); err != nil {
		return err
	}
	return s.Store.DeleteSettings(ctx, settingSwitchPending)
}

// SaveKey stores a key checked with CheckKey and turns payments on with it,
// without a restart. A key for another account or mode finishes the switch
// right away (the studio asks first). Otherwise memberships are resynced
// with the safety valve on.
func (s *Service) SaveKey(ctx context.Context, key string, info KeyInfo) error {
	ctx, cancel := detach(ctx)
	defer cancel()
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	key = strings.TrimSpace(key)
	kv, err := s.Store.Settings(ctx)
	if err != nil {
		return err
	}
	switching, err := s.IsSwitch(ctx, info)
	if err != nil {
		return err
	}
	enc, err := sealed.Seal(s.SettingsKey, key)
	if err != nil {
		return err
	}
	if otherAccount(kv, info) {
		// The endpoint registered on the previous account would keep sending
		// events nobody can verify any more.
		s.dropWebhook(ctx, kv)
	}
	if err := s.Store.SetSettings(ctx, map[string]string{settingSecretKey: enc}); err != nil {
		return err
	}
	s.SetClient(NewStripeClient(key, s.APIBase, s.Log))
	go s.KeepWebhookRegistered(s.background())
	if switching {
		if err := s.finishSwitch(ctx, info); err != nil {
			// Offer "Finish switching" in the studio to try again.
			_ = s.Store.SetSettings(ctx, map[string]string{settingSwitchPending: "1"})
			return err
		}
		return nil
	}
	if err := s.rememberAccount(ctx, info); err != nil {
		return err
	}
	_, _ = s.Resync(ctx, false) // the result shows in the studio
	return nil
}

// RemoveKey turns payments off and forgets the saved key. Membership rows
// stay; the account and mode are remembered so a key for another one later
// is still treated as a switch.
func (s *Service) RemoveKey(ctx context.Context) error {
	ctx, cancel := detach(ctx)
	defer cancel()
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	kv, err := s.Store.Settings(ctx)
	if err != nil {
		return err
	}
	s.dropWebhook(ctx, kv)
	if err := s.Store.DeleteSettings(ctx, settingSecretKey, settingSwitchPending); err != nil {
		return err
	}
	s.SetClient(nil)
	return nil
}

// dropWebhook deletes the endpoint this site registered, best effort, and
// forgets it.
func (s *Service) dropWebhook(ctx context.Context, kv map[string]string) {
	id := kv[settingWebhookID]
	if c := s.client(); c != nil && id != "" && s.WebhookSecret == "" {
		if _, err := c.V1WebhookEndpoints.Delete(ctx, id, nil); err != nil && !isNotFound(err) {
			s.Log.Warn("delete stripe webhook endpoint", "endpoint", id, "err", err)
		}
	}
	if err := s.Store.DeleteSettings(ctx, settingWebhookID, settingWebhookSecret); err != nil {
		s.Log.Error("forget stripe webhook endpoint", "err", err)
	}
	s.mu.Lock()
	s.webhook, s.secret = WebhookStatus{}, ""
	s.mu.Unlock()
}

// FinishSwitch moves the site onto the account and mode of the key in use:
// tiers get new products and prices there, members lose their old customer
// ids, and a forced resync ends the memberships the new account doesn't have.
// Run again once done (a second tap), it does nothing.
func (s *Service) FinishSwitch(ctx context.Context, info KeyInfo) error {
	ctx, cancel := detach(ctx)
	defer cancel()
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	switching, err := s.IsSwitch(ctx, info)
	if err != nil {
		return err
	}
	if !switching {
		return s.rememberAccount(ctx, info)
	}
	return s.finishSwitch(ctx, info)
}

// finishSwitch makes the whole catalogue on the new account first, and only
// then swaps the local ids, so a failure halfway leaves the site as it was.
func (s *Service) finishSwitch(ctx context.Context, info KeyInfo) error {
	c := s.client()
	if c == nil {
		return ErrDisabled
	}
	tiers, err := s.Store.Tiers(ctx, false)
	if err != nil {
		return err
	}
	products := map[int64]string{}
	var prices []store.TierPrice
	for _, t := range tiers {
		prod, err := createProduct(ctx, c, t.Name, t.Description, t.ID)
		if err != nil {
			return err
		}
		products[t.ID] = prod.ID
		for _, want := range []struct {
			interval string
			amount   int64
		}{{"month", t.MonthlyCents}, {"year", t.YearlyCents}} {
			if want.amount == 0 {
				continue
			}
			p, err := createPrice(ctx, c, prod.ID, t.Currency, want.interval, want.amount)
			if err != nil {
				return err
			}
			prices = append(prices, store.TierPrice{StripePriceID: p.ID, TierID: t.ID, Interval: want.interval,
				AmountCents: want.amount, Currency: t.Currency, Active: true})
		}
	}
	if err := s.Store.ReplaceStripeCatalog(ctx, products, prices); err != nil {
		return err
	}
	if err := s.rememberAccount(ctx, info); err != nil {
		return err
	}
	_, _ = s.Resync(ctx, true) // the result shows in the studio
	return nil
}

// NoteStartupKey compares the key the site starts with to the account and
// mode it last used. The first key is just remembered. A key for another
// account or mode, while tiers or members carry Stripe ids, waits for the
// owner to finish the switch from the studio.
func (s *Service) NoteStartupKey(ctx context.Context, key string) error {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	info, err := s.CheckKey(ctx, key)
	if err != nil {
		return err
	}
	kv, err := s.Store.Settings(ctx)
	if err != nil {
		return err
	}
	switching, err := s.IsSwitch(ctx, info)
	if err != nil || !switching {
		if err == nil && (otherAccount(kv, info) || kv[settingAccountID] == "" || kv[settingSwitchPending] != "") {
			err = s.rememberAccount(ctx, info)
		}
		return err
	}
	if kv[settingSwitchPending] == "" {
		if err := s.Store.SetSettings(ctx, map[string]string{settingSwitchPending: "1"}); err != nil {
			return err
		}
		s.Notify(ctx, "stripe_switch", "The Stripe key is for another account or mode than your tiers and members. "+
			"Open Settings and choose Finish switching.", "/studio/settings")
	}
	_, _ = s.Resync(ctx, false)
	return nil
}

// detach keeps a key change going when the request that started it ends
// (the owner's phone losing signal must not leave a switch half done).
func detach(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
}

func (s *Service) background() context.Context {
	if s.Background != nil {
		return s.Background
	}
	return context.Background()
}
