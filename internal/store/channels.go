package store

import (
	"context"
	"database/sql"
	"time"
)

const (
	AccessPublic  = "public"
	AccessMembers = "members"
	AccessPrivate = "private"

	ChatOff      = "off"
	ChatSignedIn = "signed_in"
	ChatMembers  = "members"
)

type Channel struct {
	ID                  int64
	Slug                string
	Title               string
	Description         string
	StreamKey           string
	Access              string
	RequiredTierID      *int64
	RequiredTierRank    int // 0 when no specific tier is required
	RequiredTierName    string
	ChatMode            string
	Record              bool
	AudioRendition      bool
	AudioKbps           int
	PublishBlockedUntil *time.Time
	Sort                int
	LastNotifiedAt      *time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// PublishBlocked reports whether new publishes are currently refused.
func (c Channel) PublishBlocked(at time.Time) bool {
	return c.PublishBlockedUntil != nil && c.PublishBlockedUntil.After(at)
}

// MediaPath is the MediaMTX path the broadcaster publishes to.
func (c Channel) MediaPath() string { return "live/" + c.Slug }

// AudioPath is the MediaMTX path of the audio-only rendition.
func (c Channel) AudioPath() string { return "audio/" + c.Slug }

// RTCPath is the MediaMTX path of the copy WebRTC viewers read when the
// incoming audio is one WebRTC can't carry (AAC): video untouched, audio Opus.
func (c Channel) RTCPath() string { return "rtc/" + c.Slug }

const channelCols = `c.id, c.slug, c.title, c.description, c.stream_key, c.access, c.required_tier_id,
	COALESCE(t.rank, 0), COALESCE(t.name, ''), c.chat_mode, c.record, c.audio_rendition, c.audio_kbps,
	c.publish_blocked_until, c.sort, c.last_notified_at, c.created_at, c.updated_at`

const channelFrom = ` FROM channels c LEFT JOIN tiers t ON t.id = c.required_tier_id `

func scanChannel(r scanner) (*Channel, error) {
	var c Channel
	var tierID, blocked, notified sql.NullInt64
	var created, updated int64
	err := r.Scan(&c.ID, &c.Slug, &c.Title, &c.Description, &c.StreamKey, &c.Access, &tierID,
		&c.RequiredTierRank, &c.RequiredTierName, &c.ChatMode, &c.Record, &c.AudioRendition, &c.AudioKbps,
		&blocked, &c.Sort, &notified, &created, &updated)
	if err != nil {
		return nil, notFound(err)
	}
	if tierID.Valid {
		c.RequiredTierID = &tierID.Int64
	}
	c.PublishBlockedUntil = nullTime(blocked)
	c.LastNotifiedAt = nullTime(notified)
	c.CreatedAt, c.UpdatedAt = fromUnix(created), fromUnix(updated)
	return &c, nil
}

func (s *Store) ListChannels(ctx context.Context) ([]Channel, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+channelCols+channelFrom+` ORDER BY c.sort, c.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Channel
	for rows.Next() {
		c, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (s *Store) ChannelByID(ctx context.Context, id int64) (*Channel, error) {
	return scanChannel(s.db.QueryRowContext(ctx, `SELECT `+channelCols+channelFrom+` WHERE c.id = ?`, id))
}

func (s *Store) ChannelBySlug(ctx context.Context, slug string) (*Channel, error) {
	return scanChannel(s.db.QueryRowContext(ctx, `SELECT `+channelCols+channelFrom+` WHERE c.slug = ?`, slug))
}

func (s *Store) CountChannels(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM channels`).Scan(&n)
	return n, err
}

// ChannelInput is the editable part of a channel.
type ChannelInput struct {
	Slug           string
	Title          string
	Description    string
	Access         string
	RequiredTierID *int64
	ChatMode       string
	Record         bool
	AudioRendition bool
	AudioKbps      int
	Sort           int
}

func (s *Store) CreateChannel(ctx context.Context, in ChannelInput, streamKey string) (*Channel, error) {
	t := now()
	var id int64
	err := s.db.QueryRowContext(ctx, `INSERT INTO channels (slug, title, description, stream_key, access,
		required_tier_id, chat_mode, record, audio_rendition, audio_kbps, sort, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		in.Slug, in.Title, in.Description, streamKey, in.Access, in.RequiredTierID, in.ChatMode,
		b2i(in.Record), b2i(in.AudioRendition), in.AudioKbps, in.Sort, t, t).Scan(&id)
	if err != nil {
		return nil, err
	}
	return s.ChannelByID(ctx, id)
}

// UpdateChannel saves editable fields. The slug is deliberately not editable:
// it is the MediaMTX path, the recording directory and every shared link.
func (s *Store) UpdateChannel(ctx context.Context, id int64, in ChannelInput) error {
	_, err := s.db.ExecContext(ctx, `UPDATE channels SET title = ?, description = ?, access = ?,
		required_tier_id = ?, chat_mode = ?, record = ?, audio_rendition = ?, audio_kbps = ?, sort = ?, updated_at = ?
		WHERE id = ?`, in.Title, in.Description, in.Access, in.RequiredTierID, in.ChatMode,
		b2i(in.Record), b2i(in.AudioRendition), in.AudioKbps, in.Sort, now(), id)
	return err
}

func (s *Store) SetStreamKey(ctx context.Context, id int64, key string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE channels SET stream_key = ?, updated_at = ? WHERE id = ?`, key, now(), id)
	return err
}

func (s *Store) SetPublishBlock(ctx context.Context, id int64, until *time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE channels SET publish_blocked_until = ?, updated_at = ? WHERE id = ?`,
		unixOrNil(until), now(), id)
	return err
}

// ClaimLiveNotification marks the channel notified if the last notification
// is older than cooldown, and reports whether this caller won. Encoders drop
// and reconnect; without the cooldown every reconnect would email the list.
func (s *Store) ClaimLiveNotification(ctx context.Context, id int64, cooldown time.Duration) (bool, error) {
	t := now()
	res, err := s.db.ExecContext(ctx, `UPDATE channels SET last_notified_at = ?
		WHERE id = ? AND (last_notified_at IS NULL OR last_notified_at < ?)`, t, id, t-int64(cooldown.Seconds()))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) DeleteChannel(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM channels WHERE id = ?`, id)
	return err
}
