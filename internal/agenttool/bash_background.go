// This file implements background bash execution: a BashJobStore holding the
// commands launched with run_in_background, and the BashJob state each one
// carries. A background job is detached from the turn context (which is canceled
// when the turn ends) and runs under its own cancelable context until it exits or
// kill_bash stops it. Its combined stdout/stderr accumulates in a buffer that
// bash_output drains incrementally, mirroring Claude Code's background shells +
// BashOutput/KillShell.
package agenttool

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"
)

// BashJobStatus is the lifecycle state of a background bash job.
type BashJobStatus string

const (
	// BashRunning means the command is still executing.
	BashRunning BashJobStatus = "running"
	// BashExited means the command finished (successfully or not) or was killed.
	BashExited BashJobStatus = "exited"
)

// bashJobMaxUnreadBytes caps unread output buffered for a background job so a
// noisy daemon whose output is never drained cannot exhaust memory.
const bashJobMaxUnreadBytes = 256 * 1024

// BashJob is a single background command: its identity, bounded unread output,
// and terminal status. All fields are guarded by mu so the running command's
// writer, bash_output reads, and kill_bash can touch it concurrently.
type BashJob struct {
	// ID is the stable handle (e.g. "bash_1") bash_output/kill_bash address.
	ID string
	// Command is the shell command line, kept for listing/display.
	Command string
	// StartedAt is when the command was launched.
	StartedAt time.Time

	mu       sync.Mutex
	buf      bytes.Buffer
	dropped  int64
	status   BashJobStatus
	exitCode int
	errMsg   string
	finished time.Time
	cancel   context.CancelFunc
	done     chan struct{}
}

// jobWriter adapts a BashJob to io.Writer so it can be a command's Stdout/Stderr;
// each write appends to the job's bounded unread buffer under its lock.
type jobWriter struct{ job *BashJob }

func (w jobWriter) Write(p []byte) (int, error) {
	w.job.mu.Lock()
	if len(p) >= bashJobMaxUnreadBytes {
		w.job.dropped += int64(w.job.buf.Len()) + int64(len(p)-bashJobMaxUnreadBytes)
		w.job.buf.Reset()
		w.job.buf.Write(p[len(p)-bashJobMaxUnreadBytes:])
	} else {
		w.job.buf.Write(p)
		if overflow := w.job.buf.Len() - bashJobMaxUnreadBytes; overflow > 0 {
			w.job.dropped += int64(overflow)
			w.job.buf.Next(overflow)
		}
	}
	w.job.mu.Unlock()
	return len(p), nil
}

// writer returns an io.Writer that appends to the job's output buffer.
func (j *BashJob) writer() jobWriter { return jobWriter{job: j} }

// finish records the command's terminal state from the error returned by
// cmd.Wait (nil = success). It is called exactly once per registered job.
func (j *BashJob) finish(exitCode int, errMsg string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.status = BashExited
	j.exitCode = exitCode
	j.errMsg = errMsg
	j.finished = time.Now()
	close(j.done)
}

// kill cancels the job's context (terminating the process) and marks it exited if
// it was still running. It reports whether the job was running when called.
func (j *BashJob) kill() bool {
	j.mu.Lock()
	running := j.status == BashRunning
	j.mu.Unlock()
	if j.cancel != nil {
		j.cancel()
	}
	return running
}

// Done returns a channel closed once the background command process has been
// reaped and its terminal status recorded.
func (j *BashJob) Done() <-chan struct{} { return j.done }

// readNew returns the unread output accumulated since the last read and resets
// the buffer, so successive bash_output calls stream without unbounded growth.
// If unread output overflowed bashJobMaxUnreadBytes, a truncation header is
// prepended so the caller knows older bytes were discarded.
func (j *BashJob) readNew() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := j.buf.String()
	dropped := j.dropped
	j.buf.Reset()
	j.dropped = 0
	if dropped > 0 {
		return fmt.Sprintf("[truncated %d bytes]\n%s", dropped, out)
	}
	return out
}

