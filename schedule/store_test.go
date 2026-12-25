package schedule

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestStore_ValidationAndLifecycle(t *testing.T) {
	t0 := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	s := NewMemoryStore()
	s.Now = func() time.Time { return t0 }

	if _, err := s.Create(CreateJobInput{Prompt: "  ", Kind: KindInterval, IntervalSeconds: 300}); err == nil {
		t.Fatal("expected error for blank prompt")
	}
	if _, err := s.Create(CreateJobInput{Prompt: "p", Kind: KindInterval, IntervalSeconds: 299}); err == nil {
		t.Fatal("expected error for interval < 300")
	}
	if _, err := s.Create(CreateJobInput{Prompt: "p", Kind: KindCron, Cron: "0 9 * * *", TimeZone: "Local"}); err == nil {
		t.Fatal("expected error for Local timezone")
	}

	j, err := s.Create(CreateJobInput{
		Name:            "daily",
		Prompt:          "run report",
		Kind:            KindInterval,
		IntervalSeconds: 600,
		WorkingDir:      "/repo",
		Model:           "gpt-5",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !j.Enabled {
		t.Fatal("expected Enabled to default to true")
	}

	// Disable and re-enable after time advances: NextFireAt moves into the future.
	if _, err := s.SetEnabled(j.ID, false); err != nil {
		t.Fatalf("SetEnabled(false): %v", err)
	}
	s.Now = func() time.Time { return t0.Add(2 * time.Hour) }
	if due := s.DrainDue(t0.Add(2*time.Hour), false); len(due) != 0 {
		t.Fatalf("disabled job must not fire: %+v", due)
	}
	reenabled, err := s.SetEnabled(j.ID, true)
	if err != nil {
		t.Fatalf("SetEnabled(true): %v", err)
	}
	if want := t0.Add(2*time.Hour + 10*time.Minute); !reenabled.NextFireAt.Equal(want) {
		t.Fatalf("re-enabled NextFireAt = %s, want %s", reenabled.NextFireAt, want)
	}

	// History cap at 20 entries.
	for i := 0; i < 25; i++ {
		ts := t0.Add(time.Duration(i) * time.Minute)
		if err := s.RecordRun(j.ID, RunRecord{
			StartedAt:  ts,
			FinishedAt: ts.Add(time.Second),
			Status:     RunStatusSucceeded,
			SessionID:  fmt.Sprintf("sess-%d", i),
		}); err != nil {
			t.Fatalf("RecordRun %d: %v", i, err)
		}
	}
	got, ok := s.Get(j.ID)
	if !ok {
		t.Fatal("Get failed")
	}
	if len(got.History) != MaxHistoryEntries {
		t.Fatalf("History len = %d, want %d", len(got.History), MaxHistoryEntries)
	}
	if got.History[0].SessionID != "sess-5" || got.LastSessionID != "sess-24" || got.RunCount != 25 {
		t.Fatalf("unexpected history state: first=%q last=%q count=%d", got.History[0].SessionID, got.LastSessionID, got.RunCount)
	}
}

func TestStore_UpdateIntervalRecomputesFromNow(t *testing.T) {
	t0 := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	now := t0
	s := NewMemoryStore()
	s.Now = func() time.Time { return now }

	// Create a 6-hour interval job and fire it once at t0+6h.
	j, err := s.Create(CreateJobInput{
		Prompt:          "check",
		Kind:            KindInterval,
		IntervalSeconds: 6 * 3600,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	now = t0.Add(6 * time.Hour)
	if due := s.DrainDue(now, false); len(due) != 1 {
		t.Fatalf("expected 1 due job at t0+6h, got %d", len(due))
	}

	// Advance 2 more hours and shorten interval to 10m. NextFireAt must anchor
	// to now (t0+8h10m), NOT stale LastFired (t0+6h10m).
	now = t0.Add(8 * time.Hour)
	updated, err := s.Update(j.ID, func(job *Job) error {
		job.IntervalSeconds = 600
		return nil
	})
	if err != nil {
		t.Fatalf("Update interval: %v", err)
	}
	wantNext := now.Add(10 * time.Minute)
	if !updated.NextFireAt.Equal(wantNext) {
		t.Fatalf("updated NextFireAt = %s, want %s", updated.NextFireAt, wantNext)
	}
	if updated.Status(now) != StatusScheduled {
		t.Fatalf("updated Status = %q, want %q", updated.Status(now), StatusScheduled)
	}
	if due := s.DrainDue(now, true); len(due) != 0 {
		t.Fatalf("unexpected drain immediately after update: %+v", due)
	}
	after, _ := s.Get(j.ID)
	if !after.NextFireAt.Equal(wantNext) {
		t.Fatalf("MisfireSkip altered NextFireAt to %s, want %s", after.NextFireAt, wantNext)
	}

	// Updating only Prompt preserves the existing NextFireAt.
	now = now.Add(2 * time.Minute)
	promptOnly, err := s.Update(j.ID, func(job *Job) error {
		job.Prompt = "updated prompt"
		return nil
	})
	if err != nil {
		t.Fatalf("Update prompt: %v", err)
	}
	if !promptOnly.NextFireAt.Equal(wantNext) {
		t.Fatalf("prompt-only Update changed NextFireAt to %s, want %s", promptOnly.NextFireAt, wantNext)
	}
}

func TestDrainDue_GraceWindowAndMisfirePolicies(t *testing.T) {
	t0 := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)

	// 1. Within grace window (10s late < 60s): fires normally even with skipMisfires=true.
	s := NewMemoryStore()
	s.Now = func() time.Time { return t0 }
	at := t0.Add(time.Minute)
	_, err := s.Create(CreateJobInput{Prompt: "jitter", Kind: KindOneShot, At: &at})
	if err != nil {
		t.Fatal(err)
	}
	due := s.DrainDue(at.Add(10*time.Second), true)
	if len(due) != 1 || due[0].Prompt != "jitter" {
		t.Fatalf("expected job within grace window to fire, got %+v", due)
	}

	// 2. Beyond grace window with skipMisfires=true: oneshot skipped & delivered; interval jumps forward.
	s2 := NewMemoryStore()
	s2.Now = func() time.Time { return t0 }
	at2 := t0.Add(time.Minute)
	one, _ := s2.Create(CreateJobInput{Prompt: "stale-one", Kind: KindOneShot, At: &at2})
	rep, _ := s2.Create(CreateJobInput{Prompt: "stale-rep", Kind: KindInterval, IntervalSeconds: 300})
	late := t0.Add(2 * time.Hour)
	if due := s2.DrainDue(late, true); len(due) != 0 {
		t.Fatalf("expected misfires to be skipped, got %+v", due)
	}
	oneGot, _ := s2.Get(one.ID)
	if !oneGot.Delivered || oneGot.Status(late) != StatusDelivered {
		t.Fatalf("expected skipped oneshot to be marked delivered, got %+v", oneGot)
	}
	repGot, _ := s2.Get(rep.ID)
	if !repGot.NextFireAt.Equal(late.Add(5 * time.Minute)) {
		t.Fatalf("expected skipped interval to jump to %s, got %s", late.Add(5*time.Minute), repGot.NextFireAt)
	}

	// 3. Beyond grace window with skipMisfires=false: catches up ONCE (no burst).
	s3 := NewMemoryStore()
	s3.Now = func() time.Time { return t0 }
	_, _ = s3.Create(CreateJobInput{Prompt: "catchup-rep", Kind: KindInterval, IntervalSeconds: 300})
	due = s3.DrainDue(late, false)
	if len(due) != 1 || due[0].Prompt != "catchup-rep" {
		t.Fatalf("expected single catch-up fire, got %+v", due)
	}
	if second := s3.DrainDue(late.Add(time.Second), false); len(second) != 0 {
		t.Fatalf("expected no burst on subsequent drain, got %+v", second)
	}
}

func TestFileStore_PersistencePermissionsAndErrors(t *testing.T) {
	t0 := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "schedules.json")

	fs, err := NewFileStore(path)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	fs.Now = func() time.Time { return t0 }
	j, err := fs.Create(CreateJobInput{
		Name:            "persist-me",
		Prompt:          "check",
		Kind:            KindCron,
		Cron:            "0 9 * * *",
		TimeZone:        "UTC",
		IntervalSeconds: 0,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("store file mode = %o, want 0600", perm)
		}
	}

	// Re-open and confirm state persisted.
	reopened, err := NewFileStore(path)
	if err != nil {
		t.Fatalf("reopen NewFileStore: %v", err)
	}
	got, ok := reopened.Get(j.ID)
	if !ok || got.Name != "persist-me" || got.Kind != KindCron {
		t.Fatalf("reopened job = (%+v, %v)", got, ok)
	}

	// Corrupt JSON must error explicitly.
	badJSON := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(badJSON, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileStore(badJSON); err == nil {
		t.Fatal("expected error for corrupt JSON")
	}

	// Unsupported version must error explicitly.
	badVer := filepath.Join(t.TempDir(), "badver.json")
	if err := os.WriteFile(badVer, []byte(`{"version":99,"jobs":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileStore(badVer); err == nil {
		t.Fatal("expected error for unsupported schema version")
	}
}

func TestFileStore_ConcurrentRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "race.json")
	fs, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				at := time.Now().UTC()
				created, err := fs.Create(CreateJobInput{
					Prompt: fmt.Sprintf("p-%d-%d", id, j),
					Kind:   KindOneShot,
					At:     &at,
				})
				if err == nil {
					_ = fs.RecordRun(created.ID, RunRecord{StartedAt: at, Status: RunStatusSucceeded, SessionID: "s"})
				}
				_ = fs.DrainDue(time.Now().UTC(), false)
				_ = fs.List()
			}
		}(i)
	}
	wg.Wait()
}

func TestStore_IntervalBounds(t *testing.T) {
	t0 := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	s := NewMemoryStore()
	s.Now = func() time.Time { return t0 }

	// Minimum and maximum valid values succeed.
	minJob, err := s.Create(CreateJobInput{Prompt: "min", Kind: KindInterval, IntervalSeconds: MinIntervalSeconds})
	if err != nil {
		t.Fatalf("Create min: %v", err)
	}
	if !minJob.NextFireAt.Equal(t0.Add(time.Duration(MinIntervalSeconds) * time.Second)) {
		t.Fatalf("min NextFireAt = %s", minJob.NextFireAt)
	}
	maxJob, err := s.Create(CreateJobInput{Prompt: "max", Kind: KindInterval, IntervalSeconds: MaxIntervalSeconds})
	if err != nil {
		t.Fatalf("Create max: %v", err)
	}
	if !maxJob.NextFireAt.After(t0) {
		t.Fatalf("max NextFireAt = %s, want after %s", maxJob.NextFireAt, t0)
	}

	// Overflow values fail on Create and Update.
	for _, invalid := range []int64{MinIntervalSeconds - 1, MaxIntervalSeconds + 1, math.MaxInt64} {
		if _, err := s.Create(CreateJobInput{Prompt: "bad", Kind: KindInterval, IntervalSeconds: invalid}); err == nil {
			t.Fatalf("Create(%d) expected error, got nil", invalid)
		}
		if _, err := s.Update(minJob.ID, func(j *Job) error {
			j.IntervalSeconds = invalid
			return nil
		}); err == nil {
			t.Fatalf("Update(%d) expected error, got nil", invalid)
		}
	}

	// Unknown ID wraps ErrJobNotFound.
	if err := s.RecordRun("sched-999", RunRecord{Status: RunStatusSucceeded}); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("RecordRun unknown err = %v, want ErrJobNotFound", err)
	}
}

func TestFileStore_ResetMonotonicIDAndReloadValidation(t *testing.T) {
	t0 := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "schedules.json")

	fs, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	fs.Now = func() time.Time { return t0 }
	at := t0.Add(time.Hour)
	j1, err := fs.Create(CreateJobInput{Prompt: "first", Kind: KindOneShot, At: &at})
	if err != nil {
		t.Fatal(err)
	}
	fs.Reset()

	// Reopen after Reset: ID sequence must remain monotonic.
	reopened, err := NewFileStore(path)
	if err != nil {
		t.Fatalf("reopen after Reset: %v", err)
	}
	reopened.Now = func() time.Time { return t0 }
	j2, err := reopened.Create(CreateJobInput{Prompt: "second", Kind: KindOneShot, At: &at})
	if err != nil {
		t.Fatal(err)
	}
	if j2.ID == j1.ID || j2.ID != "sched-2" {
		t.Fatalf("reopened ID after Reset = %q (prev %q), want sched-2", j2.ID, j1.ID)
	}

	// Stale nextId in JSON file must advance past max existing sched-N ID.
	stalePath := filepath.Join(t.TempDir(), "stale.json")
	staleJSON := `{"version":1,"nextId":0,"jobs":[{"id":"sched-7","prompt":"p","kind":"interval","intervalSeconds":300,"enabled":true}]}`
	if err := os.WriteFile(stalePath, []byte(staleJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	staleFS, err := NewFileStore(stalePath)
	if err != nil {
		t.Fatalf("NewFileStore(stale): %v", err)
	}
	j8, err := staleFS.Create(CreateJobInput{Prompt: "after-stale", Kind: KindOneShot, At: &at})
	if err != nil {
		t.Fatal(err)
	}
	if j8.ID != "sched-8" {
		t.Fatalf("stale nextId produced %q, want sched-8", j8.ID)
	}

	// Persisted job with overflowing intervalSeconds must fail on load.
	overPath := filepath.Join(t.TempDir(), "over.json")
	overJSON := fmt.Sprintf(`{"version":1,"nextId":1,"jobs":[{"id":"sched-1","prompt":"p","kind":"interval","intervalSeconds":%d,"enabled":true}]}`, int64(math.MaxInt64))
	if err := os.WriteFile(overPath, []byte(overJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileStore(overPath); err == nil {
		t.Fatal("expected NewFileStore to reject overflowing intervalSeconds")
	}
}
