package schedule

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const fileStoreSchemaVersion = 1

// ErrJobNotFound is returned when an operation targets a job ID that does not
// exist (for example after Delete or Reset).
var ErrJobNotFound = errors.New("schedule: job not found")

// CreateJobInput holds the parameters for Store.Create.
type CreateJobInput struct {
	Name            string
	Prompt          string
	Kind            Kind
	At              *time.Time
	IntervalSeconds int64
	Cron            string
	TimeZone        string
	Enabled         *bool // nil defaults to true
	WorkingDir      string
	Model           string
	Metadata        map[string]string
}

// Store persists and queries scheduled jobs safely for concurrent callers.
type Store interface {
	Create(in CreateJobInput) (*Job, error)
	Update(id string, fn func(*Job) error) (*Job, error)
	Get(id string) (Job, bool)
	Delete(id string) bool
	List() []Job
	SetEnabled(id string, enabled bool) (*Job, error)
	RecordRun(id string, rec RunRecord) error
	// DrainDue atomically claims all enabled jobs due at now and advances their
	// schedule. When skipMisfires is true, jobs overdue beyond the grace window
	// are skipped instead of firing immediately in a burst.
	DrainDue(now time.Time, skipMisfires bool) []Job
	Reset()
}

// coreState holds the lock-protected store state shared by MemoryStore and
// FileStore.
type coreState struct {
	mu           sync.Mutex
	nextID       int
	jobs         []*Job
	now          func() time.Time
	misfireGrace time.Duration
	onMutate     func() error
}

func (c *coreState) clock() time.Time {
	if c.now != nil {
		return c.now().UTC()
	}
	return time.Now().UTC()
}

func (c *coreState) grace() time.Duration {
	if c.misfireGrace > 0 {
		return c.misfireGrace
	}
	return DefaultMisfireGrace
}

func (c *coreState) setMinMisfireGrace(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.misfireGrace <= 0 && d > DefaultMisfireGrace {
		c.misfireGrace = d
	}
}

func validateAndNormalizeJob(j *Job, now time.Time, isCreate bool) error {
	if strings.TrimSpace(j.Prompt) == "" {
		return fmt.Errorf("prompt must be non-empty")
	}
	switch j.Kind {
	case KindOneShot:
		if j.At.IsZero() {
			return fmt.Errorf("oneshot job requires at timestamp")
		}
		j.At = j.At.UTC()
		j.IntervalSeconds = 0
		j.Cron = ""
		j.TimeZone = ""
		if !j.Delivered {
			j.NextFireAt = j.At
		} else {
			j.NextFireAt = time.Time{}
		}
	case KindInterval:
		if j.IntervalSeconds < MinIntervalSeconds {
			return fmt.Errorf("intervalSeconds must be >= %d", MinIntervalSeconds)
		}
		if j.IntervalSeconds > MaxIntervalSeconds {
			return fmt.Errorf("intervalSeconds must be <= %d", MaxIntervalSeconds)
		}
		j.At = time.Time{}
		j.Cron = ""
		j.TimeZone = ""
		if isCreate || j.NextFireAt.IsZero() {
			j.NextFireAt = now.Add(j.IntervalDuration()).UTC()
		}
	case KindCron:
		if strings.TrimSpace(j.Cron) == "" {
			return fmt.Errorf("cron job requires cron expression")
		}
		expr, err := ParseCron(j.Cron, j.TimeZone)
		if err != nil {
			return err
		}
		j.Cron = expr.String()
		j.TimeZone = expr.TimeZone()
		j.At = time.Time{}
		j.IntervalSeconds = 0
		if isCreate || j.NextFireAt.IsZero() {
			next := expr.Next(now)
			if next.IsZero() {
				return fmt.Errorf("cron expression %q has no upcoming fire instant", j.Cron)
			}
			j.NextFireAt = next.UTC()
		}
	default:
		return fmt.Errorf("invalid job kind %q", j.Kind)
	}
	return nil
}

