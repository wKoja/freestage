package store

import (
	"context"
	"database/sql"
	"time"
)

// --- Settings ---------------------------------------------------------------

// Settings returns every stored setting.
func (s *Store) Settings(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func (s *Store) SetSettings(ctx context.Context, kv map[string]string) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		for k, v := range kv {
			if _, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?)
				ON CONFLICT (key) DO UPDATE SET value = excluded.value`, k, v); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteSettings removes keys; missing ones are ignored.
func (s *Store) DeleteSettings(ctx context.Context, keys ...string) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		for _, k := range keys {
			if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, k); err != nil {
				return err
			}
		}
		return nil
	})
}

// ClaimSetting sets key only if it is absent, reporting whether it was set.
// Used as a once-only latch, e.g. for monthly budget alerts.
func (s *Store) ClaimSetting(ctx context.Context, key, value string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT DO NOTHING`, key, value)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// --- Studio notifications ---------------------------------------------------

type Notification struct {
	ID        int64
	Kind      string
	Body      string
	Link      string
	CreatedAt time.Time
	Read      bool
}

func (s *Store) AddNotification(ctx context.Context, kind, body, link string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO notifications (kind, body, link, created_at) VALUES (?, ?, ?, ?)`,
		kind, body, link, now())
	return err
}

func (s *Store) Notifications(ctx context.Context, limit int) ([]Notification, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, body, link, created_at, read_at IS NOT NULL
		FROM notifications ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Notification
	for rows.Next() {
		var n Notification
		var created int64
		if err := rows.Scan(&n.ID, &n.Kind, &n.Body, &n.Link, &created, &n.Read); err != nil {
			return nil, err
		}
		n.CreatedAt = fromUnix(created)
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) UnreadNotifications(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notifications WHERE read_at IS NULL`).Scan(&n)
	return n, err
}

