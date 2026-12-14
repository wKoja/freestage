package store

import (
	"context"
	"database/sql"
	"time"
)

const (
	ReplayNone      = "none"
	ReplayPublished = "published"
	ReplayHidden    = "hidden"
	ReplayDeleted   = "deleted"
)

type Broadcast struct {
	ID            int64
	ChannelID     int64
	Title         string
	StartedAt     time.Time
	LastSeenAt    time.Time
	EndedAt       *time.Time
	HasVideo      bool
	Tracks        string
	Source        string
	PeakViewers   int
	ViewerSeconds int64
	BytesOut      int64
	Recorded      bool
	ReplayState   string

	// Joined for listings.
	ChannelSlug  string
	ChannelTitle string
}

// Duration is how long the broadcast ran (so far, if still open).
func (b Broadcast) Duration() time.Duration {
	end := b.LastSeenAt
	if b.EndedAt != nil {
		end = *b.EndedAt
	}
	return end.Sub(b.StartedAt)
}

// RecordingWindow is the stretch of time this broadcast's recording falls in.
// MediaMTX starts recording when the stream arrives, a poll before the
// broadcast is noticed, and times are kept to the second. The margin stays
// under the reconnect grace period, so it never reaches a neighbouring
// broadcast's recording.
func (b Broadcast) RecordingWindow() (from, to time.Time) {
	return b.StartedAt.Add(-15 * time.Second), b.StartedAt.Add(b.Duration() + 15*time.Second)
}

// HasReplay reports whether viewers may watch this broadcast back.
func (b Broadcast) HasReplay() bool {
	return b.EndedAt != nil && b.Recorded && b.ReplayState == ReplayPublished
}

const broadcastCols = `b.id, b.channel_id, b.title, b.started_at, b.last_seen_at, b.ended_at, b.has_video, b.tracks,
	b.source, b.peak_viewers, b.viewer_seconds, b.bytes_out, b.recorded, b.replay_state, c.slug, c.title`

const broadcastFrom = ` FROM broadcasts b JOIN channels c ON c.id = b.channel_id `

func scanBroadcast(r scanner) (*Broadcast, error) {
	var b Broadcast
	var started, seen int64
	var ended sql.NullInt64
	err := r.Scan(&b.ID, &b.ChannelID, &b.Title, &started, &seen, &ended, &b.HasVideo, &b.Tracks,
		&b.Source, &b.PeakViewers, &b.ViewerSeconds, &b.BytesOut, &b.Recorded, &b.ReplayState,
		&b.ChannelSlug, &b.ChannelTitle)
	if err != nil {
		return nil, notFound(err)
	}
	b.StartedAt, b.LastSeenAt, b.EndedAt = fromUnix(started), fromUnix(seen), nullTime(ended)
	return &b, nil
}

