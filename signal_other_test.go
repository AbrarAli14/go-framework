//go:build !unix

package laravel

import (
	"os"
	"testing"
)

// requireProcessSignals skips t on platforms that cannot send POSIX signals
// to the current process (such as Windows, which lacks syscall.Kill).
func requireProcessSignals(t *testing.T) func(os.Signal) {
	t.Helper()
	t.Skip("sending POSIX signals to the current process requires a Unix OS")

	return nil
}
