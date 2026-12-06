//go:build unix

package process_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/process"
)

func runner(t *testing.T) *process.Runner {
	return process.New(process.Options{BasePath: t.TempDir()})
}

func TestRunPassesEachArgumentAsWritten(t *testing.T) {
	res, err := runner(t).Run(t.Context(), "printf", "%s|", "two words", "it's", "$HOME")
	if err != nil {
		t.Fatal(err)
	}

	want := &process.Result{Command: `printf '%s|' 'two words' 'it'"'"'s' '$HOME'`, Output: "two words|it's|$HOME|"}
	if diff := cmp.Diff(want, res); diff != "" {
		t.Error(diff)
	}
}

func TestAFailedExitIsAResultUnlessEnsured(t *testing.T) {
	script := "echo Importing...; echo 'No such file' >&2; exit 3"

	res, err := runner(t).Shell(t.Context(), script)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || !res.Failed() || res.ErrorOutput != "No such file\n" {
		t.Errorf("got %+v", res)
	}

	res, err = runner(t).EnsureSuccessful().Shell(t.Context(), script)
	var failed *process.ExitError
	if res != nil || !errors.As(err, &failed) || failed.Result.ExitCode != 3 {
		t.Fatalf("got %v, %v", res, err)
	}
	want := "process: `" + script + "` failed with exit code 3\n\nOutput:\nImporting...\n\nError output:\nNo such file"
	if err.Error() != want {
		t.Errorf("got %q, want %q", err.Error(), want)
	}
}

func TestErrorsShowTheEndOfLongOutput(t *testing.T) {
	err := (&process.Result{Command: "bash import.sh", ExitCode: 1, Output: "é" + strings.Repeat("a", 1999)}).EnsureSuccessful()

	if want := "\n\nOutput:\n…" + strings.Repeat("a", 1999); !strings.HasSuffix(err.Error(), want) {
		t.Errorf("got %q", err.Error())
	}
}

func TestAMissingProgramFailsToStart(t *testing.T) {
	_, err := runner(t).Run(t.Context(), "laravel-no-such-program", "--version")

	var start *process.StartError
	if !errors.As(err, &start) || !errors.Is(err, exec.ErrNotFound) || start.Command != "laravel-no-such-program --version" {
		t.Errorf("got %v", err)
	}

	_, err = runner(t).Run(t.Context(), "node report.js")
	if !strings.Contains(err.Error(), `pass each argument separately, as in Run(ctx, "node", "report.js")`) {
		t.Errorf("got %v", err)
	}
}

