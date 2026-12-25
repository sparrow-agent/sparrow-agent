package schedule

import (
	"fmt"
	"math"
	"time"
)

// Kind identifies how a scheduled job fires.
type Kind string

const (
	KindOneShot  Kind = "oneshot"  // fires once at absolute UTC instant At
	KindInterval Kind = "interval" // fixed-rate every IntervalSeconds (>= MinIntervalSeconds)
	KindCron     Kind = "cron"     // 5-field cron expression in IANA TimeZone (default UTC)
)

// MinIntervalSeconds is the minimum allowed interval for KindInterval jobs.
const MinIntervalSeconds int64 = 300

// MaxIntervalSeconds is the maximum allowed interval for KindInterval jobs so
// converting seconds to time.Duration never overflows int64 nanoseconds.
const MaxIntervalSeconds int64 = math.MaxInt64 / int64(time.Second)

// DefaultMisfireGrace is the grace window within which a slightly late tick
// still fires normally instead of being treated as a downtime misfire.
const DefaultMisfireGrace = time.Minute

// MaxHistoryEntries bounds the number of RunRecord entries retained per Job.
const MaxHistoryEntries = 20

// Status classifies a job's current lifecycle state.
type Status string

const (
	StatusScheduled Status = "scheduled"
	StatusOverdue   Status = "overdue"
	StatusDelivered Status = "delivered"
	StatusDisabled  Status = "disabled"
	StatusRunning   Status = "running"
)

// RunStatus records the outcome of one execution attempt.
type RunStatus string

const (
	RunStatusNone      RunStatus = ""
	RunStatusRunning   RunStatus = "running"
	RunStatusSucceeded RunStatus = "succeeded"
	RunStatusFailed    RunStatus = "failed"
)

// RunRecord captures one historical execution entry (bounded per job).
type RunRecord struct {
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt,omitempty"`
	Status     RunStatus `json:"status"`
	SessionID  string    `json:"sessionId,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// Job is one scheduled task. One of At / IntervalSeconds / Cron is required per
// Kind. IntervalSeconds is an explicit int64 in SECONDS (never time.Duration),
// avoiding Go's nanosecond JSON serialization bug.
type Job struct {
	ID              string    `json:"id"`
	Name            string    `json:"name,omitempty"`
	Prompt          string    `json:"prompt"`
	Kind            Kind      `json:"kind"`
	At              time.Time `json:"at,omitempty"`              // UTC; KindOneShot
	IntervalSeconds int64     `json:"intervalSeconds,omitempty"` // >= 300; KindInterval
	Cron            string    `json:"cron,omitempty"`            // 5-field expr; KindCron
	TimeZone        string    `json:"timeZone,omitempty"`        // IANA zone or "UTC" (KindCron)
	Enabled         bool      `json:"enabled"`

	// Optional execution context (consumed by desktop/daemon hosts).
	WorkingDir string            `json:"workingDir,omitempty"`
	Model      string            `json:"model,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`

	// Lifecycle and observability.
	CreatedAt     time.Time   `json:"createdAt"`
	UpdatedAt     time.Time   `json:"updatedAt"`
	LastFired     time.Time   `json:"lastFired,omitempty"`
	NextFireAt    time.Time   `json:"nextFireAt,omitempty"`
	Delivered     bool        `json:"delivered,omitempty"` // KindOneShot
	LastStatus    RunStatus   `json:"lastStatus,omitempty"`
	LastError     string      `json:"lastError,omitempty"`
	LastSessionID string      `json:"lastSessionId,omitempty"`
	RunCount      int         `json:"runCount,omitempty"`
	History       []RunRecord `json:"history,omitempty"`
}

// IntervalDuration returns IntervalSeconds as a time.Duration, clamped to
// math.MaxInt64 when IntervalSeconds exceeds MaxIntervalSeconds.
func (j Job) IntervalDuration() time.Duration {
	if j.IntervalSeconds <= 0 {
		return 0
	}
	if j.IntervalSeconds > MaxIntervalSeconds {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(j.IntervalSeconds) * time.Second
}

// Status computes the job's current lifecycle state at now.
func (j Job) Status(now time.Time) Status {
	switch {
	case !j.Enabled:
		return StatusDisabled
	case j.LastStatus == RunStatusRunning:
		return StatusRunning
	case j.Kind == KindOneShot && j.Delivered:
		return StatusDelivered
	}
	next := j.NextFireAt
	if next.IsZero() && j.Kind == KindOneShot {
		next = j.At
	}
	if !next.IsZero() && !next.After(now) {
		return StatusOverdue
	}
	return StatusScheduled
}

// NextFire computes the next UTC fire instant strictly after after (or At for
// an undelivered one-shot job). A delivered one-shot returns the zero time.
func (j Job) NextFire(after time.Time) (time.Time, error) {
	switch j.Kind {
	case KindOneShot:
		if j.Delivered {
			return time.Time{}, nil
		}
		if j.At.IsZero() {
			return time.Time{}, fmt.Errorf("oneshot job requires non-zero at timestamp")
		}
		return j.At.UTC(), nil
	case KindInterval:
		if j.IntervalSeconds < MinIntervalSeconds {
			return time.Time{}, fmt.Errorf("intervalSeconds must be >= %d", MinIntervalSeconds)
		}
		if j.IntervalSeconds > MaxIntervalSeconds {
			return time.Time{}, fmt.Errorf("intervalSeconds must be <= %d", MaxIntervalSeconds)
		}
		base := after.UTC()
		if base.IsZero() {
			if !j.LastFired.IsZero() {
				base = j.LastFired.UTC()
			} else {
				base = j.CreatedAt.UTC()
			}
		}
		return base.Add(j.IntervalDuration()).UTC(), nil
	case KindCron:
		expr, err := ParseCron(j.Cron, j.TimeZone)
		if err != nil {
			return time.Time{}, err
		}
		next := expr.Next(after)
		if next.IsZero() {
			return time.Time{}, fmt.Errorf("cron expression %q has no upcoming fire instant", j.Cron)
		}
		return next.UTC(), nil
	default:
		return time.Time{}, fmt.Errorf("invalid job kind %q", j.Kind)
	}
}

func cloneJob(j Job) Job {
	out := j
	if j.Metadata != nil {
		out.Metadata = make(map[string]string, len(j.Metadata))
		for k, v := range j.Metadata {
			out.Metadata[k] = v
		}
	}
	if j.History != nil {
		out.History = make([]RunRecord, len(j.History))
		copy(out.History, j.History)
	}
	return out
}
