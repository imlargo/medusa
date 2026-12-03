package queue

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// cron is a parsed five-field cron expression: minute, hour, day of month,
// month, day of week. Each field is a set of allowed values, one bit each.
type cron struct {
	minute, hour, dom, month, dow uint64

	// A day matches when both day fields allow it, unless both are
	// restricted: then either is enough, as in every cron since Vixie's.
	domRestricted, dowRestricted bool

	// everyHour is a schedule that names no hour, such as "*/15 * * * *".
	// It is read on the wall clock with no correction when the clocks
	// change: with a change of a whole hour, which is all but a few zones,
	// that is every hour that passes, none skipped and none run twice.
	everyHour bool
}

// cronFields are the bounds of the five fields, in order, and the names a
// value can be written with.
var cronFields = [5]struct {
	name     string
	min, max int
	names    map[string]int
}{
	{name: "minute", min: 0, max: 59},
	{name: "hour", min: 0, max: 23},
	{name: "day of month", min: 1, max: 31},
	{name: "month", min: 1, max: 12, names: map[string]int{
		"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
	}},
	{name: "day of week", min: 0, max: 7, names: map[string]int{ // 0 and 7 are both Sunday
		"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
	}},
}

// cronNames are the schedules that have a name.
var cronNames = map[string]string{
	"@hourly":   "0 * * * *",
	"@daily":    "0 0 * * *",
	"@midnight": "0 0 * * *",
	"@weekly":   "0 0 * * 0",
	"@monthly":  "0 0 1 * *",
	"@yearly":   "0 0 1 1 *",
	"@annually": "0 0 1 1 *",
}

// allHours is the hour field of a schedule that names none.
const allHours = 1<<24 - 1

// parseCron reads "minute hour day-of-month month day-of-week", or one of
// the names of cronNames. A field is "*", a value, a range "a-b", a list
// "a,b,c", or any of those with a step "/n". A month or a day of the week
// can be written with the first three letters of its English name, in any
// case: "0 9 * * mon-fri".
func parseCron(expr string) (cron, error) {
	if named, ok := cronNames[strings.ToLower(strings.TrimSpace(expr))]; ok {
		return parseCron(named)
	}
	if strings.HasPrefix(strings.TrimSpace(expr), "@") {
		return cron{}, fmt.Errorf("cron %q: unknown name, want @hourly, @daily, @midnight, @weekly, @monthly, @yearly or @annually", expr)
	}

	fields := strings.Fields(expr)
	if len(fields) != len(cronFields) {
		return cron{}, fmt.Errorf("cron %q: want 5 fields (minute hour day-of-month month day-of-week), got %d", expr, len(fields))
	}

	var sets [5]uint64
	for i, field := range fields {
		set, err := parseCronField(field, cronFields[i].min, cronFields[i].max, cronFields[i].names)
		if err != nil {
			return cron{}, fmt.Errorf("cron %q: %s: %w", expr, cronFields[i].name, err)
		}
		sets[i] = set
	}

	// Fold Sunday written as 7 onto 0.
	if sets[4]&(1<<7) != 0 {
		sets[4] = sets[4]&^(1<<7) | 1
	}

	return cron{
		minute: sets[0], hour: sets[1], dom: sets[2], month: sets[3], dow: sets[4],
		domRestricted: !strings.HasPrefix(fields[2], "*"),
		dowRestricted: !strings.HasPrefix(fields[4], "*"),
		everyHour:     sets[1] == allHours,
	}, nil
}

func parseCronField(field string, lo, hi int, names map[string]int) (uint64, error) {
	number := func(text string) (int, error) {
		if value, ok := names[strings.ToLower(text)]; ok {
			return value, nil
		}
		return strconv.Atoi(text)
	}

	var set uint64
	for part := range strings.SplitSeq(field, ",") {
		spec, stepText, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			var err error
			if step, err = strconv.Atoi(stepText); err != nil || step < 1 {
				return 0, fmt.Errorf("step %q is not a positive number", stepText)
			}
		}

		from, to := lo, hi
		switch {
		case spec == "*":
		case strings.Contains(spec, "-"):
			a, b, _ := strings.Cut(spec, "-")
			var errA, errB error
			from, errA = number(a)
			to, errB = number(b)
			if errA != nil || errB != nil {
				return 0, fmt.Errorf("range %q is not two values", spec)
			}
		default:
			value, err := number(spec)
			if err != nil {
				return 0, fmt.Errorf("%q is not a value of the field", spec)
			}
			from, to = value, value
			if hasStep {
				to = hi // "5/15" means from 5 on, every 15
			}
		}
		// A range of days that ends on Sunday, "sat-sun" or "fri-0": Sunday
		// is also the day after Saturday.
		if hi == 7 && to == 0 && from > 0 {
			to = 7
		}
		if from < lo || to > hi {
			return 0, fmt.Errorf("%q is outside %d-%d", part, lo, hi)
		}
		if from > to {
			return 0, fmt.Errorf("range %q goes backwards", spec)
		}

		for v := from; v <= to; v += step {
			set |= 1 << v
		}
	}
	return set, nil
}

// matches reports whether the schedule is due at the minute t, read on the
// clocks of loc.
//
// Where the clocks change, a schedule that names its hours is due once for
// what it names, which is what Vixie's cron set out to do for daylight
// saving:
//
//   - The times the clocks skip are due together, once, at the first minute
//     after the gap. With the clocks going from 02:00 to 03:00, "30 2 * * *"
//     is due at 03:00, and so is "0,30 2 * * *", once.
//   - A time the clocks repeat is due the first time. With the clocks going
//     back from 03:00 to 02:00, "30 2 * * *" is due at the first 02:30.
//
// A schedule that names no hour ("*/15 * * * *", "@hourly") is read on the
// wall clock as it is: by the minutes of each hour that passes, when the
// clocks move by whole hours.
//
// A change of the clocks is taken to be a whole number of minutes, as
// every one has been since the zones had names.
func (c cron) matches(t time.Time, loc *time.Location) bool {
	local := t.In(loc)
	if c.everyHour {
		return c.names(local)
	}

	// The zone in force at t, and what the clocks did when it started.
	start, _ := local.ZoneBounds()
	if start.IsZero() {
		return c.names(local)
	}
	_, offset := local.Zone()
	_, before := start.Add(-time.Nanosecond).In(loc).Zone()
	shift := time.Duration(offset-before) * time.Second

	switch since := local.Sub(start); {
	case shift < 0 && since < -shift:
		// The clocks went back, and show times they showed already.
		return false
	case shift > 0 && since < time.Minute:
		// The clocks went forward: the times they skipped are due now,
		// with the one they show.
		wall := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), 0, 0, time.UTC)
		for skipped := shift; skipped > 0; skipped -= time.Minute {
			if c.names(wall.Add(-skipped)) {
				return true
			}
		}
	}
	return c.names(local)
}

// names reports whether the date and the time of day t shows are ones the
// expression names, whatever its zone.
func (c cron) names(t time.Time) bool {
	if c.minute&(1<<t.Minute()) == 0 || c.hour&(1<<t.Hour()) == 0 || c.month&(1<<int(t.Month())) == 0 {
		return false
	}

	dom := c.dom&(1<<t.Day()) != 0
	dow := c.dow&(1<<int(t.Weekday())) != 0
	if c.domRestricted && c.dowRestricted {
		return dom || dow
	}
	return dom && dow
}
