package terminal

import (
	"os"
	"testing"
	"time"
)

func TestElapsedShowsTheTwoLargestUnitsFromAMinute(t *testing.T) {
	for d, want := range map[time.Duration]string{
		1500 * time.Microsecond:                                "1.5ms",
		999 * time.Millisecond:                                 "999.0ms",
		1250 * time.Millisecond:                                "1.25s",
		59*time.Second + 990*time.Millisecond:                  "59.99s",
		time.Minute:                                            "1m",
		time.Minute + 5*time.Second + 900*time.Millisecond:     "1m 5s",
		3*time.Minute + 400*time.Millisecond:                   "3m",
		2*time.Hour + 15*time.Minute + 59*time.Second:          "2h 15m",
		2*time.Hour + 30*time.Second:                           "2h",
		time.Hour + 59*time.Second:                             "1h",
		59*time.Minute + 59*time.Second + 900*time.Millisecond: "59m 59s",
		24*time.Hour - time.Second:                             "23h 59m",
		24 * time.Hour:                                         "1d",
		4*24*time.Hour + 6*time.Hour + 7*time.Minute:           "4d 6h",
	} {
		if got := Elapsed(d); got != want {
			t.Errorf("Elapsed(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestDevNullIsNotATerminal(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("NO_COLOR", "")

	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()

	if IsTerminal(null) {
		t.Error("IsTerminal(os.DevNull) = true, want false")
	}
	if got := Detect(null); got != Plain {
		t.Errorf("Detect(os.DevNull) = %v, want Plain", got)
	}
}
