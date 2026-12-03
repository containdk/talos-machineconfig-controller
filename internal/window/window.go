// Package window evaluates the upgrade window of a MachineConfigSet: when it
// is open, when it closes, and when an operation of a given length next fits
// inside it. It reads no clock; the caller passes the time.
package window

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// Horizon is how far ahead recurring windows are looked at. A recurring
// window is at most a week long, so two weeks show every weekly opening.
const Horizon = 14 * 24 * time.Hour

const maxDuration = 7 * 24 * time.Hour

var weekdays = map[v1alpha1.Weekday]time.Weekday{
	"Sunday":    time.Sunday,
	"Monday":    time.Monday,
	"Tuesday":   time.Tuesday,
	"Wednesday": time.Wednesday,
	"Thursday":  time.Thursday,
	"Friday":    time.Friday,
	"Saturday":  time.Saturday,
}

// Interval is a half-open span of time, [Start, End).
type Interval struct {
	Start, End time.Time
}

type recurring struct {
	days     [7]bool
	hour     int
	minute   int
	duration time.Duration
}

// Schedule is an upgrade window ready to evaluate.
type Schedule struct {
	loc       *time.Location
	recurring []recurring
	ranges    []Interval
}

// Compile loads the window's time zone and checks the window. It returns
// nil for no window. Loading a time zone reads the zone database, so it
// happens here rather than in the evaluation.
func Compile(w *v1alpha1.UpgradeWindow) (*Schedule, error) {
	if w == nil {
		return nil, nil
	}
	name := w.TimeZone
	if name == "" {
		name = "UTC"
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("unknown time zone %q", name)
	}
	return New(loc, w)
}

// New checks a window and returns it in the given location.
func New(loc *time.Location, w *v1alpha1.UpgradeWindow) (*Schedule, error) {
	if len(w.Recurring) == 0 && len(w.Ranges) == 0 {
		return nil, errors.New("the window has no recurring window and no range")
	}
	s := &Schedule{loc: loc}
	for i, r := range w.Recurring {
		rec, err := parseRecurring(r)
		if err != nil {
			return nil, fmt.Errorf("recurring[%d]: %w", i, err)
		}
		s.recurring = append(s.recurring, rec)
	}
	for i, r := range w.Ranges {
		if !r.End.After(r.Start.Time) {
			return nil, fmt.Errorf("ranges[%d]: end must be after start", i)
		}
		s.ranges = append(s.ranges, Interval{Start: r.Start.Time, End: r.End.Time})
	}
	return s, nil
}

func parseRecurring(r v1alpha1.RecurringWindow) (recurring, error) {
	var rec recurring
	if len(r.Days) == 0 {
		return rec, errors.New("no days")
	}
	for _, d := range r.Days {
		wd, ok := weekdays[d]
		if !ok {
			return rec, fmt.Errorf("unknown day %q", d)
		}
		rec.days[wd] = true
	}
	h, m, ok := parseClock(r.Start)
	if !ok {
		return rec, fmt.Errorf("start %q is not HH:MM", r.Start)
	}
	rec.hour, rec.minute = h, m
	rec.duration = r.Duration.Duration
	if rec.duration <= 0 || rec.duration > maxDuration {
		return rec, fmt.Errorf("duration %s must be more than zero and at most %s", rec.duration, maxDuration)
	}
	return rec, nil
}

func parseClock(s string) (hour, minute int, ok bool) {
	if len(s) != 5 || s[2] != ':' {
		return 0, 0, false
	}
	h, errH := strconv.Atoi(s[:2])
	m, errM := strconv.Atoi(s[3:])
	if errH != nil || errM != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, false
	}
	return h, m, true
}

// Location is the time zone the window is read in.
func (s *Schedule) Location() *time.Location { return s.loc }

// intervals returns the window's open spans that end after now, merged where
// they overlap or touch, in order. Recurring windows are generated from a
// week before now, so one opened earlier and still open is included, to
// Horizon ahead.
func (s *Schedule) intervals(now time.Time) []Interval {
	var out []Interval
	local := now.In(s.loc)
	// Calendar days are counted in UTC, where every day has 24 hours.
	day0 := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	days := int(Horizon/(24*time.Hour)) + 1
	for _, r := range s.recurring {
		for i := -8; i <= days; i++ {
			day := day0.AddDate(0, 0, i)
			if !r.days[day.Weekday()] {
				continue
			}
			start := wallTime(day.Year(), day.Month(), day.Day(), r.hour, r.minute, s.loc)
			out = append(out, Interval{Start: start, End: start.Add(r.duration)})
		}
	}
	out = append(out, s.ranges...)
	out = slices.DeleteFunc(out, func(iv Interval) bool { return !iv.End.After(now) })
	slices.SortFunc(out, func(a, b Interval) int {
		return cmp.Or(a.Start.Compare(b.Start), a.End.Compare(b.End))
	})
	var merged []Interval
	for _, iv := range out {
		if n := len(merged); n > 0 && !iv.Start.After(merged[n-1].End) {
			if iv.End.After(merged[n-1].End) {
				merged[n-1].End = iv.End
			}
			continue
		}
		merged = append(merged, iv)
	}
	return merged
}

// State is the window at one moment.
type State struct {
	// Open is true while the window is open.
	Open bool
	// Closes is when the open window closes. Zero when closed.
	Closes time.Time
	// Opens is the next opening after now, zero when there is none.
	Opens time.Time
}

// At returns the state of the window at now.
func (s *Schedule) At(now time.Time) State {
	var st State
	for _, iv := range s.intervals(now) {
		if !iv.Start.After(now) {
			st.Open, st.Closes = true, iv.End
			continue
		}
		st.Opens = iv.Start
		break
	}
	return st
}

// NextFit returns the earliest moment at or after now from which the window
// stays open for at least d, and false when no such moment exists within
// Horizon or the configured ranges.
func (s *Schedule) NextFit(now time.Time, d time.Duration) (time.Time, bool) {
	for _, iv := range s.intervals(now) {
		start := iv.Start
		if start.Before(now) {
			start = now
		}
		if iv.End.Sub(start) >= d {
			return start, true
		}
	}
	return time.Time{}, false
}

// wallTime returns the moment a wall clock in loc shows hour:minute on the
// given date. time.Date leaves the choice open when clocks change, so it is
// made here: a time that occurs twice, when clocks go back, is its first
// occurrence; a time that does not occur, when clocks go forward, is read
// with the offset in effect before the change, so 02:30 on a day that skips
// from 02:00 to 03:00 becomes 03:30.
func wallTime(year int, month time.Month, day, hour, minute int, loc *time.Location) time.Time {
	naive := time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
	// A day holds at most one change, so the offsets a day and a half
	// either side are the ones before and after it.
	_, before := naive.Add(-36 * time.Hour).In(loc).Zone()
	_, after := naive.Add(36 * time.Hour).In(loc).Zone()
	var first time.Time
	for _, off := range []int{before, after} {
		t := naive.Add(-time.Duration(off) * time.Second)
		lt := t.In(loc)
		if lt.Day() != day || lt.Hour() != hour || lt.Minute() != minute {
			continue
		}
		if first.IsZero() || t.Before(first) {
			first = t
		}
	}
	if first.IsZero() {
		first = naive.Add(-time.Duration(before) * time.Second)
	}
	return first.In(loc)
}
