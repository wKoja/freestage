package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/stripe/stripe-go/v87"
)

const settingResync = "stripe.resync"

// ResyncResult is the outcome of the last full resync, for the studio.
type ResyncResult struct {
	At     time.Time
	Synced int    // this site's subscriptions mirrored
	Ended  int    // memberships ended because Stripe no longer has them
	Held   int    // memberships the safety valve kept from ending
	Err    string // why the run stopped, if it did
}

// Resync mirrors every subscription on the Stripe account, then ends the
// active Stripe memberships whose subscription Stripe no longer lists.
//
// Nothing is ended unless the whole list was read. And unless force is set,
// nothing is ended while a switch to another account or mode is pending, nor
// by a run that would end at least 5 memberships and more than half of the
// active ones: that looks like a key for the wrong account, not like members
// leaving. The owner can then force it from the studio.
func (s *Service) Resync(ctx context.Context, force bool) (ResyncResult, error) {
	s.resyncMu.Lock()
	defer s.resyncMu.Unlock()
	// Read after waiting for the lock: a key change may have happened since.
	c := s.client()
	if c == nil {
		return ResyncResult{}, ErrDisabled
	}

	res := ResyncResult{At: time.Now().UTC().Truncate(time.Second)}
	err := s.resync(ctx, c, force, &res)
	if err != nil {
		res.Err = err.Error()
		s.Log.Error("stripe resync", "err", err)
	} else {
		s.Log.Info("stripe resync", "synced", res.Synced, "ended", res.Ended, "held", res.Held)
	}
	if b, jerr := json.Marshal(res); jerr == nil {
		if serr := s.Store.SetSettings(ctx, map[string]string{settingResync: string(b)}); serr != nil {
			s.Log.Error("save stripe resync result", "err", serr)
		}
	}
	return res, err
}

func (s *Service) resync(ctx context.Context, c *stripe.Client, force bool, res *ResyncResult) error {
	active, err := s.Store.ActiveStripeSubscriptionIDs(ctx)
	if err != nil {
		return err
	}
	var subs []*stripe.Subscription
	for sub, err := range c.V1Subscriptions.List(ctx, &stripe.SubscriptionListParams{Status: stripe.String("all")}).All(ctx) {
		if err != nil {
			return fmt.Errorf("listing subscriptions: %w", err)
		}
		subs = append(subs, sub)
	}
	seen := make(map[string]bool, len(subs))
	for _, sub := range subs {
		seen[sub.ID] = true
		ours, err := s.syncSubscription(ctx, sub)
		if err != nil {
			return err
		}
		if ours {
			res.Synced++
		}
	}

	var gone []string
	for _, id := range active {
		if !seen[id] {
			gone = append(gone, id)
		}
	}
	if kv, err := s.Store.Settings(ctx); err != nil {
		return err
	} else if !force && len(gone) > 0 && kv[settingSwitchPending] != "" {
		// The key is for another account or mode than the memberships, and
		// the owner hasn't finished the switch: ending them is theirs to
		// confirm.
		res.Held = len(gone)
		return nil
	}
	if e := len(gone); !force && e >= 5 && 2*e > len(active) {
		res.Held = e
		s.Notify(ctx, "stripe_resync_held", fmt.Sprintf("Stripe no longer has %d active memberships; none were ended. "+
			"Check that the Stripe key belongs to the right account.", e), "/studio/settings")
		return nil
	}
	for _, id := range gone {
		uid, err := s.Store.EndStripeMembership(ctx, id, res.At)
		if err != nil {
			return err
		}
		res.Ended++
		s.Access.Forget(uid)
		who := fmt.Sprintf("user %d", uid)
		if u, err := s.Store.UserByID(ctx, uid); err == nil {
			who = u.Email
		}
		if err := s.Store.Audit(ctx, 0, "membership.end", who, "subscription "+id+" is no longer on Stripe", ""); err != nil {
			s.Log.Error("audit membership end", "err", err)
		}
	}
	return nil
}

// LastResync returns the last run's result, zero if none ran.
func (s *Service) LastResync(ctx context.Context) ResyncResult {
	var res ResyncResult
	if kv, err := s.Store.Settings(ctx); err == nil {
		_ = json.Unmarshal([]byte(kv[settingResync]), &res)
	}
	return res
}
