//go:build !unix

package runtime

import (
	"context"
	"os"
	"os/exec"
	"time"
)

func configureProcessGroup(_ context.Context, cmd *exec.Cmd, grace time.Duration) func() {
	cmd.WaitDelay = grace
	return func() {}
}

func signalProcessGroup(pid, _ int, sig int) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if sig == 0 {
		return nil
	}
	return proc.Kill()
}

func exitStatusFromExecError(exitErr *exec.ExitError) (code int, signaled bool) {
	if exitErr == nil {
		return 0, false
	}
	code = exitErr.ExitCode()
	if code < 0 {
		code = 128
	}
	return code, false
}
