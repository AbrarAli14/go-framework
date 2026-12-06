package process

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
)

const shellProgram = "cmd"

// shell runs script with cmd /S /C. cmd splits its own command line, so the
// script goes as written, and /S strips only the quotes around it.
func shell(ctx context.Context, script string) *exec.Cmd {
	process := exec.CommandContext(ctx, shellProgram)
	process.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd /S /C "` + script + `"`}

	return process
}

func prepare(*exec.Cmd) {}

func kill(process *exec.Cmd) error {
	return process.Process.Kill()
}

func terminate(*exec.Cmd) error {
	return errors.ErrUnsupported
}

func signal(*exec.Cmd, os.Signal) error {
	return errors.New("process: Windows doesn't support signals")
}
