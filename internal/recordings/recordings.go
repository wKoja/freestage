// Package recordings measures the folder MediaMTX records into and keeps it
// under a storage limit by deleting the oldest recordings.
//
// It only reads the folder. Segments are deleted through MediaMTX's API, the
// same way the studio deletes a replay, so it works with the folder mounted
// read-only.
package recordings

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"freestage/internal/mtx"
	"freestage/internal/store"
)

// nameLayout is MediaMTX's recordPath %Y-%m-%d_%H-%M-%S-%f, in UTC.
const nameLayout = "2006-01-02_15-04-05-000000"

// Segment is one recorded file.
type Segment struct {
	Path  string // MediaMTX path, "live/<slug>"
	Start time.Time
	Size  int64
}

// Usage is the recordings folder's size and its disk's free space.
type Usage struct {
	Total    int64     // bytes in every file under <dir>/live
	Free     int64     // bytes free on the folder's disk
	Segments []Segment // oldest first
}

// Measure walks <dir>/live/<slug>/ and reads the free space on dir's disk.
// An empty dir, without live/ yet, measures 0; a missing dir is an error
// (a mistyped path must not read as a full disk).
func Measure(dir string) (Usage, error) {
	return measure(dir, statfsFree)
}

func measure(dir string, free func(string) (int64, error)) (Usage, error) {
	if _, err := os.Stat(dir); err != nil {
		return Usage{}, err
	}
	u, err := walk(dir)
	if err != nil {
		return u, err
	}
	u.Free, err = free(dir)
	return u, err
}

func walk(dir string) (Usage, error) {
	var u Usage
	root := filepath.Join(dir, "live")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root && errors.Is(err, fs.ErrNotExist) {
				return fs.SkipAll
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		u.Total += info.Size()
		rel, _ := filepath.Rel(dir, filepath.Dir(p))
		name := strings.TrimSuffix(d.Name(), filepath.Ext(d.Name()))
		if start, err := time.Parse(nameLayout, name); err == nil {
			u.Segments = append(u.Segments, Segment{Path: filepath.ToSlash(rel), Start: start, Size: info.Size()})
		}
		return nil
	})
	slices.SortFunc(u.Segments, func(a, b Segment) int { return a.Start.Compare(b.Start) })
	return u, err
}