func TestDirIsRelativeToTheBasePath(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(base, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := process.New(process.Options{BasePath: base})

	for dir, want := range map[string]string{"": base, "scripts": filepath.Join(base, "scripts"), "/": "/"} {
		res, err := runner.Dir(dir).Run(t.Context(), "pwd", "-P")
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(res.Output); got != want {
			t.Errorf("Dir(%q) ran in %s, want %s", dir, got, want)
		}
	}
}

func TestEnvironment(t *testing.T) {
	t.Setenv("LARAVEL_INHERITED", "inherited")
	t.Setenv("LARAVEL_SECRET", "secret")
	printenv := "echo ${LARAVEL_INHERITED-unset} ${LARAVEL_SECRET-unset} ${IMPORT_PATH-unset}"
	base := runner(t).Env("IMPORT_PATH", "storage/imports")
	unset := base.UnsetEnv("LARAVEL_SECRET")

	for runner, want := range map[*process.Runner]string{
		unset:                                "inherited unset storage/imports\n",
		unset.Env("LARAVEL_SECRET", "again"): "inherited again storage/imports\n",
		base:                                 "inherited secret storage/imports\n",
	} {
		res, err := runner.Shell(t.Context(), printenv)
		if err != nil || res.Output != want {
			t.Errorf("got %v, %v, want %q", res, err, want)
		}
	}

	res, err := runner(t).WithoutInheritingEnv().Env("NODE_ENV", "production").Run(t.Context(), "/usr/bin/env")
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "NODE_ENV=production\n" {
		t.Errorf("got %q", res.Output)
	}
}

func TestInput(t *testing.T) {
	res, err := runner(t).Input("Taylor\nAbigail\n").Run(t.Context(), "wc", "-l")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(res.Output) != "2" {
		t.Errorf("got %q", res.Output)
	}

	res, err = runner(t).Timeout(5*time.Second).Run(t.Context(), "cat")
	if err != nil || res.Output != "" {
		t.Errorf("without input, cat got %v, %v", res, err)
	}
}

func TestATimeoutKillsTheProcessAndWhatItStarted(t *testing.T) {
	started := time.Now()
	_, err := runner(t).Timeout(300*time.Millisecond).Shell(t.Context(), "sleep 30 & echo $!; wait")

	var timedOut *process.TimeoutError
	if !errors.As(err, &timedOut) || timedOut.Idle || timedOut.Timeout != 300*time.Millisecond || timedOut.Result.ExitCode != -1 {
		t.Fatalf("got %v", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Errorf("the run took %s", elapsed)
	}
	if !strings.Contains(err.Error(), "ran past its timeout of 300ms and was killed") {
		t.Errorf("got %q", err)
	}
	assertGone(t, timedOut.Result.Output)
}

func TestAnIdleTimeoutResetsOnOutput(t *testing.T) {
	res, err := runner(t).Timeout(0).IdleTimeout(400*time.Millisecond).Shell(t.Context(), "for i in 1 2 3 4 5 6; do echo $i; sleep 0.1; done")
	if err != nil {
		t.Fatalf("a process that writes every 100ms was killed: %v", err)
	}
	if res.Output != "1\n2\n3\n4\n5\n6\n" {
		t.Errorf("got %q", res.Output)
	}

	_, err = runner(t).Timeout(0).IdleTimeout(200*time.Millisecond).Shell(t.Context(), "echo started; sleep 30")
	var timedOut *process.TimeoutError
	if !errors.As(err, &timedOut) || !timedOut.Idle || timedOut.Result.Output != "started\n" {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(err.Error(), "wrote no output for 200ms") {
		t.Errorf("got %q", err)
	}
}

func TestTheEndOfTheContextKillsTheProcess(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	_, err := runner(t).Run(ctx, "sleep", "30")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}

	_, err = runner(t).Run(ctx, "true")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a process started after its context ended got %v", err)
	}
}

func TestAContextEndedWithACauseKillsTheProcessWithBoth(t *testing.T) {
	slow := errors.New("routing: GET /probe took longer than 200ms to answer")
	ctx, cancel := context.WithCancelCause(t.Context())
	time.AfterFunc(200*time.Millisecond, func() { cancel(slow) })

	_, err := runner(t).Run(ctx, "sleep", "30")
	if !errors.Is(err, context.Canceled) || !errors.Is(err, slow) {
		t.Errorf("got %v, want it to match context.Canceled and the cause", err)
	}
	if want := "process: `sleep 30` was stopped because its context ended: " + slow.Error(); err.Error() != want {
		t.Errorf("message = %q, want %q", err, want)
	}

	_, err = runner(t).Run(ctx, "true")
	if !errors.Is(err, context.Canceled) || !errors.Is(err, slow) {
		t.Errorf("a process started after its context ended got %v", err)
	}
}

func TestARunDoesntWaitForProgramsLeftInTheBackground(t *testing.T) {
	started := time.Now()
	res, err := runner(t).Shell(t.Context(), "sleep 3 & echo started")
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "started\n" {
		t.Errorf("got %q", res.Output)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("the run waited %s for the background program", elapsed)
	}
}

func TestWritersReceiveOutputAsItsWritten(t *testing.T) {
	var out, errOut bytes.Buffer
	running, err := runner(t).Stdout(&out).Stderr(&errOut).Quietly().StartShell(t.Context(), "echo building; echo warning >&2; sleep 0.3; echo built")
	if err != nil {
		t.Fatal(err)
	}

	if !running.WaitUntil(t.Context(), func(chunk string) bool { return strings.Contains(chunk, "warning") }) {
		t.Fatal("the warning never arrived")
	}
	select {
	case <-running.Done():
		t.Error("the warning arrived only once the process finished")
	default:
	}

	res, err := running.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != "building\nbuilt\n" || errOut.String() != "warning\n" {
		t.Errorf("the writers got %q and %q", out.String(), errOut.String())
	}
	if res.Output != "" || res.ErrorOutput != "" {
		t.Errorf("a quiet result kept %q and %q", res.Output, res.ErrorOutput)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestAFailedWriteFailsTheRunOnceTheProcessFinishes(t *testing.T) {
	_, err := runner(t).Stdout(failingWriter{}).Shell(t.Context(), "echo a; touch finished")
	if err == nil || !strings.Contains(err.Error(), "can't write the output of `echo a; touch finished`: disk full") {
		t.Fatalf("got %v", err)
	}
}

func TestWaitUntilSeesOutputFromTheStart(t *testing.T) {
	running, err := runner(t).Timeout(0).StartShell(t.Context(), "echo Listening on 13714; sleep 30")
	if err != nil {
		t.Fatal(err)
	}
	defer running.Stop(0)
	time.Sleep(200 * time.Millisecond)

	if !running.WaitUntil(t.Context(), func(chunk string) bool { return strings.Contains(chunk, "Listening") }) {
		t.Error("output written before WaitUntil didn't match")
	}

	exiting, err := runner(t).StartShell(t.Context(), "echo Starting; exit 1")
	if err != nil {
		t.Fatal(err)
	}
	if exiting.WaitUntil(t.Context(), func(chunk string) bool { return strings.Contains(chunk, "Listening") }) {
		t.Error("a process that exited matched")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if running.WaitUntil(ctx, func(string) bool { return false }) {
		t.Error("WaitUntil matched after its context ended")
	}
}

func TestStopLetsAProcessCleanUp(t *testing.T) {
	running, err := runner(t).Timeout(0).StartShell(t.Context(), "trap 'echo cleaned up; exit 0' TERM; echo ready; while true; do sleep 0.05; done")
	if err != nil {
		t.Fatal(err)
	}
	running.WaitUntil(t.Context(), func(chunk string) bool { return strings.Contains(chunk, "ready") })

	res, err := running.Stop(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || res.Output != "ready\ncleaned up\n" {
		t.Errorf("got %+v", res)
	}
}

func TestStopKillsAProcessThatIgnoresSIGTERM(t *testing.T) {
	running, err := runner(t).Timeout(0).EnsureSuccessful().StartShell(t.Context(), "trap '' TERM; echo ready; sleep 30 & wait")
	if err != nil {
		t.Fatal(err)
	}
	running.WaitUntil(t.Context(), func(chunk string) bool { return strings.Contains(chunk, "ready") })

	started := time.Now()
	res, err := running.Stop(200 * time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != -1 {
		t.Errorf("got exit code %d", res.ExitCode)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Errorf("Stop took %s", elapsed)
	}
	if err := running.Signal(syscall.SIGTERM); err == nil {
		t.Error("a finished process took a signal")
	}
}

func TestSignal(t *testing.T) {
	running, err := runner(t).StartShell(t.Context(), "trap 'echo reloaded; exit 0' USR2; echo ready; while true; do sleep 0.05; done")
	if err != nil {
		t.Fatal(err)
	}
	running.WaitUntil(t.Context(), func(chunk string) bool { return strings.Contains(chunk, "ready") })

	if err := running.Signal(syscall.SIGUSR2); err != nil {
		t.Fatal(err)
	}
	res, err := running.Wait()
	if err != nil || res.Output != "ready\nreloaded\n" || running.PID() == 0 {
		t.Errorf("got %+v, %v", res, err)
	}
}

// assertGone fails t unless the process whose ID is in output has exited.
func assertGone(t *testing.T, output string) {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(output))
	if err != nil {
		t.Fatalf("no process ID in %q", output)
	}
	deadline := time.Now().Add(2 * time.Second)
	// A killed program stays a zombie until whoever adopts it reaps it.
	for syscall.Kill(pid, 0) == nil && !zombie(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("the program the process started, %d, is still running", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func zombie(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	_, after, _ := strings.Cut(string(stat), ") ")

	return strings.HasPrefix(after, "Z")
}

// Chunks yields both streams as they arrive, and a second loop picks up
// where an earlier one stopped rather than starting over.
func TestChunksYieldOutputAsItArrives(t *testing.T) {
	running, err := runner(t).StartShell(t.Context(), "echo first; sleep 0.2; echo second >&2; sleep 0.2; echo third")
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	for chunk := range running.Chunks(t.Context()) {
		got = append(got, chunk)
		break
	}
	for chunk := range running.Chunks(t.Context()) {
		got = append(got, chunk)
	}

	if want := []string{"first\n", "second\n", "third\n"}; !slices.Equal(got, want) {
		t.Errorf("chunks = %q, want %q", got, want)
	}
	if res, err := running.Wait(); err != nil || res.Output != "first\nthird\n" || res.ErrorOutput != "second\n" {
		t.Errorf("Wait = %+v, %v", res, err)
	}
}
