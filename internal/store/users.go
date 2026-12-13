package store

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	RoleOwner     = "owner"
	RoleAdmin     = "admin"
	RoleModerator = "moderator"
	RoleMember    = "member"
)

type User struct {
	ID               int64
	Email            string
	Name             string
	PasswordHash     string
	Role             string
	EmailVerifiedAt  *time.Time
	DisabledAt       *time.Time
	ChatBannedUntil  *time.Time
	NotifyLive       bool
	StripeCustomerID string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// IsStaff covers everyone who can see the studio.
func (u *User) IsStaff() bool {
	return u != nil && (u.Role == RoleOwner || u.Role == RoleAdmin || u.Role == RoleModerator)
}

// IsAdmin covers staff who can change channels, tiers and settings.
func (u *User) IsAdmin() bool {
	return u != nil && (u.Role == RoleOwner || u.Role == RoleAdmin)
}

func (u *User) IsOwner() bool { return u != nil && u.Role == RoleOwner }

func (u *User) Verified() bool { return u != nil && u.EmailVerifiedAt != nil }

func (u *User) DisplayName() string {
	if u == nil {
		return ""
	}
	if u.Name != "" {
		return u.Name
	}
	local, _, _ := strings.Cut(u.Email, "@")
	return local
}

// PublicName is how a user appears to other viewers, in chat: the name they
// chose, or a neutral handle. Never part of the email address, which
// DisplayName falls back to in the studio.
func PublicName(id int64, name string) string {
	if name != "" {
		return name
	}
	return "Viewer " + strconv.FormatInt(id, 10)
}

func (u *User) PublicName() string { return PublicName(u.ID, u.Name) }

// Hidden reports whether r is invisible or reorders the text around it:
// control characters, bidirectional controls, zero-width spaces, the byte
// order mark. Text shown to other people drops them, so it can't display as
// something other than what was typed. Zero-width joiners stay: emoji
// sequences are built from them.
func Hidden(r rune) bool {
	switch {
	case unicode.IsControl(r),
		r == 0x061C, r == 0x200E, r == 0x200F, // Arabic letter mark, LRM, RLM
		r >= 0x202A && r <= 0x202E,            // embeddings and overrides
		r >= 0x2066 && r <= 0x2069,            // isolates
		r == 0x200B, r == 0x2060, r == 0xFEFF: // zero-width space, word joiner, BOM
		return true
	}
	return false
}

// ChatBanned reports whether the user is currently banned from chat.
func (u *User) ChatBanned(at time.Time) bool {
	return u != nil && u.ChatBannedUntil != nil && u.ChatBannedUntil.After(at)
}

// userColsFor lists user columns, qualified with alias when given (for joins).
func userColsFor(alias string) string {
	a := ""
	if alias != "" {
		a = alias + "."
	}
	return a + "id, " + a + "email, " + a + "name, " + a + "password_hash, " + a + "role, " +
		a + "email_verified_at, " + a + "disabled_at, " + a + "chat_banned_until, " + a + "notify_live, " +
		"COALESCE(" + a + "stripe_customer_id, ''), " + a + "created_at, " + a + "updated_at"
}

var userCols = userColsFor("")

func scanUser(r scanner) (*User, error) {
	var u User
	var verified, disabled, banned sql.NullInt64
	var created, updated int64
	err := r.Scan(&u.ID, &u.Email, &u.Name, &u.PasswordHash, &u.Role, &verified, &disabled,
		&banned, &u.NotifyLive, &u.StripeCustomerID, &created, &updated)
	if err != nil {
		return nil, notFound(err)
	}
	u.EmailVerifiedAt = nullTime(verified)
	u.DisabledAt = nullTime(disabled)
	u.ChatBannedUntil = nullTime(banned)
	u.CreatedAt, u.UpdatedAt = fromUnix(created), fromUnix(updated)
	return &u, nil
}

// cleanName trims a display name and drops the characters Hidden reports.
func cleanName(name string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if Hidden(r) {
			return -1
		}
		return r
	}, name))
}

func (s *Store) CreateUser(ctx context.Context, email, name, passwordHash, role string) (*User, error) {
	t := now()
	row := s.db.QueryRowContext(ctx, `INSERT INTO users (email, name, password_hash, role, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?) RETURNING `+userCols,
		strings.TrimSpace(email), cleanName(name), passwordHash, role, t, t)
	return scanUser(row)
}

