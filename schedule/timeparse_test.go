package schedule

import (
	"strings"
	"testing"
	"time"
)

func TestParseRFC3339(t *testing.T) {
	got, err := ParseRFC3339("2026-09-12T20:00:00+08:00")
	if err != nil {
		t.Fatalf("ParseRFC3339: %v", err)
	}
	want := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	if !got.Equal(want) || got.Location() != time.UTC {
		t.Fatalf("got %s (%v), want %s (UTC)", got, got.Location(), want)
	}
	if _, err := ParseRFC3339("2026-09-12T20:00:00"); err == nil || !strings.Contains(err.Error(), "RFC 3339") {
		t.Fatalf("expected RFC 3339 error, got %v", err)
	}
}

func TestParseTargetTime(t *testing.T) {
	// IANA zone normal conversion.
	got, err := ParseTargetTime("2026-09-12", "20:00:00", "Asia/Shanghai")
	if err != nil {
		t.Fatalf("ParseTargetTime: %v", err)
	}
	if want := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("got %s, want %s", got, want)
	}

	// Reject "Local" (case-insensitive).
	if _, err := ParseTargetTime("2026-09-12", "12:00:00", "local"); err == nil || !strings.Contains(err.Error(), "IANA") {
		t.Fatalf("expected IANA error for Local, got %v", err)
	}

	// Reject DST spring-forward gap.
	if _, err := ParseTargetTime("2026-03-08", "02:30:00", "America/New_York"); err == nil || !strings.Contains(err.Error(), "DST gap") {
		t.Fatalf("expected DST gap error, got %v", err)
	}

	// Fall-back overlap resolves to first instant (EDT = UTC-4 -> 05:30Z).
	overlap, err := ParseTargetTime("2026-11-01", "01:30:00", "America/New_York")
	if err != nil {
		t.Fatalf("overlap ParseTargetTime: %v", err)
	}
	if want := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC); !overlap.Equal(want) {
		t.Fatalf("overlap = %s, want %s", overlap, want)
	}
}
