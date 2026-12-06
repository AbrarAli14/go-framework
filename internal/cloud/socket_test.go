package cloud

import (
	"bufio"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSocketReconnectsOnceAfterPeerDisconnect(t *testing.T) {
	dir, err := os.MkdirTemp("", "cloud-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "cloud.sock")

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	received := make(chan string, 4)
	closedFirst := make(chan struct{})
	go func() {
		// Accept the first connection, read one line, then drop it to simulate
		// an idle disconnect or Cloud daemon restart.
		first, err := listener.Accept()
		if err != nil {
			return
		}
		if line, err := bufio.NewReader(first).ReadString('\n'); err == nil {
			received <- line
		}
		_ = first.Close()
		close(closedFirst)

		second, err := listener.Accept()
		if err != nil {
			return
		}
		defer second.Close()
		if line, err := bufio.NewReader(second).ReadString('\n'); err == nil {
			received <- line
		}
	}()

	sock := NewSocket("unix://" + socketPath)
	t.Cleanup(func() { _ = sock.Close() })
	if err := sock.Send([]byte("first\n")); err != nil {
		t.Fatalf("first Send failed: %v", err)
	}
	select {
	case got := <-received:
		if got != "first\n" {
			t.Fatalf("first line = %q, want %q", got, "first\n")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first line")
	}
	<-closedFirst

	if err := sock.Send([]byte("second\n")); err != nil {
		t.Fatalf("second Send failed after peer disconnect: %v", err)
	}
	select {
	case got := <-received:
		if got != "second\n" {
			t.Fatalf("second line = %q, want %q", got, "second\n")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for retried second line")
	}
}