// snapshot returns the job's current status fields for reporting without exposing
// the mutex-guarded internals.
func (j *BashJob) snapshot() (status BashJobStatus, exitCode int, errMsg string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.status, j.exitCode, j.errMsg
}

// BashJobStore holds a session's background bash jobs. A single store is shared by
// the bash, bash_output and kill_bash tools so a job launched by one is visible to
// the others. It is safe for concurrent use.
type BashJobStore struct {
	mu      sync.Mutex
	jobs    map[string]*BashJob
	seq     int
	closed  bool
	wg      sync.WaitGroup
	baseCtx context.Context
}

func (s *BashJobStore) trackDone() { s.wg.Done() }

// NewBashJobStore returns an empty store rooted at context.Background().
func NewBashJobStore() *BashJobStore {
	return NewBashJobStoreWithContext(context.Background())
}

// NewBashJobStoreWithContext returns a store whose background jobs derive from
// base (so cancelling a workspace context cancels its background jobs too).
func NewBashJobStoreWithContext(base context.Context) *BashJobStore {
	if base == nil {
		base = context.Background()
	}
	return &BashJobStore{jobs: map[string]*BashJob{}, baseCtx: base}
}

// SetBaseContext updates the parent context for subsequently started jobs.
// Used when resetting an isolated candidate workspace in place.
func (s *BashJobStore) SetBaseContext(base context.Context) {
	if base == nil {
		base = context.Background()
	}
	s.mu.Lock()
	s.baseCtx = base
	s.mu.Unlock()
}

func (s *BashJobStore) baseContext() context.Context {
	if s == nil {
		return context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.baseCtx != nil {
		return s.baseCtx
	}
	return context.Background()
}

// KillAndWait cancels every running job and blocks until each job's process has
// been reaped (or ctx expires). It does not close the store to future jobs, so
// it can be used to reset a candidate workspace in place.
func (s *BashJobStore) KillAndWait(ctx context.Context) int {
	if s == nil {
		return 0
	}
	jobs := s.List()
	killed := 0
	for _, j := range jobs {
		if j.kill() {
			killed++
		}
	}
	for _, j := range jobs {
		select {
		case <-j.done:
		case <-ctx.Done():
			return killed
		}
	}
	return killed
}

// CloseAndWait closes the store against new jobs and waits like KillAndWait.
func (s *BashJobStore) CloseAndWait(ctx context.Context) int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return s.KillAndWait(ctx)
}

// create registers a new running job for command with its cancel func, assigning
// a readable sequential id and incrementing the wait group atomically under mu.
// Returns (nil, false) once KillAll has closed the store.
func (s *BashJobStore) create(command string, cancel context.CancelFunc) (*BashJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, false
	}
	s.seq++
	job := &BashJob{
		ID:        fmt.Sprintf("bash_%d", s.seq),
		Command:   command,
		StartedAt: time.Now(),
		status:    BashRunning,
		cancel:    cancel,
		done:      make(chan struct{}),
	}
	s.jobs[job.ID] = job
	s.wg.Add(1)
	return job, true
}

// Get returns the job with the given id, or (nil, false).
func (s *BashJobStore) Get(id string) (*BashJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	return j, ok
}

// List returns the jobs in creation order.
func (s *BashJobStore) List() []*BashJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*BashJob, 0, len(s.jobs))
	for i := 1; i <= s.seq; i++ {
		if j, ok := s.jobs[fmt.Sprintf("bash_%d", i)]; ok {
			out = append(out, j)
		}
	}
	return out
}

// KillAll closes the store against new jobs, cancels every still-running job,
// and waits for tracked background command goroutines to finish. It is safe to
// call concurrently with startBackground and multiple times.
func (s *BashJobStore) KillAll() {
	s.mu.Lock()
	s.closed = true
	jobs := make([]*BashJob, 0, len(s.jobs))
	for i := 1; i <= s.seq; i++ {
		if j, ok := s.jobs[fmt.Sprintf("bash_%d", i)]; ok {
			jobs = append(jobs, j)
		}
	}
	s.mu.Unlock()
	for _, j := range jobs {
		j.kill()
	}
	s.wg.Wait()
}
