package schedule

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// An expression is a parsed five-field cron expression. Each field is a set
// of the values it matches, as bits.
type expression struct {
	minute, hour, day, month, weekday uint64
	// lastDay matches the month's last day, as L in the day field does.
	lastDay bool
	// anyDay and anyWeekday report a field that is *. When both day
	// fields are restricted, a day that matches either one matches, as
	// cron reads them.
	anyDay, anyWeekday bool
}

type field struct {
	name     string
	min, max int
	names    []string
}

var fields = [5]field{
	{name: "minute", min: 0, max: 59},
	{name: "hour", min: 0, max: 23},
	{name: "day of the month", min: 1, max: 31},
	{name: "month", min: 1, max: 12, names: []string{"JAN", "FEB", "MAR", "APR", "MAY", "JUN", "JUL", "AUG", "SEP", "OCT", "NOV", "DEC"}},
	{name: "day of the week", min: 0, max: 7, names: []string{"SUN", "MON", "TUE", "WED", "THU", "FRI", "SAT"}},
}

// parseExpression parses five fields that support *, lists, ranges, steps,
// month and weekday names, and L for the month's last day.
func parseExpression(text string) (expression, error) {
	parts, err := splitFields(text)
	if err != nil {
		return expression{}, err
	}

	var e expression
	sets := [5]*uint64{&e.minute, &e.hour, &e.day, &e.month, &e.weekday}
	for i, part := range parts {
		if i == 2 {
			var last bool
			part, last = withoutLast(part)
			e.lastDay = last
			if part == "" {
				continue
			}
		}
		set, err := fields[i].parse(part)
		if err != nil {
			return expression{}, fmt.Errorf("the cron expression %q: %w", text, err)
		}
		*sets[i] = set
	}
	// Sunday is 0 and 7.
	if e.weekday&(1<<7) != 0 {
		e.weekday |= 1
	}
	e.anyDay, e.anyWeekday = parts[2] == "*", parts[4] == "*"

	return e, nil
}

func splitFields(text string) ([]string, error) {
	parts := strings.Fields(text)
	if len(parts) != 5 {
		return nil, fmt.Errorf("the cron expression %q needs five fields, such as */5 8-17 * * MON-FRI", text)
	}

	return parts, nil
}

// withoutLast takes L out of a day field's list.
func withoutLast(part string) (string, bool) {
	var kept []string
	last := false
	for item := range strings.SplitSeq(part, ",") {
		if strings.EqualFold(item, "L") {
			last = true
			continue
		}
		kept = append(kept, item)
	}

	return strings.Join(kept, ","), last
}

func (f field) parse(part string) (uint64, error) {
	var set uint64
	for item := range strings.SplitSeq(part, ",") {
		span, stepText, stepped := strings.Cut(item, "/")
		step := 1
		if stepped {
			n, err := strconv.Atoi(stepText)
			if err != nil || n < 1 {
				return 0, fmt.Errorf("the %s step %q isn't a whole number above zero", f.name, stepText)
			}
			step = n
		}

		low, high := f.min, f.max
		switch from, to, ranged := strings.Cut(span, "-"); {
		case span == "*":
		case ranged:
			var err error
			if low, err = f.value(from); err != nil {
				return 0, err
			}
			if high, err = f.value(to); err != nil {
				return 0, err
			}
			if low > high {
				return 0, fmt.Errorf("the %s range %q runs backward", f.name, span)
			}
		default:
			var err error
			if low, err = f.value(span); err != nil {
				return 0, err
			}
			if !stepped {
				high = low
			}
		}

		for v := low; v <= high; v += step {
			set |= 1 << v
		}
	}

	return set, nil
}

func (f field) value(text string) (int, error) {
	for i, name := range f.names {
		if strings.EqualFold(text, name) {
			return i + f.min, nil
		}
	}
	n, err := strconv.Atoi(text)
	if err != nil || n < f.min || n > f.max {
		return 0, fmt.Errorf("the %s %q isn't from %d to %d", f.name, text, f.min, f.max)
	}

	return n, nil
}

// matches reports whether the expression runs in the UTC minute t falls in.
func (e expression) matches(t time.Time) bool {
	return has(e.minute, t.Minute()) && has(e.hour, t.Hour()) && has(e.month, int(t.Month())) && e.matchesDay(t)
}

func (e expression) matchesDay(t time.Time) bool {
	day := has(e.day, t.Day()) || e.lastDay && t.AddDate(0, 0, 1).Day() == 1
	weekday := has(e.weekday, int(t.Weekday()))
	if e.anyDay || e.anyWeekday {
		return day && weekday
	}

	return day || weekday
}

func has(set uint64, v int) bool {
	return set&(1<<v) != 0
}

// next returns the first UTC minute after t that the expression runs in, or
// false when there's none in the next four years, such as for February 30.
func (e expression) next(t time.Time) (time.Time, bool) {
	end := t.AddDate(4, 0, 0)
	if end.Day() != t.Day() {
		end = end.AddDate(0, 0, -1) // Clamp February 29 to February 28 in a non-leap year.
	}
	t = t.Truncate(time.Minute).Add(time.Minute)
	for !t.After(end) {
		switch {
		case !has(e.month, int(t.Month())):
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		case !e.matchesDay(t):
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
		case !has(e.hour, t.Hour()):
			t = t.Truncate(time.Hour).Add(time.Hour)
		case !has(e.minute, t.Minute()):
			t = t.Add(time.Minute)
		default:
			return t, true
		}
	}

	return time.Time{}, false
}
