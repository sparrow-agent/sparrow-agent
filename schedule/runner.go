package schedule

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// DefaultTickInterval is the default polling interval for Runner.
const DefaultTickInterval = 15 * time.Second

// OverlapPolicy controls what happens when a job is already running at its next
// tick.
type OverlapPolicy string

const (
	// OverlapSkip skips the new trigger until the in-flight run finishes.
	OverlapSkip OverlapPolicy = "skip"
)

// MisfirePolicy controls recovery after process downtime.
type MisfirePolicy string

const (
	// MisfireSkip skips overdue jobs beyond the grace window and advances
	// repeating/cron jobs to the next future slot.
	MisfireSkip MisfirePolicy = "skip"
	// MisfireCatchUpOnce runs each overdue job once and advances repeating/cron
	// jobs to the next future slot without bursting.
	MisfireCatchUpOnce MisfirePolicy = "catchup_once"
)

// RunOutcome reports the result of one dispatched job execution.
type RunOutcome struct {
	SessionID string
	Err       error
}

// DispatchFunc executes one due job.
type DispatchFunc func(ctx context.Context, job Job) RunOutcome

// RunnerOptions configures a Runner.
type RunnerOptions struct {
	Store         Store
	Dispatch      DispatchFunc
	TickInterval  time.Duration // defaults to DefaultTickInterval (15s) when <= 0
	OverlapPolicy OverlapPolicy // defaults to OverlapSkip
	MisfirePolicy MisfirePolicy // defaults to MisfireSkip
	Now           func() time.Time
	OnError       func(Job, error)
}

// Runner polls a Store for due jobs, prevents overlapping executions, applies
// misfire recovery, and records run outcomes automatically.
type Runner struct {
	store         Store
	dispatch      DispatchFunc
	tickInterval  time.Duration
	overlapPolicy OverlapPolicy
	misfirePolicy MisfirePolicy
	now           func() time.Time
	onError       func(Job, error)

	mu       sync.Mutex
	inFlight map[string]struct{}
	wg       sync.WaitGroup
}

// NewRunner validates opts and constructs a Runner.
func NewRunner(opts RunnerOptions) (*Runner, error) {
	if opts.Store == nil {
		return nil, fmt.Errorf("runner requires a non-nil Store")
	}
	if opts.Dispatch == nil {
		return nil, fmt.Errorf("runner requires a non-nil Dispatch callback")
	}
	tick := opts.TickInterval
	if tick <= 0 {
		tick = DefaultTickInterval
	}
	overlap := opts.OverlapPolicy
	if overlap == "" {
		overlap = OverlapSkip
	}
	if overlap != OverlapSkip {
		return nil, fmt.Errorf("unsupported overlap policy %q", overlap)
	}
	misfire := opts.MisfirePolicy
	if misfire == "" {
		misfire = MisfireSkip
	}
	if misfire != MisfireSkip && misfire != MisfireCatchUpOnce {
		return nil, fmt.Errorf("unsupported misfire policy %q", misfire)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	// Ensure store grace window covers at least 2*TickInterval when unset so
	// normal polling jitter never gets misclassified as a downtime misfire.
	if grace := 2 * tick; grace > DefaultMisfireGrace {
		switch st := opts.Store.(type) {
		case *MemoryStore:
			st.core.setMinMisfireGrace(grace)
		case *FileStore:
			st.core.setMinMisfireGrace(grace)
		}
	}

	return &Runner{
		store:         opts.Store,
		dispatch:      opts.Dispatch,
		tickInterval:  tick,
		overlapPolicy: overlap,
		misfirePolicy: misfire,
		now:           nowFn,
		onError:       opts.OnError,
		inFlight:      make(map[string]struct{}),
	}, nil
}

// Run polls Store immediately and then every TickInterval until ctx is
// canceled. Before returning nil on clean cancellation, Run waits for all
// in-flight dispatches to complete.
func (r *Runner) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ticker := time.NewTicker(r.tickInterval)
	defer ticker.Stop()

	r.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			r.wg.Wait()
			return nil
		case <-ticker.C:
			r.tick(ctx)
		}
	}
}

func (r *Runner) tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	now := r.now().UTC()
	skipMisfires := r.misfirePolicy == MisfireSkip
	due := r.store.DrainDue(now, skipMisfires)
	for _, job := range due {
		r.launch(ctx, job, now)
	}
}

func (r *Runner) launch(ctx context.Context, job Job, startedAt time.Time) {
	r.mu.Lock()
	if _, running := r.inFlight[job.ID]; running {
		r.mu.Unlock()
		return
	}
	r.inFlight[job.ID] = struct{}{}
	r.mu.Unlock()

	if err := r.store.RecordRun(job.ID, RunRecord{
		StartedAt: startedAt,
		Status:    RunStatusRunning,
	}); err != nil && !errors.Is(err, ErrJobNotFound) && r.onError != nil {
		r.onError(job, err)
	}

	r.wg.Add(1)
	go func(j Job, start time.Time) {
		defer r.wg.Done()
		defer func() {
			r.mu.Lock()
			delete(r.inFlight, j.ID)
			r.mu.Unlock()
		}()

		outcome := r.dispatch(ctx, j)
		finishedAt := r.now().UTC()
		rec := RunRecord{
			StartedAt:  start,
			FinishedAt: finishedAt,
			Status:     RunStatusSucceeded,
			SessionID:  outcome.SessionID,
		}
		if outcome.Err != nil {
			rec.Status = RunStatusFailed
			rec.Error = outcome.Err.Error()
		}
		if err := r.store.RecordRun(j.ID, rec); err != nil && !errors.Is(err, ErrJobNotFound) && r.onError != nil {
			r.onError(j, err)
		}
		if outcome.Err != nil && r.onError != nil {
			r.onError(j, outcome.Err)
		}
	}(job, startedAt)
}
