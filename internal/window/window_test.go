package window

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	require.NoError(t, err)
	return loc
}

func weekly(start string, d time.Duration, days ...v1alpha1.Weekday) v1alpha1.RecurringWindow {
	return v1alpha1.RecurringWindow{Days: days, Start: start, Duration: metav1.Duration{Duration: d}}
}

func span(start, end time.Time) v1alpha1.WindowRange {
	return v1alpha1.WindowRange{Start: metav1.NewTime(start), End: metav1.NewTime(end)}
}

func utc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestWallTime(t *testing.T) {
	cph := zone(t, "Europe/Copenhagen")
	ny := zone(t, "America/New_York")
	tests := []struct {
		name string
		loc  *time.Location
		date [3]int
		hh   int
		mm   int
		want string
	}{
		{name: "winter", loc: cph, date: [3]int{2026, 1, 13}, hh: 22, want: "2026-01-13T21:00:00Z"},
		{name: "summer", loc: cph, date: [3]int{2026, 7, 13}, hh: 22, want: "2026-07-13T20:00:00Z"},
		{name: "skipped by spring forward starts as late as the gap", loc: cph, date: [3]int{2026, 3, 29}, hh: 2, mm: 30, want: "2026-03-29T01:30:00Z"},
		{name: "just after spring forward", loc: cph, date: [3]int{2026, 3, 29}, hh: 3, want: "2026-03-29T01:00:00Z"},
		{name: "repeated by fall back is the first occurrence", loc: cph, date: [3]int{2026, 10, 25}, hh: 2, mm: 30, want: "2026-10-25T00:30:00Z"},
		{name: "after fall back", loc: cph, date: [3]int{2026, 10, 25}, hh: 3, want: "2026-10-25T02:00:00Z"},
		{name: "New York skipped hour", loc: ny, date: [3]int{2026, 3, 8}, hh: 2, mm: 15, want: "2026-03-08T07:15:00Z"},
		{name: "New York repeated hour", loc: ny, date: [3]int{2026, 11, 1}, hh: 1, mm: 30, want: "2026-11-01T05:30:00Z"},
		{name: "UTC", loc: time.UTC, date: [3]int{2026, 3, 29}, hh: 2, mm: 30, want: "2026-03-29T02:30:00Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := wallTime(tt.date[0], time.Month(tt.date[1]), tt.date[2], tt.hh, tt.mm, tt.loc)
			assert.Equal(t, utc(tt.want), got.UTC())
		})
	}
}

func TestAt(t *testing.T) {
	cph := zone(t, "Europe/Copenhagen")
	auckland := zone(t, "Pacific/Auckland")
	tests := []struct {
		name string
		loc  *time.Location
		w    v1alpha1.UpgradeWindow
		now  string
		want State
	}{
		{
			name: "open",
			w:    v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("10:00", 4*time.Hour, "Tuesday")}},
			now:  "2026-12-01T11:00:00Z", // a Tuesday
			want: State{Open: true, Closes: utc("2026-12-01T14:00:00Z"), Opens: utc("2026-12-08T10:00:00Z")},
		},
		{
			name: "closed before it opens",
			w:    v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("10:00", 4*time.Hour, "Tuesday")}},
			now:  "2026-12-01T09:59:00Z",
			want: State{Opens: utc("2026-12-01T10:00:00Z")},
		},
		{
			name: "closes at its end, which is not part of it",
			w:    v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("10:00", 4*time.Hour, "Tuesday")}},
			now:  "2026-12-01T14:00:00Z",
			want: State{Opens: utc("2026-12-08T10:00:00Z")},
		},
		{
			name: "crosses midnight and belongs to the day it opens",
			w:    v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("22:00", 4*time.Hour, "Friday")}},
			now:  "2026-12-05T01:00:00Z", // Saturday
			want: State{Open: true, Closes: utc("2026-12-05T02:00:00Z"), Opens: utc("2026-12-11T22:00:00Z")},
		},
		{
			name: "read in its time zone",
			loc:  cph,
			w:    v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("22:00", 2*time.Hour, "Tuesday")}},
			now:  "2026-12-01T21:30:00Z", // 22:30 in Copenhagen
			want: State{Open: true, Closes: utc("2026-12-01T23:00:00Z"), Opens: utc("2026-12-08T21:00:00Z")},
		},
		{
			name: "weekday of the time zone, not of UTC",
			loc:  auckland,
			w:    v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("08:00", time.Hour, "Monday")}},
			now:  "2026-11-29T19:30:00Z", // Sunday in UTC, Monday 08:30 in Auckland
			want: State{Open: true, Closes: utc("2026-11-29T20:00:00Z"), Opens: utc("2026-12-06T19:00:00Z")},
		},
		{
			name: "duration is elapsed time across spring forward",
			loc:  cph,
			w:    v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("23:00", 4*time.Hour, "Saturday")}},
			now:  "2026-03-29T01:30:00Z", // 03:30 CEST
			// 23:00 CET is 22:00Z; four hours later is 02:00Z, 04:00 CEST.
			want: State{Open: true, Closes: utc("2026-03-29T02:00:00Z"), Opens: utc("2026-04-04T21:00:00Z")},
		},
		{
			name: "duration is elapsed time across fall back",
			loc:  cph,
			w:    v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("01:00", 3*time.Hour, "Sunday")}},
			now:  "2026-10-25T01:30:00Z", // 02:30 CET, the second time
			// 01:00 CEST is 23:00Z; three hours later is 02:00Z, 03:00 CET.
			want: State{Open: true, Closes: utc("2026-10-25T02:00:00Z"), Opens: utc("2026-11-01T00:00:00Z")},
		},
		{
			name: "adjacent windows merge",
			w: v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{
				weekly("22:00", 2*time.Hour, "Monday"),
				weekly("00:00", 2*time.Hour, "Tuesday"),
			}},
			now:  "2026-11-30T23:00:00Z",
			want: State{Open: true, Closes: utc("2026-12-01T02:00:00Z"), Opens: utc("2026-12-07T22:00:00Z")},
		},
		{
			name: "range and recurring window overlap",
			w: v1alpha1.UpgradeWindow{
				Recurring: []v1alpha1.RecurringWindow{weekly("10:00", 2*time.Hour, "Tuesday")},
				Ranges:    []v1alpha1.WindowRange{span(utc("2026-12-01T11:00:00Z"), utc("2026-12-01T18:00:00Z"))},
			},
			now:  "2026-12-01T10:30:00Z",
			want: State{Open: true, Closes: utc("2026-12-01T18:00:00Z"), Opens: utc("2026-12-08T10:00:00Z")},
		},
		{
			name: "range far ahead",
			w:    v1alpha1.UpgradeWindow{Ranges: []v1alpha1.WindowRange{span(utc("2027-03-01T08:00:00Z"), utc("2027-03-01T12:00:00Z"))}},
			now:  "2026-12-01T10:30:00Z",
			want: State{Opens: utc("2027-03-01T08:00:00Z")},
		},
		{
			name: "only past ranges never open again",
			w:    v1alpha1.UpgradeWindow{Ranges: []v1alpha1.WindowRange{span(utc("2026-01-01T08:00:00Z"), utc("2026-01-01T12:00:00Z"))}},
			now:  "2026-12-01T10:30:00Z",
			want: State{},
		},
		{
			name: "every day",
			w: v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{
				weekly("02:00", time.Hour, "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"),
			}},
			now:  "2026-12-03T12:00:00Z",
			want: State{Opens: utc("2026-12-04T02:00:00Z")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loc := tt.loc
			if loc == nil {
				loc = time.UTC
			}
			s, err := New(loc, &tt.w)
			require.NoError(t, err)
			got := s.At(utc(tt.now))
			assert.Equal(t, tt.want.Open, got.Open, "open")
			assert.True(t, tt.want.Closes.Equal(got.Closes), "closes: want %s, got %s", tt.want.Closes, got.Closes)
			assert.True(t, tt.want.Opens.Equal(got.Opens), "opens: want %s, got %s", tt.want.Opens, got.Opens)
		})
	}
}

