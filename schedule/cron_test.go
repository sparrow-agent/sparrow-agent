package schedule

import (
	"testing"
	"time"
)

func TestParseCron_SyntaxAndValidation(t *testing.T) {
	valid := []struct {
		expr string
		tz   string
	}{
		{"* * * * *", ""},
		{"*/15 9-17 * * MON-FRI", "UTC"},
		{"0,30 8-10/2 1,15 JAN-DEC 0,7", "Asia/Shanghai"},
		{"0 9 29 2 *", "UTC"},
		{"30 1 * * SUN", "America/New_York"},
	}
	for _, tc := range valid {
		if _, err := ParseCron(tc.expr, tc.tz); err != nil {
			t.Errorf("ParseCron(%q, %q) unexpected error: %v", tc.expr, tc.tz, err)
		}
	}

	invalid := []struct {
		expr string
		tz   string
	}{
		{"* * * *", "UTC"},
		{"* * * * * *", "UTC"},
		{"60 * * * *", "UTC"},
		{"* 24 * * *", "UTC"},
		{"* * 0 * *", "UTC"},
		{"* * * 13 *", "UTC"},
		{"* * * * 8", "UTC"},
		{"*/0 * * * *", "UTC"},
		{"5-2 * * * *", "UTC"},
		{"1,,2 * * * *", "UTC"},
		{"0 9 * * *", "Local"},
		{"0 9 * * *", "Mars/Olympus"},
	}
	for _, tc := range invalid {
		if _, err := ParseCron(tc.expr, tc.tz); err == nil {
			t.Errorf("ParseCron(%q, %q) expected error, got nil", tc.expr, tc.tz)
		}
	}
}

func TestCronNext_CalendarAndLeapYear(t *testing.T) {
	// Step + weekday range (MON-FRI): Friday 17:00 -> Monday 09:00.
	c, err := ParseCron("*/15 9-17 * * MON-FRI", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	after := time.Date(2026, 9, 11, 17, 45, 0, 0, time.UTC) // Friday
	want := time.Date(2026, 9, 14, 9, 0, 0, 0, time.UTC)    // Monday
	if got := c.Next(after); !got.Equal(want) {
		t.Fatalf("MON-FRI Next = %s, want %s", got, want)
	}

	// Leap year Feb 29.
	leap, err := ParseCron("0 12 29 FEB *", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	after = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	want = time.Date(2028, 2, 29, 12, 0, 0, 0, time.UTC)
	if got := leap.Next(after); !got.Equal(want) {
		t.Fatalf("leap Next = %s, want %s", got, want)
	}

	// Month rollover & Sunday=7.
	sun, err := ParseCron("30 8 1 * 7", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	// Vixie cron OR semantics: when both dom (1) and dow (7=Sun) are restricted,
	// EITHER matching fires! 2026-09-06 is Sunday (matches dow=7) and comes before 2026-10-01 (dom=1).
	after = time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC) // Wednesday
	want = time.Date(2026, 9, 6, 8, 30, 0, 0, time.UTC) // Sunday
	if got := sun.Next(after); !got.Equal(want) {
		t.Fatalf("Vixie OR Next = %s, want %s", got, want)
	}

	// And when dom=1 occurs before Sunday: 2026-09-30 (Wed) -> 2026-10-01 (Thu, dom=1).
	after = time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	want = time.Date(2026, 10, 1, 8, 30, 0, 0, time.UTC)
	if got := sun.Next(after); !got.Equal(want) {
		t.Fatalf("Vixie OR dom Next = %s, want %s", got, want)
	}
}

func TestCronNext_DST(t *testing.T) {
	// Spring-forward gap: 2026-03-08 02:30 does not exist in America/New_York.
	spring, err := ParseCron("30 2 * * *", "America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	after := time.Date(2026, 3, 8, 6, 0, 0, 0, time.UTC) // 01:00 EST
	want := time.Date(2026, 3, 9, 6, 30, 0, 0, time.UTC) // 02:30 EDT next day
	if got := spring.Next(after); !got.Equal(want) {
		t.Fatalf("spring-forward Next = %s, want %s", got, want)
	}

	// Fall-back overlap: 2026-11-01 01:30 occurs twice (05:30Z EDT and 06:30Z EST).
	// Before the first instant -> picks first occurrence (05:30Z EDT).
	fall, err := ParseCron("30 1 * * *", "America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	beforeFirst := time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC) // 01:00 EDT
	wantFirst := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)  // 01:30 EDT
	if got := fall.Next(beforeFirst); !got.Equal(wantFirst) {
		t.Fatalf("fall-back before first Next = %s, want %s", got, wantFirst)
	}
	// When `after` is in the second 01:xx hour (06:00Z EST), Next must advance
	// cleanly to the next day (no infinite loop, no double-fire).
	inSecondHour := time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC) // 01:00 EST
	wantNextDay := time.Date(2026, 11, 2, 6, 30, 0, 0, time.UTC) // 01:30 EST
	if got := fall.Next(inSecondHour); !got.Equal(wantNextDay) {
		t.Fatalf("fall-back in second hour Next = %s, want %s", got, wantNextDay)
	}
}

func TestSundaySteps(t *testing.T) {
	for field, want := range map[string]uint8{"7": 1, "7/1": 1, "0/1": 1, "7/2": 85, "0/2": 85, "SUN/2": 85, "5-7": 97, "7/8": 1} {
		c, err := ParseCron("0 0 * * "+field, "UTC")
		if err != nil || c.dow != want {
			t.Errorf("%s: cron=%+v err=%v, want mask %07b", field, c, err, want)
		}
	}
}
