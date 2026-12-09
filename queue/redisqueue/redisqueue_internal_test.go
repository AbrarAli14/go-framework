package redisqueue

import (
	"testing"
	"time"

	"go.laravel.com/internal/scope"
)

type fakeClock struct {
	clock scope.Clock
}

func (f *fakeClock) Clock() *scope.Clock { return &f.clock }

func TestUnixMilli(t *testing.T) {
	for _, tc := range []struct {
		now   time.Time
		delay time.Duration
		want  string
	}{
		{time.Date(2026, 12, 7, 12, 0, 0, 850_000, time.UTC), 0, "1796644800000"},
		{time.Date(2026, 12, 7, 12, 0, 0, 850_000, time.UTC), 9_999_950_000 * time.Nanosecond, "1796644810001"},
		{time.Date(2026, 12, 7, 12, 0, 0, 200_000, time.UTC), 800 * time.Microsecond, "1796644800001"},
		{time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC), time.Nanosecond, "1796644800001"},
	} {
		var fc fakeClock
		fc.clock.StopAt(tc.now)
		ctx := scope.With(t.Context(), &fc)

		if got := unixMilli(ctx, tc.delay); got != tc.want {
			t.Errorf("unixMilli(%v) at %s = %s, want %s", tc.delay, tc.now.Format(time.RFC3339Nano), got, tc.want)
		}
	}
}