func (s *Store) MarkNotificationsRead(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE notifications SET read_at = ? WHERE read_at IS NULL`, now())
	return err
}

// --- Audit log --------------------------------------------------------------

type AuditEntry struct {
	ID        int64
	ActorID   *int64
	Actor     string
	Action    string
	Subject   string
	Detail    string
	IP        string
	CreatedAt time.Time
}

func (s *Store) Audit(ctx context.Context, actorID int64, action, subject, detail, ip string) error {
	var actor any
	if actorID != 0 {
		actor = actorID
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO audit_log (actor_id, action, subject, detail, ip, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, actor, action, subject, detail, ip, now())
	return err
}

func (s *Store) AuditLog(ctx context.Context, limit, offset int) ([]AuditEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.id, a.actor_id, COALESCE(u.email, 'system'), a.action, a.subject,
		a.detail, a.ip, a.created_at FROM audit_log a LEFT JOIN users u ON u.id = a.actor_id
		ORDER BY a.id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var actor sql.NullInt64
		var created int64
		if err := rows.Scan(&e.ID, &actor, &e.Actor, &e.Action, &e.Subject, &e.Detail, &e.IP, &created); err != nil {
			return nil, err
		}
		if actor.Valid {
			e.ActorID = &actor.Int64
		}
		e.CreatedAt = fromUnix(created)
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- Mail outbox ------------------------------------------------------------

type Mail struct {
	ID       int64
	To       string
	Subject  string
	Body     string
	Attempts int
}

func (s *Store) EnqueueMail(ctx context.Context, to, subject, body string) error {
	t := now()
	_, err := s.db.ExecContext(ctx, `INSERT INTO outbox (to_addr, subject, body, next_attempt_at, created_at)
		VALUES (?, ?, ?, ?, ?)`, to, subject, body, t, t)
	return err
}

// Outgoing is one message for EnqueueMails.
type Outgoing struct {
	To      string
	Subject string
	Body    string
}

// EnqueueMails enqueues many messages in one transaction.
func (s *Store) EnqueueMails(ctx context.Context, msgs []Outgoing) error {
	t := now()
	return s.Tx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO outbox (to_addr, subject, body, next_attempt_at, created_at)
			VALUES (?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, m := range msgs {
			if _, err := stmt.ExecContext(ctx, m.To, m.Subject, m.Body, t, t); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) DueMail(ctx context.Context, limit int) ([]Mail, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, to_addr, subject, body, attempts FROM outbox
		WHERE sent_at IS NULL AND next_attempt_at <= ? ORDER BY id LIMIT ?`, now(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Mail
	for rows.Next() {
		var m Mail
		if err := rows.Scan(&m.ID, &m.To, &m.Subject, &m.Body, &m.Attempts); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) MarkMailSent(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE outbox SET sent_at = ?, attempts = attempts + 1 WHERE id = ?`, now(), id)
	return err
}

// MarkMailFailed schedules a retry, or gives up (sent_at stays NULL but the
// next attempt is pushed out of reach) after too many attempts.
func (s *Store) MarkMailFailed(ctx context.Context, id int64, errText string, retryIn time.Duration) error {
	_, err := s.db.ExecContext(ctx, `UPDATE outbox SET attempts = attempts + 1, last_error = ?, next_attempt_at = ?
		WHERE id = ?`, errText, now()+int64(retryIn.Seconds()), id)
	return err
}

// PurgeSentMail drops delivered mail older than the cutoff.
func (s *Store) PurgeSentMail(ctx context.Context, olderThan time.Duration) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM outbox WHERE sent_at IS NOT NULL AND sent_at < ?`,
		now()-int64(olderThan.Seconds()))
	return err
}

// LiveNotificationRecipients returns verified addresses that opted in to
// go-live emails and can watch the channel. For members-only channels that
// means an active membership at or above the required rank; private channels
// notify nobody.
func (s *Store) LiveNotificationRecipients(ctx context.Context, ch *Channel) ([]Recipient, error) {
	var q string
	var args []any
	switch ch.Access {
	case AccessPublic:
		q = `SELECT id, email FROM users WHERE notify_live = 1 AND email_verified_at IS NOT NULL AND disabled_at IS NULL`
	case AccessMembers:
		q = `SELECT DISTINCT u.id, u.email FROM users u JOIN memberships m ON m.user_id = u.id JOIN tiers t ON t.id = m.tier_id
			WHERE u.notify_live = 1 AND u.email_verified_at IS NOT NULL AND u.disabled_at IS NULL
			AND ` + activeMembershipSQL + ` AND t.rank >= ?`
		args = []any{now(), ch.RequiredTierRank}
	default:
		return nil, nil
	}
	return s.recipients(ctx, q, args...)
}

// Recipient is an addressee for bulk mail.
type Recipient struct {
	UserID int64
	Email  string
}

// AdminRecipients returns owners and admins, for operational alerts.
func (s *Store) AdminRecipients(ctx context.Context) ([]Recipient, error) {
	return s.recipients(ctx, `SELECT id, email FROM users WHERE role IN ('owner', 'admin') AND disabled_at IS NULL`)
}

func (s *Store) recipients(ctx context.Context, q string, args ...any) ([]Recipient, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Recipient
	for rows.Next() {
		var r Recipient
		if err := rows.Scan(&r.UserID, &r.Email); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- Chat -------------------------------------------------------------------

type ChatMessage struct {
	ID        int64
	ChannelID int64
	UserID    int64
	UserName  string // as the user set it, possibly empty; show PublicName
	UserRole  string
	Body      string
	CreatedAt time.Time
}

func (s *Store) AddChatMessage(ctx context.Context, channelID, userID int64, body string) (int64, time.Time, error) {
	t := now()
	var id int64
	err := s.db.QueryRowContext(ctx, `INSERT INTO chat_messages (channel_id, user_id, body, created_at)
		VALUES (?, ?, ?, ?) RETURNING id`, channelID, userID, body, t).Scan(&id)
	return id, fromUnix(t), err
}

// RecentChat returns the last n visible messages in chronological order.
func (s *Store) RecentChat(ctx context.Context, channelID int64, n int) ([]ChatMessage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT * FROM (
		SELECT m.id, m.channel_id, m.user_id, u.name, u.role, m.body, m.created_at
		FROM chat_messages m JOIN users u ON u.id = m.user_id
		WHERE m.channel_id = ? AND m.deleted_at IS NULL ORDER BY m.id DESC LIMIT ?) ORDER BY id`, channelID, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatMessage
	for rows.Next() {
		var m ChatMessage
		var created int64
		if err := rows.Scan(&m.ID, &m.ChannelID, &m.UserID, &m.UserName, &m.UserRole, &m.Body, &created); err != nil {
			return nil, err
		}
		m.CreatedAt = fromUnix(created)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) DeleteChatMessage(ctx context.Context, channelID, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat_messages SET deleted_at = ? WHERE id = ? AND channel_id = ?`, now(), id, channelID)
	return err
}

// PurgeChat drops chat older than the cutoff.
func (s *Store) PurgeChat(ctx context.Context, olderThan time.Duration) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM chat_messages WHERE created_at < ?`, now()-int64(olderThan.Seconds()))
	return err
}
