package queue

import (
	"slices"
	"testing"
	"time"
	_ "time/tzdata" // the zones of these tests, whatever the machine has
)

func TestCronMatches(t *testing.T) {
	at := func(value string) time.Time {
		parsed, err := time.Parse("2006-01-02 15:04", value)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}

	tests := []struct {
		expr string
		time string // 2026-11-27 is a Friday
		want bool
	}{
		{"35 6 * * *", "2026-11-27 06:35", true},
		{"35 6 * * *", "2026-11-27 06:36", false},
		{"35 6 * * *", "2026-11-27 18:35", false},
		{"40 4,16 * * *", "2026-11-27 16:40", true},
		{"40 4,16 * * *", "2026-11-27 10:40", false},
		{"20 */6 * * *", "2026-11-27 12:20", true},
		{"20 */6 * * *", "2026-11-27 13:20", false},
		{"*/5 * * * *", "2026-11-27 09:55", true},
		{"*/5 * * * *", "2026-11-27 09:56", false},
		{"0 9-17 * * 1-5", "2026-11-27 17:00", true},
		{"0 9-17 * * 1-5", "2026-11-28 12:00", false}, // Saturday
		{"0 0 1 * *", "2026-12-01 00:00", true},
		{"0 0 1 * *", "2026-12-02 00:00", false},
		{"0 0 * * 7", "2026-11-29 00:00", true}, // Sunday written as 7
		{"0 0 * * 0", "2026-11-29 00:00", true},
		{"5/15 * * * *", "2026-11-27 09:35", true},
		{"5/15 * * * *", "2026-11-27 09:30", false},
		// Both day fields restricted: either one is enough.
		{"0 0 13 * 5", "2026-11-27 00:00", true}, // a Friday, not the 13th
		{"0 0 13 * 5", "2026-11-13 00:00", true}, // the 13th
		{"0 0 13 * 5", "2026-11-12 00:00", false},
	}

	for _, tt := range tests {
		c, err := parseCron(tt.expr)
		if err != nil {
			t.Errorf("parseCron(%q) = %v", tt.expr, err)
			continue
		}
		if got := c.matches(at(tt.time), time.UTC); got != tt.want {
			t.Errorf("%q at %s = %v, want %v", tt.expr, tt.time, got, tt.want)
		}
	}
}

// A schedule is read in UTC whatever zone the time carries.
func TestCronReadsTheTimeInUTC(t *testing.T) {
	c, err := parseCron("35 6 * * *")
	if err != nil {
		t.Fatal(err)
	}

	bogota := time.FixedZone("America/Bogota", -5*60*60)
	if !c.matches(time.Date(2026, 11, 27, 1, 35, 0, 0, bogota), time.UTC) {
		t.Error("01:35 in Bogota is 06:35 UTC, want a match")
	}
}

func TestParseCronRejectsWhatItCannotRead(t *testing.T) {
	for _, expr := range []string{
		"",
		"* * * *",
		"* * * * * *",
		"60 * * * *",
		"* 24 * * *",
		"* * 0 * *",
		"* * * 13 *",
		"* * * * 8",
		"*/0 * * * *",
		"5-1 * * * *",
		"a * * * *",
		"@fortnightly",
		"@",
		"0 0 * * MONDAY",
		"0 0 * MON *",
		"0 JAN * * *",
		"0 0 * * sat-mon",
		"0 0 * * 5-1",
		"0 0 * dec-jan *",
	} {
		if _, err := parseCron(expr); err == nil {
			t.Errorf("parseCron(%q) = nil, want an error", expr)
		}
	}
}

// zone loads a location from the database the test binary embeds.
func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q) = %v", name, err)
	}
	return loc
}

// due lists the minutes from the start of a UTC day, for the hours given,
// at which a schedule read in loc is due, as "02 15:04" in UTC.
func due(t *testing.T, expr string, loc *time.Location, from time.Time, hours int) []string {
	t.Helper()
	c, err := parseCron(expr)
	if err != nil {
		t.Fatalf("parseCron(%q) = %v", expr, err)
	}
	var minutes []string
	for minute := from; minute.Before(from.Add(time.Duration(hours) * time.Hour)); minute = minute.Add(time.Minute) {
		if c.matches(minute, loc) {
			minutes = append(minutes, minute.Format("02 15:04"))
		}
	}
	return minutes
}

func TestAScheduleIsReadOnTheClocksOfItsZone(t *testing.T) {
	madrid := zone(t, "Europe/Madrid")

	tests := []struct {
		name string
		expr string
		from time.Time
		want []string
	}{
		{"nine in the morning in winter is 08:00 UTC", "0 9 * * *", time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC), []string{"15 08:00"}},
		{"and 07:00 UTC in summer", "0 9 * * *", time.Date(2027, 7, 15, 0, 0, 0, 0, time.UTC), []string{"15 07:00"}},
		// 2027-01-18 is a Monday: its midnight in Madrid is still Sunday in UTC.
		{"the day is the zone's too", "0 0 * * mon", time.Date(2027, 1, 17, 0, 0, 0, 0, time.UTC), []string{"17 23:00"}},
		{"the first of the month starts the evening before in UTC", "@monthly", time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC), []string{"31 23:00"}},
	}
	for _, tt := range tests {
		if got := due(t, tt.expr, madrid, tt.from, 24); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q is due at %v, want %v", tt.name, tt.expr, got, tt.want)
		}
	}
}