func (c *coreState) create(in CreateJobInput) (*Job, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.clock()
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	j := &Job{
		Name:            strings.TrimSpace(in.Name),
		Prompt:          in.Prompt,
		Kind:            in.Kind,
		IntervalSeconds: in.IntervalSeconds,
		Cron:            in.Cron,
		TimeZone:        in.TimeZone,
		Enabled:         enabled,
		WorkingDir:      strings.TrimSpace(in.WorkingDir),
		Model:           strings.TrimSpace(in.Model),
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if in.At != nil {
		j.At = in.At.UTC()
	}
	if in.Metadata != nil {
		j.Metadata = make(map[string]string, len(in.Metadata))
		for k, v := range in.Metadata {
			j.Metadata[k] = v
		}
	}
	if err := validateAndNormalizeJob(j, now, true); err != nil {
		return nil, err
	}

	prevNextID := c.nextID
	c.nextID++
	j.ID = fmt.Sprintf("sched-%d", c.nextID)
	c.jobs = append(c.jobs, j)
	if c.onMutate != nil {
		if err := c.onMutate(); err != nil {
			c.jobs = c.jobs[:len(c.jobs)-1]
			c.nextID = prevNextID
			return nil, err
		}
	}
	cp := cloneJob(*j)
	return &cp, nil
}

func (c *coreState) update(id string, fn func(*Job) error) (*Job, error) {
	if fn == nil {
		return nil, fmt.Errorf("update function must not be nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	idx := c.findIndexLocked(id)
	if idx < 0 {
		return nil, fmt.Errorf("unknown job id %q: %w", id, ErrJobNotFound)
	}
	prev := cloneJob(*c.jobs[idx])
	cand := cloneJob(*c.jobs[idx])
	if err := fn(&cand); err != nil {
		return nil, err
	}
	cand.ID = prev.ID
	cand.CreatedAt = prev.CreatedAt
	now := c.clock()
	recompute := cand.Kind != prev.Kind ||
		!cand.At.Equal(prev.At) ||
		cand.IntervalSeconds != prev.IntervalSeconds ||
		cand.Cron != prev.Cron ||
		cand.TimeZone != prev.TimeZone
	if err := validateAndNormalizeJob(&cand, now, recompute); err != nil {
		return nil, err
	}
	cand.UpdatedAt = now
	c.jobs[idx] = &cand
	if c.onMutate != nil {
		if err := c.onMutate(); err != nil {
			c.jobs[idx] = &prev
			return nil, err
		}
	}
	out := cloneJob(cand)
	return &out, nil
}

func (c *coreState) get(id string) (Job, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	idx := c.findIndexLocked(id)
	if idx < 0 {
		return Job{}, false
	}
	return cloneJob(*c.jobs[idx]), true
}

func (c *coreState) delete(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	idx := c.findIndexLocked(id)
	if idx < 0 {
		return false
	}
	prev := c.jobs[idx]
	c.jobs = append(c.jobs[:idx], c.jobs[idx+1:]...)
	if c.onMutate != nil {
		if err := c.onMutate(); err != nil {
			// Restore deleted entry if persistence fails.
			c.jobs = append(c.jobs[:idx], append([]*Job{prev}, c.jobs[idx:]...)...)
			return false
		}
	}
	return true
}

func (c *coreState) list() []Job {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Job, len(c.jobs))
	for i, j := range c.jobs {
		out[i] = cloneJob(*j)
	}
	return out
}

func (c *coreState) setEnabled(id string, enabled bool) (*Job, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	idx := c.findIndexLocked(id)
	if idx < 0 {
		return nil, fmt.Errorf("unknown job id %q: %w", id, ErrJobNotFound)
	}
	prev := cloneJob(*c.jobs[idx])
	j := c.jobs[idx]
	now := c.clock()
	j.Enabled = enabled
	j.UpdatedAt = now
	if enabled && (j.Kind == KindInterval || j.Kind == KindCron) {
		if j.NextFireAt.IsZero() || !j.NextFireAt.After(now) {
			if next, err := j.NextFire(now); err == nil {
				j.NextFireAt = next
			}
		}
	}
	if c.onMutate != nil {
		if err := c.onMutate(); err != nil {
			*j = prev
			return nil, err
		}
	}
	out := cloneJob(*j)
	return &out, nil
}

func (c *coreState) recordRun(id string, rec RunRecord) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	idx := c.findIndexLocked(id)
	if idx < 0 {
		return fmt.Errorf("unknown job id %q: %w", id, ErrJobNotFound)
	}
	prev := cloneJob(*c.jobs[idx])
	j := c.jobs[idx]
	now := c.clock()
	if rec.StartedAt.IsZero() {
		rec.StartedAt = now
	} else {
		rec.StartedAt = rec.StartedAt.UTC()
	}
	if !rec.FinishedAt.IsZero() {
		rec.FinishedAt = rec.FinishedAt.UTC()
	}

	switch rec.Status {
	case RunStatusRunning:
		j.History = append(j.History, rec)
		j.LastStatus = RunStatusRunning
	case RunStatusSucceeded, RunStatusFailed:
		updated := false
		for i := len(j.History) - 1; i >= 0; i-- {
			h := &j.History[i]
			if h.Status == RunStatusRunning && (h.StartedAt.Equal(rec.StartedAt) || rec.StartedAt.Equal(now)) {
				*h = rec
				updated = true
				break
			}
		}
		if !updated {
			j.History = append(j.History, rec)
		}
		j.LastStatus = rec.Status
		j.LastError = rec.Error
		if rec.SessionID != "" {
			j.LastSessionID = rec.SessionID
		}
		j.RunCount++
	default:
		j.History = append(j.History, rec)
		if rec.SessionID != "" {
			j.LastSessionID = rec.SessionID
		}
	}
	if len(j.History) > MaxHistoryEntries {
		j.History = append([]RunRecord(nil), j.History[len(j.History)-MaxHistoryEntries:]...)
	}
	j.UpdatedAt = now
	if c.onMutate != nil {
		if err := c.onMutate(); err != nil {
			*j = prev
			return err
		}
	}
	return nil
}

func (c *coreState) drainDue(now time.Time, skipMisfires bool) []Job {
	c.mu.Lock()
	defer c.mu.Unlock()

	now = now.UTC()
	grace := c.grace()
	var due []Job
	dirty := false
	backups := make(map[int]Job)

	backup := func(i int) {
		if _, ok := backups[i]; !ok {
			backups[i] = cloneJob(*c.jobs[i])
		}
	}

	for i, j := range c.jobs {
		if !j.Enabled {
			continue
		}
		switch j.Kind {
		case KindOneShot:
			if j.Delivered || j.At.IsZero() || j.At.After(now) {
				continue
			}
			backup(i)
			dirty = true
			j.Delivered = true
			j.NextFireAt = time.Time{}
			j.UpdatedAt = now
			if skipMisfires && now.Sub(j.At) >= grace {
				continue
			}
			j.LastFired = now
			due = append(due, cloneJob(*j))

		case KindInterval:
			dueAt := j.NextFireAt
			if dueAt.IsZero() {
				base := j.LastFired
				if base.IsZero() {
					base = j.CreatedAt
				}
				dueAt = base.Add(j.IntervalDuration())
			}
			if dueAt.After(now) {
				continue
			}
			backup(i)
			dirty = true
			j.NextFireAt = now.Add(j.IntervalDuration()).UTC()
			j.UpdatedAt = now
			if skipMisfires && now.Sub(dueAt) >= grace {
				continue
			}
			j.LastFired = now
			due = append(due, cloneJob(*j))

		case KindCron:
			expr, err := ParseCron(j.Cron, j.TimeZone)
			if err != nil {
				continue
			}
			dueAt := j.NextFireAt
			if dueAt.IsZero() {
				dueAt = expr.Next(j.CreatedAt)
			}
			if dueAt.IsZero() || dueAt.After(now) {
				continue
			}
			backup(i)
			dirty = true
			j.NextFireAt = expr.Next(now)
			j.UpdatedAt = now
			if skipMisfires && now.Sub(dueAt) >= grace {
				continue
			}
			j.LastFired = now
			due = append(due, cloneJob(*j))
		}
	}

	if dirty && c.onMutate != nil {
		if err := c.onMutate(); err != nil {
			for i, prev := range backups {
				*c.jobs[i] = prev
			}
			return nil
		}
	}
	return due
}

func (c *coreState) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	prevJobs := c.jobs
	c.jobs = nil
	if c.onMutate != nil {
		if err := c.onMutate(); err != nil {
			c.jobs = prevJobs
		}
	}
}

