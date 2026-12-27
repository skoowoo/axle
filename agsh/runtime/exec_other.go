//go:build !unix

package runtime

import (
	"context"
	"os/exec"
	"time"
)

func configureProcessGroup(_ context.Context, cmd *exec.Cmd, grace time.Duration) func() {
	cmd.WaitDelay = grace
	return func() {}
}
