package store

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// activeMembershipSQL is the single definition of "this membership grants
// access", for queries aliasing memberships as m. It binds one parameter: now.
//
// Stripe statuses are authoritative for paid memberships — Stripe itself moves
// a subscription to canceled at period end — so period_end is only consulted
// for complimentary grants. past_due keeps access while Stripe retries the
// card; a lapsed member losing the stream mid-retry is worse than a few days
// of grace.
const activeMembershipSQL = `(m.status IN ('active', 'trialing', 'past_due')
	AND (m.source = 'stripe' OR m.current_period_end IS NULL OR m.current_period_end > ?))`

type Tier struct {
	ID              int64
	Name            string
	Description     string
	Perks           string
	Rank            int
	MonthlyCents    int64
	YearlyCents     int64
	Currency        string
	StripeProductID string
	ArchivedAt      *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// PerkList splits the newline-separated perks for display.
func (t Tier) PerkList() []string {
	var out []string
	for _, l := range strings.Split(t.Perks, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

const tierCols = `id, name, description, perks, rank, monthly_cents, yearly_cents, currency,
	COALESCE(stripe_product_id, ''), archived_at, created_at, updated_at`

func scanTier(r scanner) (*Tier, error) {
	var t Tier
	var archived sql.NullInt64
	var created, updated int64
	err := r.Scan(&t.ID, &t.Name, &t.Description, &t.Perks, &t.Rank, &t.MonthlyCents, &t.YearlyCents,
		&t.Currency, &t.StripeProductID, &archived, &created, &updated)
	if err != nil {
		return nil, notFound(err)
	}
	t.ArchivedAt = nullTime(archived)
	t.CreatedAt, t.UpdatedAt = fromUnix(created), fromUnix(updated)
	return &t, nil
}

// Tiers lists tiers by rank. Archived tiers are included only when asked:
// they still own existing subscriptions but are no longer for sale.
func (s *Store) Tiers(ctx context.Context, includeArchived bool) ([]Tier, error) {
	q := `SELECT ` + tierCols + ` FROM tiers`
	if !includeArchived {
		q += ` WHERE archived_at IS NULL`
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY rank, monthly_cents, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tier
	for rows.Next() {
		t, err := scanTier(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func (s *Store) TierByID(ctx context.Context, id int64) (*Tier, error) {
	return scanTier(s.db.QueryRowContext(ctx, `SELECT `+tierCols+` FROM tiers WHERE id = ?`, id))
}

func (s *Store) CreateTier(ctx context.Context, t *Tier) (*Tier, error) {
	n := now()
	row := s.db.QueryRowContext(ctx, `INSERT INTO tiers (name, description, perks, rank, monthly_cents, yearly_cents,
		currency, stripe_product_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING `+tierCols,
		t.Name, t.Description, t.Perks, t.Rank, t.MonthlyCents, t.YearlyCents, t.Currency, nullString(t.StripeProductID), n, n)
	return scanTier(row)
}

func (s *Store) UpdateTier(ctx context.Context, t *Tier) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tiers SET name = ?, description = ?, perks = ?, rank = ?, monthly_cents = ?,
		yearly_cents = ?, stripe_product_id = ?, updated_at = ? WHERE id = ?`,
		t.Name, t.Description, t.Perks, t.Rank, t.MonthlyCents, t.YearlyCents, nullString(t.StripeProductID), now(), t.ID)
	return err
}

func (s *Store) ArchiveTier(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tiers SET archived_at = ?, updated_at = ? WHERE id = ?`, now(), now(), id)
	return err
}

type TierPrice struct {
	StripePriceID string
	TierID        int64
	Interval      string
	AmountCents   int64
	Currency      string
	Active        bool
}

func (s *Store) AddTierPrice(ctx context.Context, p TierPrice) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO tier_prices (stripe_price_id, tier_id, interval, amount_cents, currency,
		active, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		p.StripePriceID, p.TierID, p.Interval, p.AmountCents, p.Currency, b2i(p.Active), now())
	return err
}

// ActiveTierPrice returns the price currently sold for a tier and interval.
func (s *Store) ActiveTierPrice(ctx context.Context, tierID int64, interval string) (*TierPrice, error) {
	var p TierPrice
	err := s.db.QueryRowContext(ctx, `SELECT stripe_price_id, tier_id, interval, amount_cents, currency, active
		FROM tier_prices WHERE tier_id = ? AND interval = ? AND active = 1 ORDER BY created_at DESC LIMIT 1`,
		tierID, interval).Scan(&p.StripePriceID, &p.TierID, &p.Interval, &p.AmountCents, &p.Currency, &p.Active)
	if err != nil {
		return nil, notFound(err)
	}
	return &p, nil
}

func (s *Store) TierPriceByStripeID(ctx context.Context, priceID string) (*TierPrice, error) {
	var p TierPrice
	err := s.db.QueryRowContext(ctx, `SELECT stripe_price_id, tier_id, interval, amount_cents, currency, active
		FROM tier_prices WHERE stripe_price_id = ?`, priceID).
		Scan(&p.StripePriceID, &p.TierID, &p.Interval, &p.AmountCents, &p.Currency, &p.Active)
	if err != nil {
		return nil, notFound(err)
	}
	return &p, nil
}

func (s *Store) DeactivateTierPrice(ctx context.Context, priceID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tier_prices SET active = 0 WHERE stripe_price_id = ?`, priceID)
	return err
}

// --- Memberships ------------------------------------------------------------

const (
	SourceStripe = "stripe"
	SourceComp   = "comp"
)

type Membership struct {
	ID                   int64
	UserID               int64
	TierID               int64
	TierName             string
	TierRank             int
	Source               string
	StripeSubscriptionID string
	StripePriceID        string
	Status               string
	Interval             string
	AmountCents          int64
	Currency             string
	CurrentPeriodEnd     *time.Time
	CancelAtPeriodEnd    bool
	Note                 string
	CreatedAt            time.Time
	UpdatedAt            time.Time

	// Joined for studio lists.
	UserEmail string
	UserName  string
}

// Active mirrors activeMembershipSQL for a row already in memory.
func (m Membership) Active(at time.Time) bool {
	switch m.Status {
	case "active", "trialing", "past_due":
	default:
		return false
	}
	return m.Source == SourceStripe || m.CurrentPeriodEnd == nil || m.CurrentPeriodEnd.After(at)
}

// MonthlyCents normalises the membership's price to a month, for MRR.
func (m Membership) MonthlyCents() int64 {
	if m.Interval == "year" {
		return m.AmountCents / 12
	}
	return m.AmountCents
}

const membershipCols = `m.id, m.user_id, m.tier_id, t.name, t.rank, m.source, COALESCE(m.stripe_subscription_id, ''),
	COALESCE(m.stripe_price_id, ''), m.status, m.interval, m.amount_cents, m.currency, m.current_period_end,
	m.cancel_at_period_end, m.note, m.created_at, m.updated_at, u.email, u.name`

const membershipFrom = ` FROM memberships m JOIN tiers t ON t.id = m.tier_id JOIN users u ON u.id = m.user_id `

func scanMembership(r scanner) (*Membership, error) {
	var m Membership
	var end sql.NullInt64
	var created, updated int64
	err := r.Scan(&m.ID, &m.UserID, &m.TierID, &m.TierName, &m.TierRank, &m.Source, &m.StripeSubscriptionID,
		&m.StripePriceID, &m.Status, &m.Interval, &m.AmountCents, &m.Currency, &end, &m.CancelAtPeriodEnd,
		&m.Note, &created, &updated, &m.UserEmail, &m.UserName)
	if err != nil {
		return nil, notFound(err)
	}
	m.CurrentPeriodEnd = nullTime(end)
	m.CreatedAt, m.UpdatedAt = fromUnix(created), fromUnix(updated)
	return &m, nil
}

func (s *Store) queryMemberships(ctx context.Context, where string, args ...any) ([]Membership, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+membershipCols+membershipFrom+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Membership
	for rows.Next() {
		m, err := scanMembership(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

// UserMemberships returns all of a user's memberships, best first.
func (s *Store) UserMemberships(ctx context.Context, userID int64) ([]Membership, error) {
	return s.queryMemberships(ctx, `WHERE m.user_id = ? ORDER BY `+activeMembershipSQL+` DESC, t.rank DESC, m.updated_at DESC`,
		userID, now())
}

// ActiveMembership returns the user's highest-ranked membership that grants
// access, or ErrNotFound.
func (s *Store) ActiveMembership(ctx context.Context, userID int64) (*Membership, error) {
	ms, err := s.queryMemberships(ctx, `WHERE m.user_id = ? AND `+activeMembershipSQL+` ORDER BY t.rank DESC LIMIT 1`,
		userID, now())
	if err != nil {
		return nil, err
	}
	if len(ms) == 0 {
		return nil, ErrNotFound
	}
	return &ms[0], nil
}

func (s *Store) MembershipByID(ctx context.Context, id int64) (*Membership, error) {
	return scanMembership(s.db.QueryRowContext(ctx, `SELECT `+membershipCols+membershipFrom+` WHERE m.id = ?`, id))
}

// ActiveMembers lists members with access, newest first.
func (s *Store) ActiveMembers(ctx context.Context, limit, offset int) ([]Membership, error) {
	return s.queryMemberships(ctx, `WHERE `+activeMembershipSQL+` ORDER BY m.created_at DESC LIMIT ? OFFSET ?`,
		now(), limit, offset)
}

// MemberStats summarises the paying audience.
type MemberStats struct {
	Active     int
	Paying     int
	MRRCents   int64
	Cancelling int
	PastDue    int
}

func (s *Store) MemberStats(ctx context.Context) (MemberStats, error) {
	var st MemberStats
	err := s.db.QueryRowContext(ctx, `SELECT
		COUNT(*),
		COALESCE(SUM(CASE WHEN m.source = 'stripe' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN m.source = 'stripe' AND m.status != 'trialing'
			THEN CASE WHEN m.interval = 'year' THEN m.amount_cents / 12 ELSE m.amount_cents END ELSE 0 END), 0),
		COALESCE(SUM(m.cancel_at_period_end), 0),
		COALESCE(SUM(CASE WHEN m.status = 'past_due' THEN 1 ELSE 0 END), 0)
		FROM memberships m WHERE `+activeMembershipSQL, now()).
		Scan(&st.Active, &st.Paying, &st.MRRCents, &st.Cancelling, &st.PastDue)
	return st, err
}

// StripeMembership is the mirrored state of one Stripe subscription.
type StripeMembership struct {
	UserID            int64
	TierID            int64
	SubscriptionID    string
	PriceID           string
	Status            string
	Interval          string
	AmountCents       int64
	Currency          string
	CurrentPeriodEnd  *time.Time
	CancelAtPeriodEnd bool
}

// UpsertStripeMembership mirrors a subscription and reports the previous
// status ("" when the row is new), so callers can announce transitions.
func (s *Store) UpsertStripeMembership(ctx context.Context, in StripeMembership) (prevStatus string, err error) {
	t := now()
	err = s.Tx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT status FROM memberships WHERE stripe_subscription_id = ?`, in.SubscriptionID).Scan(&prevStatus)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO memberships (user_id, tier_id, source, stripe_subscription_id, stripe_price_id,
			status, interval, amount_cents, currency, current_period_end, cancel_at_period_end, created_at, updated_at)
			VALUES (?, ?, 'stripe', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (stripe_subscription_id) DO UPDATE SET
				user_id = excluded.user_id, tier_id = excluded.tier_id, stripe_price_id = excluded.stripe_price_id,
				status = excluded.status, interval = excluded.interval, amount_cents = excluded.amount_cents,
				currency = excluded.currency, current_period_end = excluded.current_period_end,
				cancel_at_period_end = excluded.cancel_at_period_end, updated_at = excluded.updated_at`,
			in.UserID, in.TierID, in.SubscriptionID, in.PriceID, in.Status, in.Interval, in.AmountCents, in.Currency,
			unixOrNil(in.CurrentPeriodEnd), b2i(in.CancelAtPeriodEnd), t, t)
		return err
	})
	return prevStatus, err
}

// HasStripeCatalog reports whether any tier or member carries a Stripe id.
func (s *Store) HasStripeCatalog(ctx context.Context) (bool, error) {
	var yes bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tiers WHERE COALESCE(stripe_product_id, '') != '')
		OR EXISTS (SELECT 1 FROM users WHERE COALESCE(stripe_customer_id, '') != '')`).Scan(&yes)
	return yes, err
}

// ReplaceStripeCatalog swaps every Stripe id of tiers, prices and members
// for ones made on another Stripe account or mode, in one transaction:
// tiers get the given products and prices, members lose their customer ids.
// Memberships keep theirs: a resync ends the ones the new account doesn't
// have.
func (s *Store) ReplaceStripeCatalog(ctx context.Context, products map[int64]string, prices []TierPrice) error {
	t := now()
	return s.Tx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`UPDATE tiers SET stripe_product_id = '', updated_at = ? WHERE COALESCE(stripe_product_id, '') != ''`,
			`UPDATE users SET stripe_customer_id = NULL, updated_at = ? WHERE stripe_customer_id IS NOT NULL`,
		} {
			if _, err := tx.ExecContext(ctx, q, t); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM tier_prices`); err != nil {
			return err
		}
		for id, product := range products {
			if _, err := tx.ExecContext(ctx, `UPDATE tiers SET stripe_product_id = ?, updated_at = ? WHERE id = ?`, product, t, id); err != nil {
				return err
			}
		}
		for _, p := range prices {
			if _, err := tx.ExecContext(ctx, `INSERT INTO tier_prices (stripe_price_id, tier_id, interval, amount_cents, currency,
				active, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				p.StripePriceID, p.TierID, p.Interval, p.AmountCents, p.Currency, b2i(p.Active), t); err != nil {
				return err
			}
		}
		return nil
	})
}

