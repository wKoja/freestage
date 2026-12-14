package recordings

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"freestage/internal/mtx"
	"freestage/internal/store"
)

const layout = "2006-01-02_15-04-05-000000"

// writeSegment creates a recording file the way MediaMTX names it.
func writeSegment(t *testing.T, dir, slug string, start time.Time, size int64) {
	t.Helper()
	folder := filepath.Join(dir, "live", slug)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(folder, start.UTC().Format(layout)+".mp4"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
}

// fakeMTX lists and deletes segments in the folder, as MediaMTX would.
type fakeMTX struct {
	dir     string
	mu      sync.Mutex
	deleted []string
}

func (f *fakeMTX) Recording(_ context.Context, path string) (*mtx.Recording, error) {
	rec := &mtx.Recording{Name: path}
	entries, _ := os.ReadDir(filepath.Join(f.dir, path))
	for _, e := range entries {
		if t, err := time.Parse(layout, strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))); err == nil {
			rec.Segments = append(rec.Segments, mtx.RecordingSegment{Start: t})
		}
	}
	return rec, nil
}

func (f *fakeMTX) DeleteSegment(_ context.Context, path string, start time.Time) error {
	f.mu.Lock()
	f.deleted = append(f.deleted, path+" "+start.UTC().Format(time.RFC3339))
	f.mu.Unlock()
	return os.Remove(filepath.Join(f.dir, path, start.UTC().Format(layout)+".mp4"))
}

type fixture struct {
	dir   string
	st    *store.Store
	mtx   *fakeMTX
	p     *Pruner
	notes []string
	now   time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	dir := t.TempDir()
	f := &fixture{dir: dir, st: st, mtx: &fakeMTX{dir: dir}, now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	f.p = &Pruner{Dir: dir, Store: st, MTX: f.mtx, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Notify: func(_ context.Context, kind, text, _ string) { f.notes = append(f.notes, kind+": "+text) },
		Now:    func() time.Time { return f.now }}
	return f
}

// broadcast records an ended broadcast on slug with one segment of size
// bytes. ended false leaves it live.
func (f *fixture) broadcast(t *testing.T, slug, title string, start time.Time, size int64, ended bool) *store.Broadcast {
	t.Helper()
	ctx := context.Background()
	ch, err := f.st.ChannelBySlug(ctx, slug)
	if err != nil {
		ch, err = f.st.CreateChannel(ctx, store.ChannelInput{Slug: slug, Title: strings.ToUpper(slug), Access: store.AccessPublic,
			ChatMode: store.ChatSignedIn, Record: true, AudioKbps: 128}, "key-"+slug)
		if err != nil {
			t.Fatal(err)
		}
	}
	b, err := f.st.CreateBroadcast(ctx, store.BroadcastStart{ChannelID: ch.ID, StartedAt: start, Recorded: true})
	if err != nil {
		t.Fatal(err)
	}
	if title != "" {
		f.st.SetBroadcastTitle(ctx, b.ID, title)
	}
	if ended {
		f.st.EndBroadcast(ctx, b.ID, start.Add(time.Hour))
	}
	writeSegment(t, f.dir, slug, start.Add(time.Second), size)
	b, _ = f.st.BroadcastByID(ctx, b.ID)
	return b
}

func TestMeasureSumsSegmentsAndReadsFreeSpace(t *testing.T) {
	dir := t.TempDir()
	a := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
	writeSegment(t, dir, "show", a.Add(time.Hour), 300)
	writeSegment(t, dir, "show", a, 200)
	writeSegment(t, dir, "other", a.Add(30*time.Minute), 100)
	u, err := Measure(dir)
	if err != nil {
		t.Fatal(err)
	}
	if u.Total != 600 || u.Free <= 0 || len(u.Segments) != 3 {
		t.Fatalf("usage = %+v", u)
	}
	want := []Segment{{"live/show", a, 200}, {"live/other", a.Add(30 * time.Minute), 100}, {"live/show", a.Add(time.Hour), 300}}
	for i, s := range u.Segments {
		if s.Path != want[i].Path || !s.Start.Equal(want[i].Start) || s.Size != want[i].Size {
			t.Fatalf("segment %d = %+v, want %+v", i, s, want[i])
		}
	}
	// A folder MediaMTX hasn't written to yet is empty; a missing one (a
	// mistyped path) is an error, not an empty disk.
	if u, err := Measure(t.TempDir()); err != nil || u.Total != 0 || u.Free <= 0 {
		t.Fatalf("empty folder: %+v, %v", u, err)
	}
	if _, err := Measure(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("no error for a missing folder")
	}
}

func TestPrunerDoesNothingWithoutLimits(t *testing.T) {
	f := newFixture(t)
	f.broadcast(t, "show", "", f.now.Add(-48*time.Hour), 1000, true)
	if err := f.p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.p.Dir, f.p.MaxBytes = "", 10
	if err := f.p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.mtx.deleted) != 0 || len(f.notes) != 0 {
		t.Fatalf("deleted %v, notes %v", f.mtx.deleted, f.notes)
	}
}

