package schedule

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunner_RecordsOutcomesAndWaitsOnCancel(t *testing.T) {
	t0 := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	store.Now = func() time.Time { return t0 }

	at := t0
	okJob, err := store.Create(CreateJobInput{Prompt: "succeed", Kind: KindOneShot, At: &at})
	if err != nil {
		t.Fatal(err)
	}
	failJob, err := store.Create(CreateJobInput{Prompt: "fail", Kind: KindOneShot, At: &at})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var onErrCalls []string
	var finished atomic.Int32
	started := make(chan struct{}, 2)
	release := make(chan struct{})

	runner, err := NewRunner(RunnerOptions{
		Store:         store,
		TickInterval:  20 * time.Millisecond,
		MisfirePolicy: MisfireCatchUpOnce,
		Now:           func() time.Time { return t0 },
		Dispatch: func(_ context.Context, job Job) RunOutcome {
			started <- struct{}{}
			<-release
			finished.Add(1)
			if job.ID == failJob.ID {
				return RunOutcome{SessionID: "sess-fail", Err: errors.New("boom")}
			}
			return RunOutcome{SessionID: "sess-ok"}
		},
		OnError: func(job Job, err error) {
			mu.Lock()
			onErrCalls = append(onErrCalls, job.ID+":"+err.Error())
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()

	// Wait until both jobs are in flight.
	<-started
	<-started
	cancel()
	// Run must wait for in-flight jobs before returning.
	time.Sleep(30 * time.Millisecond)
	if finished.Load() != 0 {
		t.Fatalf("expected jobs still blocked before release")
	}
	close(release)

	if err := <-done; err != nil {
		t.Fatalf("Runner.Run: %v", err)
	}
	if finished.Load() != 2 {
		t.Fatalf("expected both in-flight jobs to finish before Run returned, got %d", finished.Load())
	}

	gotOK, _ := store.Get(okJob.ID)
	if gotOK.LastStatus != RunStatusSucceeded || gotOK.LastSessionID != "sess-ok" || gotOK.RunCount != 1 {
		t.Fatalf("okJob = %+v", gotOK)
	}
	gotFail, _ := store.Get(failJob.ID)
	if gotFail.LastStatus != RunStatusFailed || gotFail.LastError != "boom" || gotFail.LastSessionID != "sess-fail" {
		t.Fatalf("failJob = %+v", gotFail)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(onErrCalls) != 1 || onErrCalls[0] != failJob.ID+":boom" {
		t.Fatalf("onErrCalls = %+v", onErrCalls)
	}
}

func TestRunner_OverlapPrevention(t *testing.T) {
	t0 := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	cur := t0
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}

	store := NewMemoryStore()
	store.Now = nowFn
	_, err := store.Create(CreateJobInput{Prompt: "slow", Kind: KindInterval, IntervalSeconds: 300})
	if err != nil {
		t.Fatal(err)
	}

	var active atomic.Int32
	var maxActive atomic.Int32
	var dispatches atomic.Int32
	release := make(chan struct{})

	runner, err := NewRunner(RunnerOptions{
		Store:         store,
		TickInterval:  15 * time.Millisecond,
		MisfirePolicy: MisfireCatchUpOnce,
		Now:           nowFn,
		Dispatch: func(_ context.Context, _ Job) RunOutcome {
			n := active.Add(1)
			for {
				prev := maxActive.Load()
				if n <= prev || maxActive.CompareAndSwap(prev, n) {
					break
				}
			}
			dispatches.Add(1)
			<-release
			active.Add(-1)
			return RunOutcome{}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	// Advance past first due slot and invoke tick twice while first dispatch is blocked.
	advance(5 * time.Minute)
	runner.tick(ctx)
	time.Sleep(15 * time.Millisecond)
	advance(5 * time.Minute)
	runner.tick(ctx)
	time.Sleep(15 * time.Millisecond)

	if maxActive.Load() != 1 || dispatches.Load() != 1 {
		close(release)
		cancel()
		runner.wg.Wait()
		t.Fatalf("overlap prevention failed: maxActive=%d dispatches=%d", maxActive.Load(), dispatches.Load())
	}
	close(release)
	cancel()
	runner.wg.Wait()
}

func TestRunner_ResetDoesNotReuseIDOrPolluteNewJob(t *testing.T) {
	t0 := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)

	stores := []struct {
		name  string
		build func(t *testing.T) Store
	}{
		{"MemoryStore", func(t *testing.T) Store {
			s := NewMemoryStore()
			s.Now = func() time.Time { return t0 }
			return s
		}},
		{"FileStore", func(t *testing.T) Store {
			fs, err := NewFileStore(filepath.Join(t.TempDir(), "schedules.json"))
			if err != nil {
				t.Fatal(err)
			}
			fs.Now = func() time.Time { return t0 }
			return fs
		}},
	}

	for _, tc := range stores {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.build(t)
			at := t0
			jobA, err := store.Create(CreateJobInput{Prompt: "old", Kind: KindOneShot, At: &at})
			if err != nil {
				t.Fatal(err)
			}

			started := make(chan struct{})
			release := make(chan struct{})
			var onErrCount atomic.Int32

			runner, err := NewRunner(RunnerOptions{
				Store:         store,
				TickInterval:  time.Second,
				MisfirePolicy: MisfireCatchUpOnce,
				Now:           func() time.Time { return t0 },
				Dispatch: func(_ context.Context, _ Job) RunOutcome {
					close(started)
					<-release
					return RunOutcome{SessionID: "old-session"}
				},
				OnError: func(_ Job, _ error) {
					onErrCount.Add(1)
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runner.tick(ctx)
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for jobA dispatch start")
			}

			store.Reset()
			jobB, err := store.Create(CreateJobInput{Prompt: "new", Kind: KindOneShot, At: &at})
			if err != nil {
				t.Fatal(err)
			}
			if jobB.ID == jobA.ID {
				t.Fatalf("Reset reused job ID %q", jobB.ID)
			}

			close(release)
			runner.wg.Wait()

			gotB, ok := store.Get(jobB.ID)
			if !ok {
				t.Fatalf("jobB %q missing", jobB.ID)
			}
			if gotB.RunCount != 0 || gotB.LastStatus != RunStatusNone || gotB.LastSessionID != "" || len(gotB.History) != 0 {
				t.Fatalf("jobB polluted by old in-flight run: %+v", gotB)
			}
			if onErrCount.Load() != 0 {
				t.Fatalf("expected 0 OnError calls when old in-flight job was reset, got %d", onErrCount.Load())
			}
		})
	}
}