func parseSchedID(id string) (int, bool) {
	rest, ok := strings.CutPrefix(id, "sched-")
	if !ok || rest == "" {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func (c *coreState) findIndexLocked(id string) int {
	for i, j := range c.jobs {
		if j.ID == id {
			return i
		}
	}
	return -1
}

// MemoryStore is an in-memory, concurrency-safe Store implementation.
type MemoryStore struct {
	// Now is the clock consulted for creation, update, and drain operations.
	// Nil falls back to time.Now.
	Now func() time.Time
	// MisfireGrace overrides DefaultMisfireGrace when > 0.
	MisfireGrace time.Duration

	core coreState
}

// NewMemoryStore constructs an empty MemoryStore using the wall clock.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{Now: time.Now}
}

func (s *MemoryStore) syncConfig() {
	s.core.mu.Lock()
	s.core.now = s.Now
	if s.MisfireGrace > 0 {
		s.core.misfireGrace = s.MisfireGrace
	}
	s.core.mu.Unlock()
}

func (s *MemoryStore) Create(in CreateJobInput) (*Job, error) {
	s.syncConfig()
	return s.core.create(in)
}

func (s *MemoryStore) Update(id string, fn func(*Job) error) (*Job, error) {
	s.syncConfig()
	return s.core.update(id, fn)
}

func (s *MemoryStore) Get(id string) (Job, bool) {
	return s.core.get(id)
}

func (s *MemoryStore) Delete(id string) bool {
	return s.core.delete(id)
}

func (s *MemoryStore) List() []Job {
	return s.core.list()
}

func (s *MemoryStore) SetEnabled(id string, enabled bool) (*Job, error) {
	s.syncConfig()
	return s.core.setEnabled(id, enabled)
}

func (s *MemoryStore) RecordRun(id string, rec RunRecord) error {
	s.syncConfig()
	return s.core.recordRun(id, rec)
}

func (s *MemoryStore) DrainDue(now time.Time, skipMisfires bool) []Job {
	s.syncConfig()
	return s.core.drainDue(now, skipMisfires)
}

func (s *MemoryStore) Reset() {
	if s == nil {
		return
	}
	s.core.reset()
}

type fileStoreDisk struct {
	Version int    `json:"version"`
	NextID  int    `json:"nextId"`
	Jobs    []*Job `json:"jobs"`
}

// FileStore is a concurrency-safe Store persisted atomically as schema-v1 JSON
// with mode 0o600.
type FileStore struct {
	// Now is the clock consulted for creation, update, and drain operations.
	// Nil falls back to time.Now.
	Now func() time.Time
	// MisfireGrace overrides DefaultMisfireGrace when > 0.
	MisfireGrace time.Duration

	path string
	core coreState
}

// DefaultPath returns $SPARROW_HOME/schedules.json (or
// ~/.sparrow/schedules.json when SPARROW_HOME is unset). Returns "" if the home
// directory cannot be resolved.
func DefaultPath() string {
	if dir := strings.TrimSpace(os.Getenv("SPARROW_HOME")); dir != "" {
		return filepath.Join(dir, "schedules.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".sparrow", "schedules.json")
}

// NewFileStore opens or initializes a schema-v1 JSON schedule store at path. A
// missing file creates an empty in-memory store persisted on first mutation.
// Corrupt JSON or an unsupported schema version returns an error.
func NewFileStore(path string) (*FileStore, error) {
	cleanPath := strings.TrimSpace(path)
	if cleanPath == "" {
		return nil, fmt.Errorf("schedule store path must not be empty")
	}
	fs := &FileStore{
		Now:  time.Now,
		path: cleanPath,
	}
	fs.core.onMutate = fs.saveLocked

	data, err := os.ReadFile(cleanPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fs, nil
		}
		return nil, fmt.Errorf("read schedule store %s: %w", cleanPath, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return fs, nil
	}
	var disk fileStoreDisk
	if err := json.Unmarshal(data, &disk); err != nil {
		return nil, fmt.Errorf("parse schedule store %s: %w", cleanPath, err)
	}
	if disk.Version != fileStoreSchemaVersion {
		return nil, fmt.Errorf("unsupported schedule store version %d (want %d)", disk.Version, fileStoreSchemaVersion)
	}
	fs.core.nextID = disk.NextID
	now := fs.core.clock()
	for i, j := range disk.Jobs {
		if j == nil {
			continue
		}
		cp := cloneJob(*j)
		if err := validateAndNormalizeJob(&cp, now, false); err != nil {
			return nil, fmt.Errorf("invalid job at index %d (%q) in schedule store %s: %w", i, cp.ID, cleanPath, err)
		}
		if n, ok := parseSchedID(cp.ID); ok && n > fs.core.nextID {
			fs.core.nextID = n
		}
		if len(cp.History) > MaxHistoryEntries {
			cp.History = append([]RunRecord(nil), cp.History[len(cp.History)-MaxHistoryEntries:]...)
		}
		fs.core.jobs = append(fs.core.jobs, &cp)
	}
	return fs, nil
}

// Path returns the backing JSON file path.
func (s *FileStore) Path() string { return s.path }

func (s *FileStore) syncConfig() {
	s.core.mu.Lock()
	s.core.now = s.Now
	if s.MisfireGrace > 0 {
		s.core.misfireGrace = s.MisfireGrace
	}
	s.core.mu.Unlock()
}

func (s *FileStore) saveLocked() error {
	disk := fileStoreDisk{
		Version: fileStoreSchemaVersion,
		NextID:  s.core.nextID,
		Jobs:    s.core.jobs,
	}
	data, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return fmt.Errorf("encode schedule store %s: %w", s.path, err)
	}
	data = append(data, '\n')
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create schedule dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".schedules-*.json")
	if err != nil {
		return fmt.Errorf("create temp schedule file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("chmod schedule file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write schedule file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close schedule file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		cleanup()
		return fmt.Errorf("rename schedule file: %w", err)
	}
	return nil
}

func (s *FileStore) Create(in CreateJobInput) (*Job, error) {
	s.syncConfig()
	return s.core.create(in)
}

func (s *FileStore) Update(id string, fn func(*Job) error) (*Job, error) {
	s.syncConfig()
	return s.core.update(id, fn)
}

func (s *FileStore) Get(id string) (Job, bool) {
	return s.core.get(id)
}

func (s *FileStore) Delete(id string) bool {
	return s.core.delete(id)
}

func (s *FileStore) List() []Job {
	return s.core.list()
}

func (s *FileStore) SetEnabled(id string, enabled bool) (*Job, error) {
	s.syncConfig()
	return s.core.setEnabled(id, enabled)
}

func (s *FileStore) RecordRun(id string, rec RunRecord) error {
	s.syncConfig()
	return s.core.recordRun(id, rec)
}

func (s *FileStore) DrainDue(now time.Time, skipMisfires bool) []Job {
	s.syncConfig()
	return s.core.drainDue(now, skipMisfires)
}

func (s *FileStore) Reset() {
	if s == nil {
		return
	}
	s.core.reset()
}