func TestPrunerDeletesLeftoversFirst(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	b := f.broadcast(t, "show", "", f.now.Add(-48*time.Hour), 100, true)
	// Newer than the broadcast, but no broadcast covers it.
	writeSegment(t, f.dir, "show", f.now.Add(-24*time.Hour), 100)
	// From a channel that no longer exists.
	writeSegment(t, f.dir, "gone", f.now.Add(-30*time.Hour), 100)
	// Just started: the tracker may not have logged its broadcast yet.
	writeSegment(t, f.dir, "new", f.now.Add(-time.Minute), 10)
	f.p.MaxBytes = 150
	if err := f.p.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.mtx.deleted) != 2 || !strings.HasPrefix(f.mtx.deleted[0], "live/gone ") || !strings.HasPrefix(f.mtx.deleted[1], "live/show ") {
		t.Fatalf("deleted %v", f.mtx.deleted)
	}
	if b, _ = f.st.BroadcastByID(ctx, b.ID); !b.Recorded {
		t.Fatal("the broadcast's recording went before the leftovers")
	}
	if len(f.notes) != 0 {
		t.Fatalf("notes = %v", f.notes)
	}
}

func TestPrunerDeletesOldestBroadcastAndKeepsItsRow(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	first := f.broadcast(t, "show", "First show", time.Date(2026, 10, 29, 18, 0, 0, 0, time.UTC), 100, true)
	second := f.broadcast(t, "show", "Second show", time.Date(2026, 11, 5, 18, 0, 0, 0, time.UTC), 100, true)
	f.p.MaxBytes = 150
	if err := f.p.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.mtx.deleted) != 1 || f.mtx.deleted[0] != "live/show 2026-10-29T18:00:01Z" {
		t.Fatalf("deleted %v", f.mtx.deleted)
	}
	first, _ = f.st.BroadcastByID(ctx, first.ID)
	second, _ = f.st.BroadcastByID(ctx, second.ID)
	if first.Recorded || !second.Recorded {
		t.Fatalf("recorded: first %v, second %v", first.Recorded, second.Recorded)
	}
	if list, _ := f.st.Broadcasts(ctx, 0, 10, 0); len(list) != 2 {
		t.Fatalf("broadcast rows = %d, want both kept", len(list))
	}
	want := "recording_deleted: Deleted the recording of “First show” (29 Oct 2026) to stay under the storage limit"
	if len(f.notes) != 1 || f.notes[0] != want {
		t.Fatalf("notes = %v", f.notes)
	}
}

func TestPrunerNeverDeletesTheLiveRecording(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.broadcast(t, "show", "", f.now.Add(-3*time.Hour), 100, false)
	f.p.MaxBytes = 50
	for range 2 {
		if err := f.p.Run(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.mtx.deleted) != 0 {
		t.Fatalf("deleted the live recording: %v", f.mtx.deleted)
	}
	want := "recordings_full: Recording storage is full and only the live broadcast's recording is left"
	if len(f.notes) != 1 || f.notes[0] != want {
		t.Fatalf("notes = %v", f.notes)
	}
	f.now = f.now.Add(25 * time.Hour)
	f.p.Run(ctx)
	if len(f.notes) != 2 {
		t.Fatalf("a day later: notes = %v", f.notes)
	}
}

func TestPrunerHonoursFreeSpaceFloor(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.broadcast(t, "show", "Old", time.Date(2026, 10, 29, 18, 0, 0, 0, time.UTC), 100, true)
	f.broadcast(t, "show", "New", time.Date(2026, 11, 5, 18, 0, 0, 0, time.UTC), 100, true)
	// A 1000-byte disk holding only the recordings.
	f.p.Free = func(dir string) (int64, error) {
		u, err := walk(dir)
		return 1000 - u.Total, err
	}
	f.p.MinFreeBytes = 850
	if err := f.p.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.mtx.deleted) != 1 || len(f.notes) != 1 || !strings.HasSuffix(f.notes[0], "to keep disk space free") {
		t.Fatalf("deleted %v, notes %v", f.mtx.deleted, f.notes)
	}
}

