//go:build unix

package runtime

import (
	"os/exec"
	"syscall"
	"time"
)

// configureProcessGroup isolates each child process into its own process group
// so cancelling ctx kills the entire process tree (-pgid), preventing orphaned
// background grandchildren from hanging the agent.
func configureProcessGroup(cmd *exec.Cmd, grace time.Duration) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = grace
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Send SIGTERM to the entire process group first; WaitDelay escalates to SIGKILL.
		pgid := cmd.Process.Pid
		if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
			return cmd.Process.Kill()
		}
		go func(id int, wait time.Duration) {
			time.Sleep(wait)
			_ = syscall.Kill(-id, syscall.SIGKILL)
		}(pgid, grace)
		return nil
	}
}