// In Madrid the clocks go from 02:00 to 03:00 on 2027-03-28, at 01:00 UTC.
// A time they skip is due once, at the first minute after the gap.
func TestATimeTheClocksSkipIsDueAfterTheGap(t *testing.T) {
	madrid := zone(t, "Europe/Madrid")
	// The day before, the day itself and the day after.
	from := time.Date(2027, 3, 27, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		expr string
		want []string
	}{
		// 02:30 is 01:30 UTC the day before and 00:30 UTC the day after.
		{"30 2 * * *", []string{"27 01:30", "28 01:00", "29 00:30"}},
		// 03:00 exists on every day: once, also when the gap ends on it.
		{"0 3 * * *", []string{"27 02:00", "28 01:00", "29 01:00"}},
		// Two times in the gap are one run after it.
		{"0,30 2 * * *", []string{"27 01:00", "27 01:30", "28 01:00", "29 00:00", "29 00:30"}},
		// 01:59 is the last minute before the gap, and is not moved. From
		// the 29th on it is an hour earlier in UTC.
		{"59 1 * * *", []string{"27 00:59", "28 00:59", "28 23:59", "29 23:59"}},
		{"30 3 * * *", []string{"27 02:30", "28 01:30", "29 01:30"}},
	}
	for _, tt := range tests {
		if got := due(t, tt.expr, madrid, from, 72); !slices.Equal(got, tt.want) {
			t.Errorf("%q is due at %v, want %v", tt.expr, got, tt.want)
		}
	}
}

// In Madrid the clocks go back from 03:00 to 02:00 on 2027-10-31, at 01:00
// UTC. A time they show twice is due the first time.
func TestATimeTheClocksRepeatIsDueOnce(t *testing.T) {
	madrid := zone(t, "Europe/Madrid")
	from := time.Date(2027, 10, 30, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		expr string
		want []string
	}{
		// The first 02:30 is 00:30 UTC; the second, at 01:30 UTC, is not due.
		{"30 2 * * *", []string{"30 00:30", "31 00:30", "01 01:30"}},
		{"0 2 * * *", []string{"30 00:00", "31 00:00", "01 01:00"}},
		// 03:00 is shown once, after the hour that repeats.
		{"0 3 * * *", []string{"30 01:00", "31 02:00", "01 02:00"}},
	}
	for _, tt := range tests {
		if got := due(t, tt.expr, madrid, from, 72); !slices.Equal(got, tt.want) {
			t.Errorf("%q is due at %v, want %v", tt.expr, got, tt.want)
		}
	}
}

// A schedule that names no hour runs by the hours that pass: none is lost
// to a gap and the hour that repeats counts twice.
func TestAScheduleOfEveryHourFollowsTheHoursThatPass(t *testing.T) {
	madrid := zone(t, "Europe/Madrid")

	for name, from := range map[string]time.Time{
		"the clocks go forward": time.Date(2027, 3, 28, 0, 0, 0, 0, time.UTC),
		"the clocks go back":    time.Date(2027, 10, 31, 0, 0, 0, 0, time.UTC),
	} {
		if got := due(t, "*/15 * * * *", madrid, from, 3); len(got) != 12 {
			t.Errorf("%s: */15 is due %d times in three hours, want 12: %v", name, len(got), got)
		}
		if got := due(t, "@hourly", madrid, from, 3); !slices.Equal(got, []string{from.Format("02") + " 00:00", from.Format("02") + " 01:00", from.Format("02") + " 02:00"}) {
			t.Errorf("%s: @hourly is due at %v, want every hour", name, got)
		}
	}
}

// Lord Howe Island moves its clocks by half an hour: from 02:00 back to
// 01:30 on 2027-04-04, at 15:00 UTC the day before.
func TestAChangeOfHalfAnHour(t *testing.T) {
	island := zone(t, "Australia/Lord_Howe")

	got := due(t, "45 1 * * *", island, time.Date(2027, 4, 3, 0, 0, 0, 0, time.UTC), 24)
	if want := []string{"03 14:45"}; !slices.Equal(got, want) {
		t.Errorf("01:45 is due at %v, want %v: the first of the two", got, want)
	}
}

func TestSchedulesWithAName(t *testing.T) {
	for name, expr := range map[string]string{
		"@hourly":   "0 * * * *",
		"@daily":    "0 0 * * *",
		"@midnight": "0 0 * * *",
		"@weekly":   "0 0 * * 0",
		"@monthly":  "0 0 1 * *",
		"@yearly":   "0 0 1 1 *",
		"@annually": "0 0 1 1 *",
		" @Daily ":  "0 0 * * *",
		// Months and days of the week by their names.
		"0 9 * * MON-FRI":     "0 9 * * 1-5",
		"0 9 * * mon,Wed":     "0 9 * * 1,3",
		"0 0 1 jan,JUL *":     "0 0 1 1,7 *",
		"0 0 * mar-may sun":   "0 0 * 3-5 0",
		"0 0 * * sat-sun":     "0 0 * * 6-7",
		"0 0 * * fri-0":       "0 0 * * 5,6,0",
		"30 6 * * sat/1":      "30 6 * * 6-7",
		"0 0 * dec/1 *":       "0 0 * 12 *",
		"15 10 * feb-apr/2 *": "15 10 * 2,4 *",
	} {
		named, err := parseCron(name)
		if err != nil {
			t.Errorf("parseCron(%q) = %v", name, err)
			continue
		}
		numeric, err := parseCron(expr)
		if err != nil {
			t.Fatalf("parseCron(%q) = %v", expr, err)
		}
		if named != numeric {
			t.Errorf("%q = %+v, want what %q is: %+v", name, named, expr, numeric)
		}
	}
}
