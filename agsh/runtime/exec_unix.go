//go:build unix

package runtime

import (
	"context"
	"os/exec"
	"syscall"
	"time"
)

// configureProcessGroup isolates each child process into its own process group
// so cancelling ctx kills the entire process tree (-pgid), preventing orphaned
// background grandchildren from hanging the agent.
func configureProcessGroup(ctx context.Context, cmd *exec.Cmd, grace time.Duration) func() {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = grace
	done := make(chan struct{})
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pgid := cmd.Process.Pid
		if cause := context.Cause(ctx); cause != nil && cause.Error() == "SIGKILL" {
			if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil {
				return cmd.Process.Kill()
			}
			return nil
		}
		// Send SIGTERM to the entire process group first; escalate to SIGKILL after grace.
		if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
			return cmd.Process.Kill()
		}
		go func(id int, wait time.Duration) {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-done:
			case <-timer.C:
				_ = syscall.Kill(-id, syscall.SIGKILL)
			}
		}(pgid, grace)
		return nil
	}
	return func() { close(done) }
}