// ActiveStripeSubscriptionIDs lists the subscriptions of Stripe memberships
// that grant access.
func (s *Store) ActiveStripeSubscriptionIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT stripe_subscription_id FROM memberships
		WHERE source = 'stripe' AND status IN ('active', 'trialing', 'past_due') ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// EndStripeMembership marks a subscription's membership canceled as of at,
// returning its member.
func (s *Store) EndStripeMembership(ctx context.Context, subscriptionID string, at time.Time) (userID int64, err error) {
	err = s.db.QueryRowContext(ctx, `UPDATE memberships SET status = 'canceled', current_period_end = ?,
		cancel_at_period_end = 0, updated_at = ? WHERE stripe_subscription_id = ? RETURNING user_id`,
		at.Unix(), now(), subscriptionID).Scan(&userID)
	return userID, notFound(err)
}

// GrantComp gives a user complimentary access to a tier until the given time
// (nil for indefinitely).
func (s *Store) GrantComp(ctx context.Context, userID, tierID int64, until *time.Time, note string) error {
	t := now()
	_, err := s.db.ExecContext(ctx, `INSERT INTO memberships (user_id, tier_id, source, status, interval, amount_cents,
		current_period_end, note, created_at, updated_at) VALUES (?, ?, 'comp', 'active', 'month', 0, ?, ?, ?, ?)`,
		userID, tierID, unixOrNil(until), note, t, t)
	return err
}

