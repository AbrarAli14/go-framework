package web

import "time"

// ShortenBodyDrain sets how long the server waits for an unread body, for the
// duration of a test.
func ShortenBodyDrain(drain time.Duration) (restore func()) {
	old := bodyDrainTimeout
	bodyDrainTimeout = drain

	return func() { bodyDrainTimeout = old }
}