func (s *Store) queryBroadcasts(ctx context.Context, where string, args ...any) ([]Broadcast, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+broadcastCols+broadcastFrom+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Broadcast
	for rows.Next() {
		b, err := scanBroadcast(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

type BroadcastStart struct {
	ChannelID int64
	Title     string
	StartedAt time.Time
	HasVideo  bool
	Tracks    string
	Source    string
	Recorded  bool
}

func (s *Store) CreateBroadcast(ctx context.Context, in BroadcastStart) (*Broadcast, error) {
	t := in.StartedAt.Unix()
	var id int64
	err := s.db.QueryRowContext(ctx, `INSERT INTO broadcasts (channel_id, title, started_at, last_seen_at, has_video,
		tracks, source, recorded) VALUES (?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		in.ChannelID, in.Title, t, t, b2i(in.HasVideo), in.Tracks, in.Source, b2i(in.Recorded)).Scan(&id)
	if err != nil {
		return nil, err
	}
	return s.BroadcastByID(ctx, id)
}

func (s *Store) BroadcastByID(ctx context.Context, id int64) (*Broadcast, error) {
	return scanBroadcast(s.db.QueryRowContext(ctx, `SELECT `+broadcastCols+broadcastFrom+` WHERE b.id = ?`, id))
}

// OpenBroadcasts returns broadcasts that never recorded an end, which after a
// restart are either still live or ended while the process was down.
func (s *Store) OpenBroadcasts(ctx context.Context) ([]Broadcast, error) {
	return s.queryBroadcasts(ctx, `WHERE b.ended_at IS NULL`)
}

// UpdateBroadcastTracks records what MediaMTX reports arriving, which can
// change after start (an encoder adds a track, or a reconnect changes codec).
func (s *Store) UpdateBroadcastTracks(ctx context.Context, id int64, hasVideo bool, tracks string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE broadcasts SET has_video = ?, tracks = ? WHERE id = ?`, b2i(hasVideo), tracks, id)
	return err
}

func (s *Store) EndBroadcast(ctx context.Context, id int64, endedAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE broadcasts SET ended_at = ?, last_seen_at = MAX(last_seen_at, ?),
		replay_state = CASE WHEN recorded = 1 AND replay_state = 'none' THEN 'published' ELSE replay_state END
		WHERE id = ? AND ended_at IS NULL`, endedAt.Unix(), endedAt.Unix(), id)
	return err
}

func (s *Store) SetReplayState(ctx context.Context, id int64, state string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE broadcasts SET replay_state = ? WHERE id = ?`, state, id)
	return err
}

// ExpireRecordings marks finished broadcasts that started before the cutoff
// as no longer recorded. MediaMTX deletes segments by their start time
// (recordDeleteAfter), so from then on the replay has lost its beginning and
// must stop being listed or offered.
func (s *Store) ExpireRecordings(ctx context.Context, startedBefore time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE broadcasts SET recorded = 0
		WHERE recorded = 1 AND ended_at IS NOT NULL AND started_at < ?`, startedBefore.Unix())
	return err
}

// AllBroadcasts lists every broadcast, oldest first, to tell which recording
// segments belong to one.
func (s *Store) AllBroadcasts(ctx context.Context) ([]Broadcast, error) {
	return s.queryBroadcasts(ctx, `ORDER BY b.started_at`)
}

// RecordedBroadcastsOldestFirst lists ended broadcasts that still have a
// recording, oldest first.
func (s *Store) RecordedBroadcastsOldestFirst(ctx context.Context, limit int) ([]Broadcast, error) {
	return s.queryBroadcasts(ctx, `WHERE b.recorded = 1 AND b.ended_at IS NOT NULL ORDER BY b.started_at LIMIT ?`, limit)
}

// ClearRecorded marks a broadcast's recording as gone, as retention expiry
// does; the broadcast itself stays.
func (s *Store) ClearRecorded(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE broadcasts SET recorded = 0 WHERE id = ?`, id)
	return err
}

func (s *Store) SetBroadcastTitle(ctx context.Context, id int64, title string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE broadcasts SET title = ? WHERE id = ?`, title, id)
	return err
}

// Replays lists published replays, newest first. channelID 0 means all.
func (s *Store) Replays(ctx context.Context, channelID int64, limit int) ([]Broadcast, error) {
	where := `WHERE b.ended_at IS NOT NULL AND b.recorded = 1 AND b.replay_state = 'published'`
	args := []any{}
	if channelID != 0 {
		where += ` AND b.channel_id = ?`
		args = append(args, channelID)
	}
	args = append(args, limit)
	return s.queryBroadcasts(ctx, where+` ORDER BY b.started_at DESC LIMIT ?`, args...)
}

// Broadcasts lists all broadcasts for the studio, newest first.
func (s *Store) Broadcasts(ctx context.Context, channelID int64, limit, offset int) ([]Broadcast, error) {
	where := `WHERE b.replay_state != 'deleted'`
	args := []any{}
	if channelID != 0 {
		where += ` AND b.channel_id = ?`
		args = append(args, channelID)
	}
	args = append(args, limit, offset)
	return s.queryBroadcasts(ctx, where+` ORDER BY b.started_at DESC LIMIT ? OFFSET ?`, args...)
}

// BroadcastStats is a usage delta accumulated in memory and flushed together.
type BroadcastStats struct {
	BroadcastID   int64
	LastSeenAt    time.Time
	PeakViewers   int
	ViewerSeconds int64
	BytesOut      int64
}

// UsageDelta is egress and watch time to add to a channel's daily totals.
type UsageDelta struct {
	ChannelID     int64
	Day           string // YYYY-MM-DD, UTC
	BytesOut      int64
	ViewerSeconds int64
}

// FlushUsage applies accumulated counters in one transaction.
func (s *Store) FlushUsage(ctx context.Context, bs []BroadcastStats, us []UsageDelta) error {
	if len(bs) == 0 && len(us) == 0 {
		return nil
	}
	return s.Tx(ctx, func(tx *sql.Tx) error {
		for _, b := range bs {
			if _, err := tx.ExecContext(ctx, `UPDATE broadcasts SET last_seen_at = MAX(last_seen_at, ?),
				peak_viewers = MAX(peak_viewers, ?), viewer_seconds = viewer_seconds + ?, bytes_out = bytes_out + ?
				WHERE id = ?`, b.LastSeenAt.Unix(), b.PeakViewers, b.ViewerSeconds, b.BytesOut, b.BroadcastID); err != nil {
				return err
			}
		}
		for _, u := range us {
			if _, err := tx.ExecContext(ctx, `INSERT INTO usage_daily (day, channel_id, bytes_out, viewer_seconds)
				VALUES (?, ?, ?, ?) ON CONFLICT (day, channel_id) DO UPDATE SET
				bytes_out = bytes_out + excluded.bytes_out, viewer_seconds = viewer_seconds + excluded.viewer_seconds`,
				u.Day, u.ChannelID, u.BytesOut, u.ViewerSeconds); err != nil {
				return err
			}
		}
		return nil
	})
}

// Usage is aggregate delivery for a period.
type Usage struct {
	BytesOut      int64
	ViewerSeconds int64
}

// UsageSince sums daily usage from day (inclusive, YYYY-MM-DD) onward.
func (s *Store) UsageSince(ctx context.Context, day string) (Usage, error) {
	var u Usage
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes_out), 0), COALESCE(SUM(viewer_seconds), 0)
		FROM usage_daily WHERE day >= ?`, day).Scan(&u.BytesOut, &u.ViewerSeconds)
	return u, err
}

// DailyUsage is one day's totals across channels.
type DailyUsage struct {
	Day string
	Usage
}

func (s *Store) DailyUsageSince(ctx context.Context, day string) ([]DailyUsage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT day, SUM(bytes_out), SUM(viewer_seconds) FROM usage_daily
		WHERE day >= ? GROUP BY day ORDER BY day`, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DailyUsage
	for rows.Next() {
		var d DailyUsage
		if err := rows.Scan(&d.Day, &d.BytesOut, &d.ViewerSeconds); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
