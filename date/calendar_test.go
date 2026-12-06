package date_test

import (
	"context"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/date"
	"go.laravel.com/laraveltest"
)

func at(t *testing.T, now time.Time) context.Context {
	t.Helper()

	return laraveltest.New(t, laravel.Options{}).TravelTo(now).Context()
}

func chicago(t *testing.T) *time.Location {
	t.Helper()
	location, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Fatal(err)
	}

	return location
}

func TestNowNeedsTheApplication(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("date.Now didn't panic without the application")
		}
	}()

	date.Now(t.Context())
}

func TestChecksAgainstNow(t *testing.T) {
	now := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	ctx := at(t, now)

	if !date.IsPast(ctx, now.Add(-time.Second)) || date.IsPast(ctx, now.Add(time.Second)) {
		t.Error("IsPast is wrong a second either side of now")
	}
	if !date.IsFuture(ctx, now.Add(time.Second)) || date.IsFuture(ctx, now) {
		t.Error("IsFuture is wrong at now and a second after")
	}
}

func TestDayChecksUseTheTimesLocationAtMidnightUTC(t *testing.T) {
	chicago := chicago(t)
	ctx := at(t, time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
	morning := time.Date(1999, 12, 31, 10, 0, 0, 0, chicago)

	if !date.IsToday(ctx, morning) {
		t.Error("December 31 in Chicago isn't today in Chicago")
	}
	if !date.IsYesterday(ctx, morning.UTC()) || date.IsToday(ctx, morning.UTC()) {
		t.Error("December 31 in UTC isn't yesterday in UTC")
	}
	if !date.IsTomorrow(ctx, time.Date(2000, 1, 1, 23, 0, 0, 0, chicago)) {
		t.Error("January 1 in Chicago isn't tomorrow in Chicago")
	}
}

func TestTodayInIsTheDateInTheLocation(t *testing.T) {
	ctx := at(t, time.Date(2000, 1, 1, 3, 0, 0, 0, time.UTC))

	// At 03:00 UTC, it's still December 31 in Chicago.
	if got, want := date.TodayIn(ctx, chicago(t)), (date.Date{Year: 1999, Month: time.December, Day: 31}); got != want {
		t.Errorf("TodayIn(Chicago) = %s, want %s", got, want)
	}
	if got, want := date.TodayIn(ctx, time.UTC), (date.Date{Year: 2000, Month: time.January, Day: 1}); got != want {
		t.Errorf("TodayIn(UTC) = %s, want %s", got, want)
	}
}

func TestWeekends(t *testing.T) {
	saturday := time.Date(2000, 1, 1, 12, 0, 0, 0, time.UTC)
	monday := time.Date(2000, 1, 3, 12, 0, 0, 0, time.UTC)

	if !date.IsWeekend(saturday) || date.IsWeekday(saturday) {
		t.Error("Saturday isn't a weekend day")
	}
	if date.IsWeekend(monday) || !date.IsWeekday(monday) {
		t.Error("Monday isn't a weekday")
	}
}

func TestIsSameDayUsesTheFirstTimesLocation(t *testing.T) {
	inChicago := time.Date(2000, 1, 1, 17, 0, 0, 0, chicago(t))
	inUTC := time.Date(2000, 1, 2, 1, 0, 0, 0, time.UTC)

	if !date.IsSameDay(inChicago, inUTC) {
		t.Error("both are on January 1 in Chicago")
	}
	if date.IsSameDay(inUTC, inChicago) {
		t.Error("they're on January 2 and January 1 in UTC")
	}
}

func TestIsBetweenIncludesBothEnds(t *testing.T) {
	start := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)

	for _, test := range []struct {
		t    time.Time
		want bool
	}{
		{start, true}, {end, true}, {start.Add(time.Minute), true},
		{start.Add(-time.Nanosecond), false}, {end.Add(time.Nanosecond), false},
	} {
		if got := date.IsBetween(test.t, start, end); got != test.want {
			t.Errorf("IsBetween(%v) = %v, want %v", test.t, got, test.want)
		}
	}
}

