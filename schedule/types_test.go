package schedule

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestJobJSONRoundTrip_IntervalSeconds(t *testing.T) {
	now := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	j := Job{
		ID:              "sched-1",
		Name:            "heartbeat",
		Prompt:          "ping",
		Kind:            KindInterval,
		IntervalSeconds: 300,
		Enabled:         true,
		WorkingDir:      "/tmp/work",
		Model:           "gpt-5",
		Metadata:        map[string]string{"owner": "ui"},
		CreatedAt:       now,
		UpdatedAt:       now,
		NextFireAt:      now.Add(5 * time.Minute),
	}

	raw, err := json.Marshal(j)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, `"intervalSeconds":300`) {
		t.Fatalf("expected intervalSeconds as seconds (300), got %s", text)
	}
	if strings.Contains(text, "300000000000") {
		t.Fatalf("intervalSeconds must never serialize as nanoseconds: %s", text)
	}

	var decoded Job
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if decoded.IntervalSeconds != 300 || decoded.IntervalDuration() != 5*time.Minute {
		t.Fatalf("decoded interval = (%d, %s), want (300, 5m0s)", decoded.IntervalSeconds, decoded.IntervalDuration())
	}
}

func TestJobStatusAndNextFire(t *testing.T) {
	now := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)

	disabled := Job{Kind: KindInterval, Enabled: false, NextFireAt: now.Add(-time.Hour)}
	if got := disabled.Status(now); got != StatusDisabled {
		t.Fatalf("disabled status = %q, want %q", got, StatusDisabled)
	}

	running := Job{Kind: KindInterval, Enabled: true, LastStatus: RunStatusRunning}
	if got := running.Status(now); got != StatusRunning {
		t.Fatalf("running status = %q, want %q", got, StatusRunning)
	}

	delivered := Job{Kind: KindOneShot, Enabled: true, Delivered: true, At: now.Add(-time.Hour)}
	if got := delivered.Status(now); got != StatusDelivered {
		t.Fatalf("delivered status = %q, want %q", got, StatusDelivered)
	}
	if next, err := delivered.NextFire(now); err != nil || !next.IsZero() {
		t.Fatalf("delivered NextFire = (%v, %v), want (zero, nil)", next, err)
	}

	overdue := Job{Kind: KindOneShot, Enabled: true, At: now.Add(-time.Minute)}
	if got := overdue.Status(now); got != StatusOverdue {
		t.Fatalf("overdue status = %q, want %q", got, StatusOverdue)
	}

	scheduled := Job{Kind: KindInterval, Enabled: true, IntervalSeconds: 300, NextFireAt: now.Add(time.Minute)}
	if got := scheduled.Status(now); got != StatusScheduled {
		t.Fatalf("scheduled status = %q, want %q", got, StatusScheduled)
	}
	next, err := scheduled.NextFire(now)
	if err != nil || !next.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("interval NextFire = (%v, %v), want %v", next, err, now.Add(5*time.Minute))
	}

	cronJob := Job{Kind: KindCron, Enabled: true, Cron: "0 9 * * *", TimeZone: "UTC"}
	next, err = cronJob.NextFire(now)
	if err != nil || !next.Equal(time.Date(2026, 9, 13, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("cron NextFire = (%v, %v)", next, err)
	}
}

func TestJobIntervalDurationAndNextFireBounds(t *testing.T) {
	now := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)

	minJob := Job{Kind: KindInterval, IntervalSeconds: MinIntervalSeconds}
	if minJob.IntervalDuration() != time.Duration(MinIntervalSeconds)*time.Second {
		t.Fatalf("min duration = %s", minJob.IntervalDuration())
	}
	if _, err := minJob.NextFire(now); err != nil {
		t.Fatalf("min NextFire: %v", err)
	}

	maxJob := Job{Kind: KindInterval, IntervalSeconds: MaxIntervalSeconds}
	if maxJob.IntervalDuration() != time.Duration(MaxIntervalSeconds)*time.Second {
		t.Fatalf("max duration = %s", maxJob.IntervalDuration())
	}
	if next, err := maxJob.NextFire(now); err != nil || !next.After(now) {
		t.Fatalf("max NextFire = (%v, %v), want after %v", next, err, now)
	}

	for _, invalid := range []int64{MaxIntervalSeconds + 1, math.MaxInt64} {
		over := Job{Kind: KindInterval, IntervalSeconds: invalid}
		if d := over.IntervalDuration(); d != time.Duration(math.MaxInt64) {
			t.Fatalf("overflow (%d) IntervalDuration = %v, want math.MaxInt64", invalid, d)
		}
		if _, err := over.NextFire(now); err == nil {
			t.Fatalf("overflow (%d) NextFire should return error", invalid)
		}
	}
}