func (s *Store) RevokeComp(ctx context.Context, membershipID int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE memberships SET status = 'canceled', updated_at = ?
		WHERE id = ? AND source = 'comp'`, now(), membershipID)
	return err
}

// --- Payments & webhook idempotency -----------------------------------------

type Payment struct {
	InvoiceID   string
	UserID      *int64
	AmountCents int64
	Currency    string
	PaidAt      time.Time
	UserEmail   string
}

func (s *Store) RecordPayment(ctx context.Context, p Payment) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO payments (stripe_invoice_id, user_id, amount_cents, currency, paid_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, p.InvoiceID, p.UserID, p.AmountCents, p.Currency, p.PaidAt.Unix())
	return err
}

func (s *Store) RecentPayments(ctx context.Context, limit int) ([]Payment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.stripe_invoice_id, p.user_id, p.amount_cents, p.currency, p.paid_at,
		COALESCE(u.email, '') FROM payments p LEFT JOIN users u ON u.id = p.user_id ORDER BY p.paid_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Payment
	for rows.Next() {
		var p Payment
		var uid sql.NullInt64
		var paid int64
		if err := rows.Scan(&p.InvoiceID, &uid, &p.AmountCents, &p.Currency, &paid, &p.UserEmail); err != nil {
			return nil, err
		}
		if uid.Valid {
			p.UserID = &uid.Int64
		}
		p.PaidAt = fromUnix(paid)
		out = append(out, p)
	}
	return out, rows.Err()
}

// RevenueSince sums payments since t, per currency.
func (s *Store) RevenueSince(ctx context.Context, t time.Time) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT currency, SUM(amount_cents) FROM payments WHERE paid_at >= ? GROUP BY currency`, t.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var cur string
		var amt int64
		if err := rows.Scan(&cur, &amt); err != nil {
			return nil, err
		}
		out[cur] = amt
	}
	return out, rows.Err()
}

// ClaimStripeEvent records an event id and reports whether it is new.
// Stripe delivers at least once; this makes handling exactly once.
func (s *Store) ClaimStripeEvent(ctx context.Context, id, typ string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO stripe_events (id, type, received_at) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`,
		id, typ, now())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ReleaseStripeEvent forgets an event whose handling failed, so Stripe's
// retry is processed instead of being dropped as a duplicate.
func (s *Store) ReleaseStripeEvent(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM stripe_events WHERE id = ?`, id)
	return err
}
