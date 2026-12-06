package schedule

import (
	"testing"
	"time"
)

func at(text string) time.Time {
	t, err := time.Parse("2006-01-02 15:04 MST", text)
	if err != nil {
		panic(err)
	}

	return t
}

func TestExpressionsMatchTheirMinutes(t *testing.T) {
	tests := []struct {
		expression string
		time       string
		want       bool
	}{
		{"*/15 * * * *", "2026-10-05 13:45 UTC", true},
		{"*/15 * * * *", "2026-10-05 13:46 UTC", false},
		{"5-20/5 * * * *", "2026-10-05 13:20 UTC", true},
		{"5-20/5 * * * *", "2026-10-05 13:25 UTC", false},
		{"10/20 * * * *", "2026-10-05 13:50 UTC", true},
		{"10/20 * * * *", "2026-10-05 13:00 UTC", false},
		{"0 8-17 * * MON-FRI", "2026-10-09 17:00 UTC", true}, // a Friday
		{"0 8-17 * * MON-FRI", "2026-10-10 12:00 UTC", false},
		{"0 0 * JAN,jul *", "2026-07-01 00:00 UTC", true},
		{"0 0 * * 7", "2026-10-04 00:00 UTC", true}, // a Sunday
		{"0 0 * * 0", "2026-10-04 00:00 UTC", true},
		// Both day fields restricted: either one matches.
		{"0 0 1 * MON", "2026-10-05 00:00 UTC", true},
		{"0 0 1 * MON", "2026-10-01 00:00 UTC", true}, // a Thursday
		{"0 0 1 * MON", "2026-10-06 00:00 UTC", false},
		// One day field restricted: both must match.
		{"0 0 * * MON", "2026-10-01 00:00 UTC", false},
		{"0 15 L * *", "2026-02-28 15:00 UTC", true},
		{"0 15 L * *", "2028-02-28 15:00 UTC", false}, // a leap year
		{"0 15 L * *", "2028-02-29 15:00 UTC", true},
		{"0 15 1,L * *", "2026-03-01 15:00 UTC", true},
	}
	for _, test := range tests {
		e, err := parseExpression(test.expression)
		if err != nil {
			t.Fatalf("%s: %v", test.expression, err)
		}
		if got := e.matches(at(test.time)); got != test.want {
			t.Errorf("%s matched %s: %t, want %t", test.expression, test.time, got, test.want)
		}
	}
}

func TestExpressionsFindTheirNextMinute(t *testing.T) {
	tests := []struct {
		expression string
		after      string
		want       string
	}{
		{"* * * * *", "2026-10-05 13:45 UTC", "2026-10-05 13:46 UTC"},
		{"30 2 * * *", "2026-10-05 13:45 UTC", "2026-10-06 02:30 UTC"},
		{"0 0 1 1 *", "2026-10-05 13:45 UTC", "2027-01-01 00:00 UTC"},
		{"0 15 L * *", "2026-02-10 00:00 UTC", "2026-02-28 15:00 UTC"},
		{"0 0 29 2 *", "2026-03-01 00:00 UTC", "2028-02-29 00:00 UTC"},
		{"0 0 29 2 *", "2024-02-29 00:00 UTC", "2028-02-29 00:00 UTC"},
	}
	for _, test := range tests {
		e, err := parseExpression(test.expression)
		if err != nil {
			t.Fatalf("%s: %v", test.expression, err)
		}
		got, ok := e.next(at(test.after))
		if !ok || !got.Equal(at(test.want)) {
			t.Errorf("%s after %s: %s, %t, want %s", test.expression, test.after, got, ok, test.want)
		}
	}

	february30, _ := parseExpression("0 0 30 2 *")
	if got, ok := february30.next(at("2026-01-01 00:00 UTC")); ok {
		t.Errorf("February 30 ran next at %s", got)
	}
}

func TestExpressionsThatArentValid(t *testing.T) {
	for _, expression := range []string{"* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "* * * * 8", "*/0 * * * *", "20-10 * * * *", "* * * FOO *"} {
		if _, err := parseExpression(expression); err == nil {
			t.Errorf("%q parsed", expression)
		}
	}
}

func TestSubMinuteTaskNextRespectsCronSchedule(t *testing.T) {
	task := newTask(runFunc, "ping").EveryFiveSeconds().Weekdays()
	tests := []struct {
		name  string
		after time.Time
		want  time.Time
	}{
		{
			name:  "within same minute",
			after: time.Date(2026, time.October, 9, 12, 0, 20, 0, time.UTC),
			want:  time.Date(2026, time.October, 9, 12, 0, 25, 0, time.UTC),
		},
		{
			name:  "across matching minute boundary",
			after: time.Date(2026, time.October, 9, 12, 0, 55, 0, time.UTC),
			want:  time.Date(2026, time.October, 9, 12, 1, 0, 0, time.UTC),
		},
		{
			name:  "across non-matching minute boundary",
			after: time.Date(2026, time.October, 9, 23, 59, 55, 0, time.UTC),
			want:  time.Date(2026, time.October, 12, 0, 0, 0, 0, time.UTC),
		},
	}
	for _, test := range tests {
		got, ok := task.next(test.after)
		if !ok || !got.Equal(test.want) {
			t.Errorf("%s: next(%s) = %s, %t, want %s", test.name, test.after, got, ok, test.want)
		}
	}
}
