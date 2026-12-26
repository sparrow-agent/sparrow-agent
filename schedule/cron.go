package schedule

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// CronExpr is a compiled 5-field cron expression bound to an IANA timezone.
type CronExpr struct {
	expr    string
	tz      string
	loc     *time.Location
	minutes uint64 // bits 0..59
	hours   uint32 // bits 0..23
	dom     uint32 // bits 1..31
	months  uint16 // bits 1..12
	dow     uint8  // bits 0..6 (0=Sunday)
	domWild bool
	dowWild bool
}

var monthNames = map[string]int{
	"JAN": 1, "FEB": 2, "MAR": 3, "APR": 4,
	"MAY": 5, "JUN": 6, "JUL": 7, "AUG": 8,
	"SEP": 9, "OCT": 10, "NOV": 11, "DEC": 12,
}

var dowNames = map[string]int{
	"SUN": 0, "MON": 1, "TUE": 2, "WED": 3,
	"THU": 4, "FRI": 5, "SAT": 6,
}

// ParseCron parses a strict 5-field cron expression:
//
//	<minute> <hour> <day-of-month> <month> <day-of-week>
//
// Supported syntax: *, */step, a, a-b, a-b/step, a,b,c, month names JAN-DEC,
// and weekday names SUN-SAT (both 0 and 7 represent Sunday). Empty tz defaults
// to "UTC"; "Local" is rejected.
func ParseCron(expr, tz string) (*CronExpr, error) {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron expression must have exactly 5 fields, got %d", len(fields))
	}
	zone := strings.TrimSpace(tz)
	if zone == "" {
		zone = "UTC"
	}
	loc, err := loadLocation(zone)
	if err != nil {
		return nil, err
	}

	minutes, _, err := parseCronField(fields[0], 0, 59, nil, false)
	if err != nil {
		return nil, fmt.Errorf("cron minute field %q: %w", fields[0], err)
	}
	hours, _, err := parseCronField(fields[1], 0, 23, nil, false)
	if err != nil {
		return nil, fmt.Errorf("cron hour field %q: %w", fields[1], err)
	}
	dom, domWild, err := parseCronField(fields[2], 1, 31, nil, false)
	if err != nil {
		return nil, fmt.Errorf("cron day-of-month field %q: %w", fields[2], err)
	}
	months, _, err := parseCronField(fields[3], 1, 12, monthNames, false)
	if err != nil {
		return nil, fmt.Errorf("cron month field %q: %w", fields[3], err)
	}
	dow, dowWild, err := parseCronField(fields[4], 0, 7, dowNames, true)
	if err != nil {
		return nil, fmt.Errorf("cron day-of-week field %q: %w", fields[4], err)
	}

	return &CronExpr{
		expr:    strings.Join(fields, " "),
		tz:      zone,
		loc:     loc,
		minutes: minutes,
		hours:   uint32(hours),
		dom:     uint32(dom),
		months:  uint16(months),
		dow:     uint8(dow),
		domWild: domWild,
		dowWild: dowWild,
	}, nil
}

// String returns the normalized cron expression string.
func (c *CronExpr) String() string {
	if c == nil {
		return ""
	}
	return c.expr
}

// TimeZone returns the configured timezone name.
func (c *CronExpr) TimeZone() string {
	if c == nil {
		return ""
	}
	return c.tz
}

// Next returns the earliest UTC instant strictly after after that matches c in
// its configured timezone. DST spring-forward gaps are skipped; fall-back
// overlaps yield the first occurrence matching Go's time.Date semantics. If no
// match exists within 8 years (e.g. February 31), Next returns the zero time.
func (c *CronExpr) Next(after time.Time) time.Time {
	if c == nil || c.loc == nil {
		return time.Time{}
	}
	start := after.In(c.loc)
	y, mo, d := start.Date()
	hh, mm, _ := start.Clock()
	maxYear := y + 8

	// Begin at the next wall-clock minute.
	mm++
	if mm > 59 {
		mm = 0
		hh++
		if hh > 23 {
			hh = 0
			d++
			if d > daysInMonth(y, mo) {
				d = 1
				mo++
				if mo > time.December {
					mo = time.January
					y++
				}
			}
		}
	}

	for y <= maxYear {
		if c.months&(1<<uint(mo)) == 0 {
			mo++
			if mo > time.December {
				mo = time.January
				y++
			}
			d, hh, mm = 1, 0, 0
			continue
		}

		dim := daysInMonth(y, mo)
		if d > dim {
			d, hh, mm = 1, 0, 0
			mo++
			if mo > time.December {
				mo = time.January
				y++
			}
			continue
		}

		// Use UTC noon purely to compute the calendar weekday for (y, mo, d)
		// without any DST distortion.
		wd := time.Date(y, mo, d, 12, 0, 0, 0, time.UTC).Weekday()
		if !c.matchesDay(d, wd) {
			d++
			hh, mm = 0, 0
			continue
		}

		if c.hours&(1<<uint(hh)) == 0 {
			hh++
			mm = 0
			if hh > 23 {
				hh = 0
				d++
			}
			continue
		}

		if c.minutes&(1<<uint(mm)) == 0 {
			mm++
			if mm > 59 {
				mm = 0
				hh++
				if hh > 23 {
					hh = 0
					d++
				}
			}
			continue
		}

		cand := time.Date(y, mo, d, hh, mm, 0, 0, c.loc)
		cy, cmo, cd := cand.In(c.loc).Date()
		ch, cmin, _ := cand.In(c.loc).Clock()
		// Skip nonexistent wall-clock times caused by DST spring-forward jumps,
		// and ensure the instant is strictly after `after` (handles fall-back).
		if cy == y && cmo == mo && cd == d && ch == hh && cmin == mm && cand.After(after) {
			return cand.UTC()
		}

		mm++
		if mm > 59 {
			mm = 0
			hh++
			if hh > 23 {
				hh = 0
				d++
			}
		}
	}
	return time.Time{}
}

