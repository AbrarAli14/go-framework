//go:build unix

package laravel

import (
	"os"
	"syscall"
	"testing"
)

// requireProcessSignals returns a helper that delivers sig to the current
// process.
func requireProcessSignals(t *testing.T) func(os.Signal) {
	t.Helper()

	return func(sig os.Signal) {
		t.Helper()
		number, ok := sig.(syscall.Signal)
		if !ok {
			t.Fatalf("unexpected signal type %T", sig)
		}
		if err := syscall.Kill(os.Getpid(), number); err != nil {
			t.Fatal(err)
		}
	}
}