func TestBoundaries(t *testing.T) {
	chicago := chicago(t)
	wednesday := time.Date(2024, 2, 14, 15, 4, 5, 6, chicago)
	sunday := time.Date(2024, 2, 18, 9, 0, 0, 0, chicago)

	tests := []struct {
		name      string
		got, want time.Time
	}{
		{"StartOfDay", date.StartOfDay(wednesday), time.Date(2024, 2, 14, 0, 0, 0, 0, chicago)},
		{"EndOfDay", date.EndOfDay(wednesday), time.Date(2024, 2, 14, 23, 59, 59, 999_999_999, chicago)},
		{"StartOfWeek", date.StartOfWeek(wednesday), time.Date(2024, 2, 12, 0, 0, 0, 0, chicago)},
		{"StartOfWeek on a Sunday", date.StartOfWeek(sunday), time.Date(2024, 2, 12, 0, 0, 0, 0, chicago)},
		{"FirstOfMonth", date.FirstOfMonth(wednesday), time.Date(2024, 2, 1, 0, 0, 0, 0, chicago)},
		{"LastOfMonth in a leap year", date.LastOfMonth(wednesday), time.Date(2024, 2, 29, 23, 59, 59, 999_999_999, chicago)},
		{"LastOfMonth in December", date.LastOfMonth(time.Date(2024, 12, 5, 0, 0, 0, 0, time.UTC)), time.Date(2024, 12, 31, 23, 59, 59, 999_999_999, time.UTC)},
	}
	for _, test := range tests {
		if !test.got.Equal(test.want) || test.got.Location() != test.want.Location() {
			t.Errorf("%s = %v, want %v", test.name, test.got, test.want)
		}
	}
}

func TestDiffInDaysFollowsTheCalendarAcrossDaylightSaving(t *testing.T) {
	chicago := chicago(t)
	saturdayNoon := time.Date(2024, 3, 9, 12, 0, 0, 0, chicago)
	sundayNoon := time.Date(2024, 3, 10, 12, 0, 0, 0, chicago)

	tests := []struct {
		name string
		a, b time.Time
		want int
	}{
		{"a 23-hour day", saturdayNoon, sundayNoon, 1},
		{"an hour short of a day", saturdayNoon, sundayNoon.Add(-time.Hour), 0},
		{"backward", sundayNoon, saturdayNoon, -1},
		{"backward, an hour short", sundayNoon, saturdayNoon.Add(time.Hour), 0},
		{"in another location", saturdayNoon, sundayNoon.UTC(), 1},
		{"a month", saturdayNoon, saturdayNoon.AddDate(0, 1, 0), 31},
		{"the same day", saturdayNoon, saturdayNoon.Add(11 * time.Hour), 0},
	}
	for _, test := range tests {
		if got := date.DiffInDays(test.a, test.b); got != test.want {
			t.Errorf("%s: DiffInDays = %d, want %d", test.name, got, test.want)
		}
	}
}

func TestDiffInMonths(t *testing.T) {
	at := func(month time.Month, day, hour int) time.Time {
		return time.Date(2024, month, day, hour, 0, 0, 0, time.UTC)
	}

	tests := []struct {
		a, b time.Time
		want int
	}{
		{at(1, 31, 12), at(2, 29, 12), 0},
		{at(1, 31, 12), at(3, 1, 12), 1},
		{at(1, 15, 12), at(3, 14, 12), 1},
		{at(1, 15, 12), at(3, 15, 12), 2},
		{at(1, 15, 12), at(2, 15, 11), 0},
		{at(3, 15, 12), at(1, 16, 12), -1},
		{at(3, 15, 12), at(1, 15, 12), -2},
		{at(1, 15, 12), time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC), 12},
	}
	for _, test := range tests {
		if got := date.DiffInMonths(test.a, test.b); got != test.want {
			t.Errorf("DiffInMonths(%v, %v) = %d, want %d", test.a, test.b, got, test.want)
		}
	}
}

func TestAddMonthsKeepsTheEndOfTheMonth(t *testing.T) {
	loc := chicago(t)
	tests := []struct {
		from   time.Time
		months int
		want   time.Time
	}{
		{time.Date(2026, 1, 31, 9, 30, 0, 0, loc), 1, time.Date(2026, 2, 28, 9, 30, 0, 0, loc)},
		{time.Date(2028, 1, 31, 9, 30, 0, 0, loc), 1, time.Date(2028, 2, 29, 9, 30, 0, 0, loc)},
		{time.Date(2026, 3, 31, 9, 30, 0, 0, loc), -1, time.Date(2026, 2, 28, 9, 30, 0, 0, loc)},
		{time.Date(2026, 11, 15, 9, 30, 0, 0, loc), 3, time.Date(2027, 2, 15, 9, 30, 0, 0, loc)},
		{time.Date(2026, 5, 31, 9, 30, 0, 0, loc), 13, time.Date(2027, 6, 30, 9, 30, 0, 0, loc)},
	}
	for _, test := range tests {
		if got := date.AddMonths(test.from, test.months); !got.Equal(test.want) || got.Location() != loc {
			t.Errorf("AddMonths(%s, %d) = %s, want %s", test.from, test.months, got, test.want)
		}
	}

	leap := time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC)
	if got := date.AddYears(leap, 1); !got.Equal(time.Date(2029, 2, 28, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("a year after February 29 is %s, want February 28", got)
	}
}