func TestNextFit(t *testing.T) {
	w := v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{
		weekly("10:00", 4*time.Hour, "Tuesday"),
		weekly("20:00", time.Hour, "Wednesday"),
	}}
	s, err := New(time.UTC, &w)
	require.NoError(t, err)
	tests := []struct {
		name   string
		now    string
		need   time.Duration
		want   string
		wantOK bool
	}{
		{name: "fits now", now: "2026-12-01T11:00:00Z", need: 2 * time.Hour, want: "2026-12-01T11:00:00Z", wantOK: true},
		{name: "fits exactly", now: "2026-12-01T12:00:00Z", need: 2 * time.Hour, want: "2026-12-01T12:00:00Z", wantOK: true},
		{name: "too little left, short window skipped", now: "2026-12-01T13:00:00Z", need: 2 * time.Hour, want: "2026-12-08T10:00:00Z", wantOK: true},
		{name: "short window fits a short operation", now: "2026-12-01T13:30:00Z", need: time.Hour, want: "2026-12-02T20:00:00Z", wantOK: true},
		{name: "closed", now: "2026-11-30T09:00:00Z", need: time.Hour, want: "2026-12-01T10:00:00Z", wantOK: true},
		{name: "never long enough", now: "2026-12-01T11:00:00Z", need: 5 * time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := s.NextFit(utc(tt.now), tt.need)
			require.Equal(t, tt.wantOK, ok)
			if ok {
				assert.Equal(t, utc(tt.want), got.UTC())
			}
		})
	}
}

func TestInvalidWindows(t *testing.T) {
	tests := []struct {
		name string
		w    v1alpha1.UpgradeWindow
		want string
	}{
		{name: "empty", want: "no recurring window and no range"},
		{name: "no days", w: v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("10:00", time.Hour)}}, want: "no days"},
		{name: "unknown day", w: v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("10:00", time.Hour, "Funday")}}, want: `unknown day "Funday"`},
		{name: "bad start", w: v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("24:00", time.Hour, "Monday")}}, want: "not HH:MM"},
		{name: "zero duration", w: v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("10:00", 0, "Monday")}}, want: "more than zero"},
		{name: "longer than a week", w: v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("10:00", 169*time.Hour, "Monday")}}, want: "at most"},
		{name: "range backwards", w: v1alpha1.UpgradeWindow{Ranges: []v1alpha1.WindowRange{span(utc("2026-12-02T00:00:00Z"), utc("2026-12-01T00:00:00Z"))}}, want: "end must be after start"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(time.UTC, &tt.w)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestCompile(t *testing.T) {
	s, err := Compile(nil)
	require.NoError(t, err)
	assert.Nil(t, s, "no window")

	w := v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("10:00", time.Hour, "Monday")}}
	s, err = Compile(&w)
	require.NoError(t, err)
	assert.Equal(t, "UTC", s.Location().String(), "the default time zone")

	w.TimeZone = "Europe/Copenhagen"
	s, err = Compile(&w)
	require.NoError(t, err)
	assert.Equal(t, "Europe/Copenhagen", s.Location().String())

	w.TimeZone = "Mars/Olympus_Mons"
	_, err = Compile(&w)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `unknown time zone "Mars/Olympus_Mons"`)
}