func (s *Store) UserByID(ctx context.Context, id int64) (*User, error) {
	return scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id))
}

func (s *Store) UserByEmail(ctx context.Context, email string) (*User, error) {
	return scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE email = ?`, strings.TrimSpace(email)))
}

func (s *Store) UserByStripeCustomer(ctx context.Context, customerID string) (*User, error) {
	return scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE stripe_customer_id = ?`, customerID))
}

func (s *Store) HasOwner(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = 'owner'`).Scan(&n)
	return n > 0, err
}

func (s *Store) UpdateUserProfile(ctx context.Context, id int64, name string, notifyLive bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET name = ?, notify_live = ?, updated_at = ? WHERE id = ?`,
		cleanName(name), b2i(notifyLive), now(), id)
	return err
}

// UpdateUserEmail changes the address and voids every emailed link: they
// went to the old one.
func (s *Store) UpdateUserEmail(ctx context.Context, id int64, email string) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET email = ?, email_verified_at = NULL, updated_at = ? WHERE id = ?`,
			strings.TrimSpace(email), now(), id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM user_tokens WHERE user_id = ?`, id)
		return err
	})
}

// SetPassword changes the password and voids any reset link still out.
func (s *Store) SetPassword(ctx context.Context, id int64, hash string) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ?, updated_at = ? WHERE id = ?`, hash, now(), id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM user_tokens WHERE user_id = ? AND purpose = 'reset_password'`, id)
		return err
	})
}

func (s *Store) SetRole(ctx context.Context, id int64, role string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET role = ?, updated_at = ? WHERE id = ?`, role, now(), id)
	return err
}

func (s *Store) MarkEmailVerified(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET email_verified_at = COALESCE(email_verified_at, ?), updated_at = ? WHERE id = ?`,
		now(), now(), id)
	return err
}

func (s *Store) SetDisabled(ctx context.Context, id int64, disabled bool) error {
	var v any
	if disabled {
		v = now()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE users SET disabled_at = ?, updated_at = ? WHERE id = ?`, v, now(), id)
	if err == nil && disabled {
		_, err = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, id)
	}
	return err
}

func (s *Store) SetChatBan(ctx context.Context, id int64, until *time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET chat_banned_until = ?, updated_at = ? WHERE id = ?`, unixOrNil(until), now(), id)
	return err
}