// matchesDay applies Vixie cron semantics: when both dom and dow are restricted
// (not "*"), either matching satisfies the day condition (OR). Otherwise both
// must match (AND).
func (c *CronExpr) matchesDay(day int, wd time.Weekday) bool {
	domMatch := c.dom&(1<<uint(day)) != 0
	dowMatch := c.dow&(1<<uint(wd)) != 0
	if !c.domWild && !c.dowWild {
		return domMatch || dowMatch
	}
	return domMatch && dowMatch
}

func daysInMonth(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func parseCronField(field string, minVal, maxVal int, names map[string]int, isDOW bool) (uint64, bool, error) {
	if field == "" {
		return 0, false, fmt.Errorf("empty field")
	}
	isWild := field == "*"
	var mask uint64
	parts := strings.Split(field, ",")
	for _, part := range parts {
		if part == "" {
			return 0, false, fmt.Errorf("empty list element")
		}
		step := 1
		rangePart := part
		if slashIdx := strings.IndexByte(part, '/'); slashIdx >= 0 {
			rangePart = part[:slashIdx]
			stepStr := part[slashIdx+1:]
			if stepStr == "" {
				return 0, false, fmt.Errorf("empty step in %q", part)
			}
			s, err := strconv.Atoi(stepStr)
			if err != nil || s <= 0 {
				return 0, false, fmt.Errorf("invalid step %q", stepStr)
			}
			step = s
			if rangePart == "" {
				return 0, false, fmt.Errorf("empty range before '/' in %q", part)
			}
		}

		var lo, hi int
		switch {
		case rangePart == "*":
			lo = minVal
			hi = maxVal
			if isDOW {
				hi = 6
			}
		case strings.Contains(rangePart, "-"):
			bounds := strings.Split(rangePart, "-")
			if len(bounds) != 2 || bounds[0] == "" || bounds[1] == "" {
				return 0, false, fmt.Errorf("invalid range %q", rangePart)
			}
			var err error
			lo, err = parseCronValue(bounds[0], minVal, maxVal, names)
			if err != nil {
				return 0, false, err
			}
			hi, err = parseCronValue(bounds[1], minVal, maxVal, names)
			if err != nil {
				return 0, false, err
			}
			if lo > hi {
				return 0, false, fmt.Errorf("reversed range %q", rangePart)
			}
		default:
			v, err := parseCronValue(rangePart, minVal, maxVal, names)
			if err != nil {
				return 0, false, err
			}
			// Normalize the Sunday alias before deriving the step range.
			// Explicit ranges keep 7 as their inclusive upper endpoint.
			if isDOW && v == 7 {
				v = 0
			}
			lo = v
			if step > 1 {
				// Standard cron extension: "N/step" steps from N through max.
				hi = maxVal
				if isDOW {
					hi = 6
				}
			} else {
				hi = v
			}
		}

		for v := lo; v <= hi; v += step {
			bit := v
			if isDOW && bit == 7 {
				bit = 0
			}
			mask |= 1 << uint(bit)
			if step > hi-v {
				break
			} // avoid overflow for large steps
		}
	}
	if mask == 0 {
		return 0, false, fmt.Errorf("field matches no values")
	}
	return mask, isWild, nil
}

func parseCronValue(raw string, minVal, maxVal int, names map[string]int) (int, error) {
	upper := strings.ToUpper(raw)
	if names != nil {
		if v, ok := names[upper]; ok {
			return v, nil
		}
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid value %q", raw)
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("value %d out of range [%d, %d]", v, minVal, maxVal)
	}
	return v, nil
}
