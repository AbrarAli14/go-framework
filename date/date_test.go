package date_test

import (
	"testing"
	"time"

	"go.laravel.com/date"
)

func TestForHumans(t *testing.T) {
	now := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	ctx := at(t, now)
	tests := map[time.Duration]string{
		0:                            "just now",
		-61 * time.Second:            "1 minute ago",
		-3 * time.Minute:             "3 minutes ago",
		2*time.Hour + 30*time.Minute: "in 2 hours",
		-25 * time.Hour:              "1 day ago",
		-9 * 24 * time.Hour:          "1 week ago",
		-45 * 24 * time.Hour:         "1 month ago",
		-400 * 24 * time.Hour:        "1 year ago",
	}
	for offset, want := range tests {
		if got := date.ForHumans(ctx, now.Add(offset)); got != want {
			t.Errorf("ForHumans(now%+v) = %q, want %q", offset, got, want)
		}
	}
}

func TestCompactForHumans(t *testing.T) {
	now := time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)
	ctx := at(t, now)
	tests := map[time.Time]string{
		now.Add(500 * time.Millisecond):          "just now",
		now.Add(-4*time.Minute - 30*time.Second): "4m ago",
		now.Add(2*time.Hour + 45*time.Minute):    "in 2h",
		now.AddDate(0, -1, 0):                    "1mo ago",
		now.AddDate(0, -1, 0).Add(time.Second):   "4w ago",
	}
	for then, want := range tests {
		if got := date.CompactForHumans(ctx, then); got != want {
			t.Errorf("CompactForHumans(%s) = %q, want %q", then, got, want)
		}
	}
}

func TestForHumansFollowsTheCalendar(t *testing.T) {
	now := time.Date(2026, 10, 5, 14, 30, 0, 0, time.UTC)
	ctx := at(t, now)
	tests := []struct {
		then time.Time
		want string
	}{
		// 30 days is under a calendar month, so it reads in weeks.
		{now.AddDate(0, 0, 30), "in 4 weeks"},
		{now.AddDate(0, 0, -29), "4 weeks ago"},
		{time.Date(2026, 9, 5, 14, 30, 0, 0, time.UTC), "1 month ago"},
		// A second short of the same time next month isn't a month.
		{time.Date(2026, 11, 5, 14, 29, 59, 0, time.UTC), "in 4 weeks"},
		{time.Date(2025, 10, 5, 14, 30, 0, 0, time.UTC), "1 year ago"},
		{time.Date(2025, 10, 6, 0, 0, 0, 0, time.UTC), "11 months ago"},
		{now.Add(-23 * time.Hour), "23 hours ago"},
		{now.Add(-59 * time.Second), "59 seconds ago"},
		{now.Add(500 * time.Millisecond), "just now"},
	}
	for _, test := range tests {
		if got := date.ForHumans(ctx, test.then); got != test.want {
			t.Errorf("ForHumans(%s) = %q, want %q", test.then, got, test.want)
		}
	}

	february := at(t, time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC))
	if got := date.ForHumans(february, time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC)); got != "1 month ago" {
		t.Errorf("February 1 from March 1 is %q, want 1 month ago", got)
	}
}

func TestDurationForHumans(t *testing.T) {
	tests := map[time.Duration]string{
		0:                      "less than a second",
		999 * time.Millisecond: "less than a second",
		45 * time.Second:       "45 seconds",
		61 * time.Second:       "1 minute",
		-4 * time.Minute:       "4 minutes",
		90 * time.Minute:       "1 hour",
		15 * 24 * time.Hour:    "2 weeks",
	}
	for d, want := range tests {
		if got := date.DurationForHumans(d); got != want {
			t.Errorf("DurationForHumans(%v) = %q, want %q", d, got, want)
		}
	}
}