func (s *Store) SetStripeCustomer(ctx context.Context, id int64, customerID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET stripe_customer_id = ?, updated_at = ? WHERE id = ?`, customerID, now(), id)
	return err
}

// UserRow is a user with their best current membership, for studio lists.
type UserRow struct {
	User
	TierName string
	Status   string
}

// ListUsers returns users matching q, newest first: by name, and by email
// address too when searchEmail is set. When staffOnly is set only staff are
// returned.
func (s *Store) ListUsers(ctx context.Context, q string, searchEmail, staffOnly bool, limit, offset int) ([]UserRow, error) {
	where := `1=1`
	// The two membership subqueries in the select list come first in the SQL
	// text, so their placeholders are bound first.
	args := []any{now(), now()}
	if q = strings.TrimSpace(q); q != "" {
		like := "%" + q + "%"
		if searchEmail {
			where += ` AND (u.email LIKE ? OR u.name LIKE ?)`
			args = append(args, like, like)
		} else {
			where += ` AND u.name LIKE ?`
			args = append(args, like)
		}
	}
	if staffOnly {
		where += ` AND u.role != 'member'`
	}
	args = append(args, limit, offset)
	rows, err := s.db.QueryContext(ctx, `SELECT `+userColsFor("u")+`,
		COALESCE((SELECT t.name FROM memberships m JOIN tiers t ON t.id = m.tier_id
			WHERE m.user_id = u.id AND `+activeMembershipSQL+` ORDER BY t.rank DESC LIMIT 1), ''),
		COALESCE((SELECT m.status FROM memberships m JOIN tiers t ON t.id = m.tier_id
			WHERE m.user_id = u.id ORDER BY (`+activeMembershipSQL+`) DESC, t.rank DESC, m.updated_at DESC LIMIT 1), '')
		FROM users u WHERE `+where+` ORDER BY u.id DESC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserRow
	for rows.Next() {
		var r UserRow
		var verified, disabled, banned sql.NullInt64
		var created, updated int64
		if err := rows.Scan(&r.ID, &r.Email, &r.Name, &r.PasswordHash, &r.Role, &verified, &disabled,
			&banned, &r.NotifyLive, &r.StripeCustomerID, &created, &updated, &r.TierName, &r.Status); err != nil {
			return nil, err
		}
		r.EmailVerifiedAt, r.DisabledAt, r.ChatBannedUntil = nullTime(verified), nullTime(disabled), nullTime(banned)
		r.CreatedAt, r.UpdatedAt = fromUnix(created), fromUnix(updated)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// --- Sessions ---------------------------------------------------------------

type Session struct {
	TokenHash  string
	UserID     int64
	ExpiresAt  time.Time
	LastSeenAt time.Time
}

func (s *Store) CreateSession(ctx context.Context, tokenHash string, userID int64, ttl time.Duration, ip, ua string) error {
	t := now()
	if len(ua) > 256 {
		ua = ua[:256]
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions (token_hash, user_id, created_at, expires_at, last_seen_at, ip, user_agent)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, tokenHash, userID, t, t+int64(ttl.Seconds()), t, ip, ua)
	return err
}

// SessionUser resolves a live session to its user. Disabled users have no
// sessions (SetDisabled deletes them) but are filtered here too.
func (s *Store) SessionUser(ctx context.Context, tokenHash string) (*Session, *User, error) {
	row := s.db.QueryRowContext(ctx, `SELECT s.expires_at, s.last_seen_at, `+userColsFor("u")+`
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ? AND u.disabled_at IS NULL`, tokenHash, now())
	var exp, seen int64
	var u User
	var verified, disabled, banned sql.NullInt64
	var created, updated int64
	err := row.Scan(&exp, &seen, &u.ID, &u.Email, &u.Name, &u.PasswordHash, &u.Role, &verified, &disabled,
		&banned, &u.NotifyLive, &u.StripeCustomerID, &created, &updated)
	if err != nil {
		return nil, nil, notFound(err)
	}
	u.EmailVerifiedAt, u.DisabledAt, u.ChatBannedUntil = nullTime(verified), nullTime(disabled), nullTime(banned)
	u.CreatedAt, u.UpdatedAt = fromUnix(created), fromUnix(updated)
	return &Session{TokenHash: tokenHash, UserID: u.ID, ExpiresAt: fromUnix(exp), LastSeenAt: fromUnix(seen)}, &u, nil
}

// TouchSession slides the session's expiry forward.
func (s *Store) TouchSession(ctx context.Context, tokenHash string, ttl time.Duration) error {
	t := now()
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET last_seen_at = ?, expires_at = ? WHERE token_hash = ?`,
		t, t+int64(ttl.Seconds()), tokenHash)
	return err
}

func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// DeleteUserSessions signs a user out everywhere except, optionally, one session.
func (s *Store) DeleteUserSessions(ctx context.Context, userID int64, keepTokenHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND token_hash != ?`, userID, keepTokenHash)
	return err
}

// --- One-time tokens (email verification, password reset) -----------------

func (s *Store) CreateUserToken(ctx context.Context, tokenHash string, userID int64, purpose string, ttl time.Duration) error {
	t := now()
	return s.Tx(ctx, func(tx *sql.Tx) error {
		// One outstanding token per purpose: a new link invalidates the old one.
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_tokens WHERE user_id = ? AND purpose = ?`, userID, purpose); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO user_tokens (token_hash, user_id, purpose, expires_at, created_at)
			VALUES (?, ?, ?, ?, ?)`, tokenHash, userID, purpose, t+int64(ttl.Seconds()), t)
		return err
	})
}

// ConsumeUserToken deletes and returns the token's user if it is valid.
func (s *Store) ConsumeUserToken(ctx context.Context, tokenHash, purpose string) (int64, error) {
	var userID int64
	err := s.db.QueryRowContext(ctx, `DELETE FROM user_tokens WHERE token_hash = ? AND purpose = ? AND expires_at > ?
		RETURNING user_id`, tokenHash, purpose, now()).Scan(&userID)
	return userID, notFound(err)
}

// PurgeExpired removes expired sessions and tokens.
func (s *Store) PurgeExpired(ctx context.Context) error {
	t := now()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, t); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM user_tokens WHERE expires_at <= ?`, t)
	return err
}
