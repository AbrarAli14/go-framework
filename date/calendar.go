package date

import (
	"context"
	"time"
)

// IsPast reports whether t is earlier than [Now]. It panics if ctx does not
// carry an application scope.
func IsPast(ctx context.Context, t time.Time) bool {
	return t.Before(Now(ctx))
}

// IsFuture reports whether t is later than [Now]. It panics if ctx does not
// carry an application scope.
func IsFuture(ctx context.Context, t time.Time) bool {
	return t.After(Now(ctx))
}

// IsToday reports whether t falls on today's calendar date in t's location. To
// check against a user's local day, convert the timestamp first with
// t.In(location). For calendar dates without a time of day, such as a due date,
// compare a [Date] against [TodayIn] instead. IsToday panics if ctx does not
// carry an application scope.
func IsToday(ctx context.Context, t time.Time) bool {
	return daysFromToday(ctx, t) == 0
}

// IsTomorrow reports whether t falls on tomorrow's calendar date in t's
// location. It panics if ctx does not carry an application scope.
func IsTomorrow(ctx context.Context, t time.Time) bool {
	return daysFromToday(ctx, t) == 1
}

// IsYesterday reports whether t falls on yesterday's calendar date in t's
// location. It panics if ctx does not carry an application scope.
func IsYesterday(ctx context.Context, t time.Time) bool {
	return daysFromToday(ctx, t) == -1
}

// daysFromToday returns how many calendar dates t is after today in t's location.
func daysFromToday(ctx context.Context, t time.Time) int {
	return datesBetween(Now(ctx).In(t.Location()), t)
}

// IsWeekend reports whether t falls on a Saturday or Sunday in t's location.
func IsWeekend(t time.Time) bool {
	return t.Weekday() == time.Saturday || t.Weekday() == time.Sunday
}

// IsWeekday reports whether t falls on Monday through Friday in t's location.
func IsWeekday(t time.Time) bool {
	return !IsWeekend(t)
}

// IsSameDay reports whether a and b fall on the same calendar date in a's
// location.
func IsSameDay(a, b time.Time) bool {
	return datesBetween(a, b.In(a.Location())) == 0
}

// IsBetween reports whether t is between start and end, inclusive of both
// endpoints.
func IsBetween(t, start, end time.Time) bool {
	return !t.Before(start) && !t.After(end)
}

// StartOfDay returns midnight (00:00:00) at the beginning of t's date in t's
// location.
func StartOfDay(t time.Time) time.Time {
	year, month, day := t.Date()

	return time.Date(year, month, day, 0, 0, 0, 0, t.Location())
}

// EndOfDay returns the last nanosecond (23:59:59.999999999) of t's date in t's
// location. Together, [StartOfDay] and EndOfDay form an inclusive range for a
// full calendar day, such as when querying a day's orders.
func EndOfDay(t time.Time) time.Time {
	year, month, day := t.Date()

	return time.Date(year, month, day, 23, 59, 59, 999_999_999, t.Location())
}

// StartOfWeek returns midnight on the Monday that begins t's week in t's
// location.
func StartOfWeek(t time.Time) time.Time {
	year, month, day := t.Date()
	sinceMonday := (int(t.Weekday()) + 6) % 7

	return time.Date(year, month, day-sinceMonday, 0, 0, 0, 0, t.Location())
}

// FirstOfMonth returns midnight on the first day of t's month in t's location.
func FirstOfMonth(t time.Time) time.Time {
	year, month, _ := t.Date()

	return time.Date(year, month, 1, 0, 0, 0, 0, t.Location())
}

// LastOfMonth returns the last nanosecond of the final day of t's month in t's
// location. Together, [FirstOfMonth] and LastOfMonth bound a full calendar
// month.
func LastOfMonth(t time.Time) time.Time {
	year, month, _ := t.Date()

	return EndOfDay(time.Date(year, month+1, 0, 0, 0, 0, 0, t.Location()))
}

// AddMonths shifts t forward (or backward for negative values) by the given
// number of calendar months while preserving its time of day and location. If
// the target month has fewer days than t's day of month, the day is clamped to
// the end of that month. For example, adding 1 month to January 31 returns
// February 28 (or February 29 in a leap year), whereas [time.Time.AddDate]
// overflows into March:
//
//	renewsAt := date.AddMonths(subscription.StartedAt, 1)
func AddMonths(t time.Time, months int) time.Time {
	year, month, day := t.Date()
	hour, minute, second := t.Clock()
	first := time.Date(year, month+time.Month(months), 1, 0, 0, 0, 0, time.UTC)
	last := time.Date(first.Year(), first.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()

	return time.Date(first.Year(), first.Month(), min(day, last), hour, minute, second, t.Nanosecond(), t.Location())
}

// AddYears shifts t forward (or backward for negative values) by the given
// number of calendar years, clamping overflowing days like [AddMonths]. For
// example, adding 1 year to February 29 returns February 28.
func AddYears(t time.Time, years int) time.Time {
	return AddMonths(t, 12*years)
}

// DiffInDays returns the number of whole calendar days from a to b, returning a
// negative count when b is earlier than a. Days are measured in a's location so
// a day ends at the same wall-clock time on the following date, even across a
// 23-hour or 25-hour daylight saving transition. For an exact elapsed duration,
// use b.Sub(a) instead.
func DiffInDays(a, b time.Time) int {
	b = b.In(a.Location())
	days := datesBetween(a, b)
	switch {
	case days > 0 && clock(b) < clock(a):
		days--
	case days < 0 && clock(b) > clock(a):
		days++
	}

	return days
}

// DiffInMonths returns the number of whole calendar months from a to b,
// returning a negative count when b is earlier than a. A month completes on the
// same day and time of the following month, so January 31 to February 28 counts
// as 0 whole months, and January 15 to March 14 counts as 1.
func DiffInMonths(a, b time.Time) int {
	b = b.In(a.Location())
	yearA, monthA, dayA := a.Date()
	yearB, monthB, dayB := b.Date()
	months := (yearB-yearA)*12 + int(monthB-monthA)

	earlierInMonth := dayB < dayA || dayB == dayA && clock(b) < clock(a)
	laterInMonth := dayB > dayA || dayB == dayA && clock(b) > clock(a)
	switch {
	case months > 0 && earlierInMonth:
		months--
	case months < 0 && laterInMonth:
		months++
	}

	return months
}

// datesBetween returns how many dates b's date is after a's, each in its
// own location.
func datesBetween(a, b time.Time) int {
	return int((Of(b).In(time.UTC).Unix() - Of(a).In(time.UTC).Unix()) / (24 * 60 * 60))
}

// clock returns the time of day on t's wall clock.
func clock(t time.Time) time.Duration {
	hour, minute, second := t.Clock()

	return time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute +
		time.Duration(second)*time.Second + time.Duration(t.Nanosecond())
}