// A show stays for 24 hours after it ends even if that puts storage over the
// limit, so the creator can still watch or download it; it goes after that.
func TestPrunerKeepsAReplayForADayUnderTheSizeLimit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	old := f.broadcast(t, "show", "Old", f.now.Add(-72*time.Hour), 100, true)
	recent := f.broadcast(t, "show", "Last night", f.now.Add(-3*time.Hour), 100, true) // ended 2 hours ago
	f.p.MaxBytes = 50
	if err := f.p.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.mtx.deleted) != 1 || f.mtx.deleted[0] != "live/show "+old.StartedAt.Add(time.Second).Format(time.RFC3339) {
		t.Fatalf("deleted %v, want only the old show", f.mtx.deleted)
	}
	want := "recordings_full: Recording storage is over the limit. The newest replays are kept for 24 hours after they end, then deleted"
	if len(f.notes) != 2 || f.notes[1] != want {
		t.Fatalf("notes = %v", f.notes)
	}

	f.now = f.now.Add(21 * time.Hour) // 23 hours after it ended
	f.p.Run(ctx)
	if len(f.mtx.deleted) != 1 {
		t.Fatalf("deleted %v before the day was up", f.mtx.deleted)
	}
	f.now = f.now.Add(2 * time.Hour) // 25 hours
	f.p.Run(ctx)
	if b, _ := f.st.BroadcastByID(ctx, recent.ID); len(f.mtx.deleted) != 2 || b.Recorded {
		t.Fatalf("a day after it ended: deleted %v", f.mtx.deleted)
	}
}

// The free-space floor doesn't wait: a full disk stops the server.
func TestPrunerFreeSpaceFloorDoesntWaitForTheReplayGrace(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.broadcast(t, "show", "Last night", f.now.Add(-3*time.Hour), 100, true)
	f.p.Free = func(dir string) (int64, error) {
		u, err := walk(dir)
		return 1000 - u.Total, err
	}
	f.p.MinFreeBytes = 950
	if err := f.p.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.mtx.deleted) != 1 || !strings.HasSuffix(f.notes[0], "to keep disk space free") {
		t.Fatalf("deleted %v, notes %v", f.mtx.deleted, f.notes)
	}
}

// A mistyped FREESTAGE_RECORDINGS_DIR must not read as a full disk.
func TestPrunerStopsWhenTheFolderIsMissing(t *testing.T) {
	f := newFixture(t)
	f.broadcast(t, "show", "", time.Date(2026, 10, 29, 18, 0, 0, 0, time.UTC), 100, true)
	f.p.Dir = filepath.Join(f.dir, "recordings-typo")
	f.p.MinFreeBytes = 10 << 30
	if err := f.p.Run(context.Background()); err == nil {
		t.Fatal("no error for a missing folder")
	}
	if len(f.mtx.deleted) != 0 {
		t.Fatalf("deleted %v", f.mtx.deleted)
	}
}

// If the measured folder isn't the one MediaMTX records into, deleting
// doesn't shrink it: stop after the first deletion instead of emptying the
// archive.
func TestPrunerStopsWhenDeletingDoesntShrinkTheFolder(t *testing.T) {
	f := newFixture(t)
	for i := range 3 {
		f.broadcast(t, "show", "", time.Date(2026, 10, 1+i, 18, 0, 0, 0, time.UTC), 100, true)
	}
	measured := t.TempDir()
	writeSegment(t, measured, "show", time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), 1000)
	f.p.Dir, f.p.MaxBytes = measured, 500
	// Other programs free space on the disk meanwhile: that isn't the
	// recordings getting smaller.
	free := int64(1 << 30)
	f.p.Free = func(string) (int64, error) { free += 1 << 20; return free, nil }
	if err := f.p.Run(context.Background()); err == nil {
		t.Fatal("no error when deleting freed nothing")
	}
	if len(f.mtx.deleted) != 1 {
		t.Fatalf("deleted %v, want one before stopping", f.mtx.deleted)
	}
	if len(f.notes) == 0 || !strings.Contains(f.notes[len(f.notes)-1], "FREESTAGE_RECORDINGS_DIR") {
		t.Fatalf("notes = %v", f.notes)
	}
}