func statfsFree(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// Segments is the part of MediaMTX's API recordings need.
type Segments interface {
	Recording(ctx context.Context, path string) (*mtx.Recording, error)
	DeleteSegment(ctx context.Context, path string, start time.Time) error
}

// DeleteBroadcast removes the recording segments that belong to b, returning
// how many it deleted. MediaMTX closes a segment when a stream ends, so
// segments never span two broadcasts and every segment starting inside this
// one belongs to it. It keeps going past a failed segment and returns the
// first error.
func DeleteBroadcast(ctx context.Context, m Segments, b *store.Broadcast) (int, error) {
	path := "live/" + b.ChannelSlug
	rec, err := m.Recording(ctx, path)
	if err != nil {
		return 0, fmt.Errorf("list recording segments of %s: %w", path, err)
	}
	from, to := b.RecordingWindow()
	n, first := 0, error(nil)
	for _, seg := range rec.Segments {
		if seg.Start.Before(from) || seg.Start.After(to) {
			continue
		}
		if err := m.DeleteSegment(ctx, path, seg.Start); err != nil {
			if first == nil {
				first = fmt.Errorf("delete recording segment %s %s: %w", path, seg.Start.Format(time.RFC3339), err)
			}
			continue
		}
		n++
	}
	return n, first
}

// youngest is how old a segment must be before it can count as a leftover:
// the tracker logs a new broadcast a few seconds after MediaMTX starts
// recording it.
const youngest = 10 * time.Minute

// Pruner deletes the oldest recordings while the folder is over MaxBytes or
// its disk has less than MinFreeBytes free. With neither set, or no Dir, it
// does nothing.
type Pruner struct {
	Dir          string
	MaxBytes     int64
	MinFreeBytes int64
	Store        *store.Store
	MTX          Segments
	Notify       func(ctx context.Context, kind, text, link string)
	Log          *slog.Logger
	// Free reads the free space on dir's disk; nil reads it from the system.
	Free func(dir string) (int64, error)
	// Now is the clock; nil is time.Now.
	Now func() time.Time

	mu       sync.Mutex
	lastFull time.Time // when staff were last alerted
}

func (p *Pruner) Enabled() bool {
	return p != nil && p.Dir != "" && (p.MaxBytes > 0 || p.MinFreeBytes > 0)
}

// Run deletes recordings until the folder is within its limits: first
// segments that belong to no broadcast, then the oldest ended broadcast's
// recording. It never deletes a live broadcast's recording.
func (p *Pruner) Run(ctx context.Context) error {
	if !p.Enabled() {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	free := p.Free
	if free == nil {
		free = statfsFree
	}
	tried := map[string]bool{} // leftovers already deleted once this run
	var before *Usage          // measured before the last deletion
	for {
		u, err := measure(p.Dir, free)
		if err != nil {
			return err
		}
		if before != nil && u.Total >= before.Total {
			// Deleting through MediaMTX didn't shrink what we measure: this
			// isn't the folder MediaMTX records into. Stop before the whole
			// archive goes. (More free space isn't proof: other programs
			// share the disk.)
			p.alert(ctx, "Deleted a recording, but the recordings folder didn't get smaller. "+
				"Check that FREESTAGE_RECORDINGS_DIR is the folder MediaMTX records into; nothing more is deleted until then")
			return errors.New("deleting recordings doesn't shrink " + p.Dir + "; is it the folder MediaMTX records into?")
		}
		before = nil
		reason := p.reason(u)
		if reason == "" {
			return nil
		}
		all, err := p.Store.AllBroadcasts(ctx)
		if err != nil {
			return err
		}
		if done, err := p.deleteLeftover(ctx, u, all, tried); err != nil || done {
			if err != nil {
				return err
			}
			before = &u
			continue
		}
		if n, err := p.deleteOldest(ctx, all, reason); err != nil || n >= 0 {
			if err != nil {
				return err
			}
			if n > 0 {
				before = &u
			}
			continue
		}
		p.full(ctx, all, reason)
		return nil
	}
}

func (p *Pruner) reason(u Usage) string {
	switch {
	case p.MaxBytes > 0 && u.Total > p.MaxBytes:
		return overLimit
	case p.MinFreeBytes > 0 && u.Free < p.MinFreeBytes:
		return lowDisk
	}
	return ""
}

// Why a recording is deleted, as the notification says it.
const (
	overLimit = "to stay under the storage limit"
	lowDisk   = "to keep disk space free"
)

// replayGrace is how long a finished broadcast's recording is safe from the
// storage limit, so the creator can still watch or download last night's
// show; storage may run over the limit meanwhile. The free-space floor
// doesn't wait: a full disk stops the server.
const replayGrace = 24 * time.Hour

func (p *Pruner) inGrace(b store.Broadcast) bool {
	return b.Recorded && b.EndedAt != nil && p.now().Sub(*b.EndedAt) < replayGrace
}

func (p *Pruner) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

type window struct{ from, to time.Time }

// windows maps each MediaMTX path to the stretches its broadcasts cover. A
// live broadcast's stretch has no end yet.
func windows(all []store.Broadcast) map[string][]window {
	out := map[string][]window{}
	for _, b := range all {
		from, to := b.RecordingWindow()
		if b.EndedAt == nil {
			to = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
		}
		path := "live/" + b.ChannelSlug
		out[path] = append(out[path], window{from, to})
	}
	return out
}

// deleteLeftover deletes the oldest segment no broadcast covers.
func (p *Pruner) deleteLeftover(ctx context.Context, u Usage, all []store.Broadcast, tried map[string]bool) (bool, error) {
	covered := windows(all)
	var paths []string
	for _, s := range u.Segments {
		if !slices.Contains(paths, s.Path) {
			paths = append(paths, s.Path)
		}
	}
	var oldest *Segment
	for _, path := range paths {
		rec, err := p.MTX.Recording(ctx, path)
		if err != nil {
			return false, fmt.Errorf("list recording segments of %s: %w", path, err)
		}
	segments:
		for _, seg := range rec.Segments {
			key := path + " " + seg.Start.Format(time.RFC3339Nano)
			if tried[key] || p.now().Sub(seg.Start) < youngest {
				continue
			}
			for _, w := range covered[path] {
				if !seg.Start.Before(w.from) && !seg.Start.After(w.to) {
					continue segments
				}
			}
			if oldest == nil || seg.Start.Before(oldest.Start) {
				oldest = &Segment{Path: path, Start: seg.Start}
			}
		}
	}
	if oldest == nil {
		return false, nil
	}
	tried[oldest.Path+" "+oldest.Start.Format(time.RFC3339Nano)] = true
	if err := p.MTX.DeleteSegment(ctx, oldest.Path, oldest.Start); err != nil {
		return false, fmt.Errorf("delete leftover segment %s %s: %w", oldest.Path, oldest.Start.Format(time.RFC3339), err)
	}
	p.Log.Info("deleted a recording segment no broadcast covers", "path", oldest.Path, "start", oldest.Start)
	return true, nil
}

// deleteOldest deletes the recording of the oldest ended broadcast that has
// one, skipping any whose window reaches into a live broadcast on the same
// channel. It returns how many segments it deleted, or -1 when no broadcast
// was left to delete.
func (p *Pruner) deleteOldest(ctx context.Context, all []store.Broadcast, reason string) (int, error) {
	live := map[int64][]time.Time{} // channel → live broadcasts' starts
	for _, b := range all {
		if b.EndedAt == nil {
			live[b.ChannelID] = append(live[b.ChannelID], b.StartedAt)
		}
	}
	candidates, err := p.Store.RecordedBroadcastsOldestFirst(ctx, 100)
	if err != nil {
		return 0, err
	}
	for i := range candidates {
		b := &candidates[i]
		_, to := b.RecordingWindow()
		if slices.ContainsFunc(live[b.ChannelID], func(start time.Time) bool { return !start.After(to) }) {
			continue
		}
		if reason == overLimit && p.inGrace(*b) {
			continue
		}
		n, err := DeleteBroadcast(ctx, p.MTX, b)
		if err != nil {
			return 0, err
		}
		if err := p.Store.ClearRecorded(ctx, b.ID); err != nil {
			return 0, err
		}
		if n > 0 && b.ReplayState != store.ReplayDeleted {
			title := cmp.Or(b.Title, b.ChannelTitle)
			p.Notify(ctx, "recording_deleted", fmt.Sprintf("Deleted the recording of “%s” (%s) %s",
				title, b.StartedAt.UTC().Format("2 Jan 2006"), reason), "/studio/broadcasts")
		}
		p.Log.Info("deleted a recording "+reason, "broadcast", b.ID, "segments", n)
		return n, nil
	}
	return -1, nil
}

// full says that nothing more can be deleted.
func (p *Pruner) full(ctx context.Context, all []store.Broadcast, reason string) {
	text := "Recording storage is still over the limit, and there are no recordings left to delete"
	switch {
	case reason == overLimit && slices.ContainsFunc(all, p.inGrace):
		text = "Recording storage is over the limit. The newest replays are kept for 24 hours after they end, then deleted"
	case slices.ContainsFunc(all, func(b store.Broadcast) bool { return b.EndedAt == nil }):
		text = "Recording storage is full and only the live broadcast's recording is left"
	}
	p.alert(ctx, text)
}

// alert notifies staff at most once a day; it is logged every time.
func (p *Pruner) alert(ctx context.Context, text string) {
	p.Log.Warn(text)
	if !p.lastFull.IsZero() && p.now().Sub(p.lastFull) < 24*time.Hour {
		return
	}
	p.lastFull = p.now()
	p.Notify(ctx, "recordings_full", text, "/studio/broadcasts")
}
