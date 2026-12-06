package rule

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"
	_ "time/tzdata" // Timezone works on servers without a zoneinfo database.

	"go.laravel.com/date"
	"go.laravel.com/internal/datetime"
	"go.laravel.com/validation"
)

var (
	// Date requires a valid calendar date with a four-digit year, such as
	// "2026-02-28".
	Date = Check{name: "date", passes: func(f validation.Field) bool {
		_, ok := calendar(f.Value)
		return ok
	}}
	// DateTime requires an RFC 3339 timestamp with seconds and a UTC offset,
	// such as "2026-02-28T09:30:00Z".
	DateTime = Check{name: "date", passes: func(f validation.Field) bool {
		_, ok := instant(f.Value)
		return ok
	}}
	// Timezone requires a valid IANA time zone name, such as "America/Chicago".
	// Empty strings and "Local" fail.
	Timezone = Check{name: "timezone", passes: func(f validation.Field) bool {
		name, ok := stringValue(f.Value)
		if !ok || name == "" || name == "Local" {
			return false
		}
		_, err := time.LoadLocation(name)
		return err == nil
	}}

	// AfterToday requires a date strictly after today. Today is determined from
	// [date.Now] in UTC, and timestamps are compared by their UTC calendar date.
	AfterToday = today("after_today", func(order int) bool { return order > 0 })
	// TodayOrAfter requires today's date or a later date.
	TodayOrAfter = today("today_or_after", func(order int) bool { return order >= 0 })
	// BeforeToday requires a date strictly before today.
	BeforeToday = today("before_today", func(order int) bool { return order < 0 })
	// TodayOrBefore requires today's date or an earlier date.
	TodayOrBefore = today("today_or_before", func(order int) bool { return order <= 0 })
)

// DateFormat requires text that matches at least one Go time layout (as used
// by [time.Parse]) exactly. For example, DateFormat("02/01/2006") accepts
// "29/02/2024" and rejects "29/02/2023" and "1/02/2024".
func DateFormat(layouts ...string) Check {
	return Check{
		name: "date_format",
		passes: func(f validation.Field) bool {
			text, ok := stringValue(f.Value)
			if !ok {
				return false
			}
			for _, layout := range layouts {
				if t, err := time.Parse(layout, text); err == nil && t.Format(layout) == text {
					return true
				}
			}
			return false
		},
		replace: fixed(map[string]string{"format": strings.Join(layouts, ", ")}),
	}
}

// After requires a date or timestamp strictly after other, which may be a
// pointer to another field on the form (such as &f.StartsOn), a [date.Date],
// or a [time.Time]. Both values must be calendar dates (as accepted by [Date])
// or both must be timestamps (as accepted by [DateTime]), with timestamps
// compared by instant.
//
// After panics if other is nil, a nil pointer, a zero or invalid date/time, or
// another unsupported type.
func After(other any) Check {
	return dated("after", other, func(order int) bool { return order > 0 })
}

// AfterOrEqual requires a date or timestamp on or after other, which may be a
// pointer to another field on the form, a [date.Date], or a [time.Time].
func AfterOrEqual(other any) Check {
	return dated("after_or_equal", other, func(order int) bool { return order >= 0 })
}

// Before requires a date or timestamp strictly before other, which may be a
// pointer to another field on the form, a [date.Date], or a [time.Time].
func Before(other any) Check {
	return dated("before", other, func(order int) bool { return order < 0 })
}

// BeforeOrEqual requires a date or timestamp on or before other, which may be a
// pointer to another field on the form, a [date.Date], or a [time.Time].
func BeforeOrEqual(other any) Check {
	return dated("before_or_equal", other, func(order int) bool { return order <= 0 })
}

// DateEquals requires the same date or timestamp as other, which may be a
// pointer to another field on the form, a [date.Date], or a [time.Time].
func DateEquals(other any) Check {
	return dated("date_equals", other, func(order int) bool { return order == 0 })
}

type moment struct {
	t       time.Time
	instant bool
}

func parseMoment(value any) (moment, bool) {
	if t, ok := calendar(value); ok {
		return moment{t: t}, true
	}
	t, ok := instant(value)

	return moment{t: t, instant: true}, ok
}

// dated returns a rule that compares a field's moment with another field's or
// with a fixed date.Date or time.Time. A field that isn't a date or a timestamp
// fails, with the rule's own message, as in Laravel.
func dated(name string, other any, passes func(order int) bool) Check {
	switch target := other.(type) {
	case date.Date:
		t, ok := calendar(target)
		if !ok {
			panic(fmt.Sprintf("validation: rule.%s requires a valid date.Date (pass &f.Field to compare against another field)", name))
		}
		label := target.String()

		return fixedDated(name, moment{t: t}, label, passes)
	case time.Time:
		if target.IsZero() {
			panic(fmt.Sprintf("validation: rule.%s requires a non-zero time.Time (pass &f.Field to compare against another field)", name))
		}
		layout := time.RFC3339
		if target.Nanosecond() != 0 {
			layout = time.RFC3339Nano
		}

		return fixedDated(name, moment{t: target, instant: true}, target.Format(layout), passes)
	}

	rv := reflect.ValueOf(other)
	if !rv.IsValid() || rv.Kind() != reflect.Pointer || rv.IsNil() {
		panic(fmt.Sprintf("validation: rule.%s takes a field pointer, date.Date, or time.Time, not %T", name, other))
	}

	return Check{
		name:     name,
		otherPtr: other,
		passesRef: func(f validation.Field, otherPath string) bool {
			value, ok := parseMoment(f.Value)
			limit, otherOK := parseMoment(f.Other(otherPath).Value)
			return ok && otherOK && limit.instant == value.instant && passes(value.t.Compare(limit.t))
		},
		replaceRef: func(f validation.Field, otherPath string) map[string]string {
			label := f.Other(otherPath).Label()
			return map[string]string{"date": label, "other": label}
		},
	}
}

func fixedDated(name string, limit moment, label string, passes func(order int) bool) Check {
	return Check{
		name: name,
		passes: func(f validation.Field) bool {
			value, ok := parseMoment(f.Value)
			return ok && limit.instant == value.instant && passes(value.t.Compare(limit.t))
		},
		replace: fixed(map[string]string{"date": label, "other": label}),
	}
}

func today(name string, passes func(order int) bool) Check {
	return Check{
		name: name,
		passesCtx: func(ctx context.Context, f validation.Field) bool {
			value, ok := parseMoment(f.Value)
			return ok && passes(strings.Compare(value.t.UTC().Format(time.DateOnly), date.Now(ctx).UTC().Format(time.DateOnly)))
		},
	}
}

func calendar(value any) (time.Time, bool) {
	if d, ok := value.(date.Date); ok {
		return datetime.Date(d.String())
	}
	text, ok := stringValue(value)
	if !ok {
		return time.Time{}, false
	}

	return datetime.Date(text)
}

func instant(value any) (time.Time, bool) {
	if t, ok := value.(time.Time); ok {
		return t, true
	}
	text, ok := stringValue(value)
	if !ok {
		return time.Time{}, false
	}

	return datetime.Time(text)
}
