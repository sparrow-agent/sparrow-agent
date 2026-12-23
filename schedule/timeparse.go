package schedule

import (
	"fmt"
	"strings"
	"time"
	// Embedded IANA tz database ensures consistent DST and zone rules on every
	// platform, including Windows builds without a system zone database.
	_ "time/tzdata"
)

// ParseRFC3339 parses a strict RFC 3339 date-time string with Z or a numeric
// offset and returns the normalized UTC instant.
func ParseRFC3339(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("at must be strict RFC 3339 with Z or a numeric offset: %v", err)
	}
	return t.UTC(), nil
}

// ParseTargetTime builds a UTC instant from a YYYY-MM-DD date and HH:MM:SS (or
// HH:MM) 24-hour wall clock time in UTC or an IANA Area/Location zone. "Local"
// is rejected. DST spring-forward gaps are rejected; fall-back overlaps resolve
// to the first instant (matching Go's time.Date semantics).
func ParseTargetTime(date, clock, tz string) (time.Time, error) {
	loc, err := loadLocation(tz)
	if err != nil {
		return time.Time{}, err
	}
	day, err := time.Parse("2006-01-02", strings.TrimSpace(date))
	if err != nil {
		return time.Time{}, fmt.Errorf("date must be YYYY-MM-DD: %v", err)
	}
	clock = strings.TrimSpace(clock)
	tm, err := time.Parse("15:04:05", clock)
	if err != nil {
		if tm2, err2 := time.Parse("15:04", clock); err2 == nil {
			tm = tm2
		} else {
			return time.Time{}, fmt.Errorf("time must be HH:MM:SS: %v", err)
		}
	}
	y, m, d := day.Date()
	hh, mm, ss := tm.Clock()
	want := fmt.Sprintf("%04d-%02d-%02d %02d:%02d:%02d", y, int(m), d, hh, mm, ss)
	built := time.Date(y, m, d, hh, mm, ss, 0, loc)
	if built.In(loc).Format("2006-01-02 15:04:05") != want {
		return time.Time{}, fmt.Errorf("%s %s does not exist in %s (DST gap)", date, clock, tz)
	}
	return built.UTC(), nil
}

func loadLocation(tz string) (*time.Location, error) {
	zone := strings.TrimSpace(tz)
	if zone == "" {
		return time.UTC, nil
	}
	if strings.EqualFold(zone, "local") {
		return nil, fmt.Errorf("time_zone must be UTC or an IANA Area/Location, not Local")
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return nil, fmt.Errorf("time_zone must be UTC or an IANA Area/Location: %v", err)
	}
	return loc, nil
}
