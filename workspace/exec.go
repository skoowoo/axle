package workspace

import (
	"context"
	"time"
)

const defaultExecOutputLimit = 32 * 1024

// --- Exec Ports ---

type Exec interface {
	Run(ctx context.Context, req ExecRequest) (ExecResult, error)
}

// ExecToolDescriber is an optional Exec extension returning a compact, factual
// tool description of the backing shell runtime (used by BashTool.Spec).
type ExecToolDescriber interface {
	ToolDescription() string
}

// ExecReadOnlyClassifier is an optional Exec extension reporting whether a
// command string is pure read-only and safe for concurrent execution.
type ExecReadOnlyClassifier interface {
	IsReadOnlyCommand(command string) bool
}

// --- Request & Result Types ---

type ExecRequest struct {
	Command string
	Cwd     string
	Timeout time.Duration
	Env     []string
}

type ExecResult struct {
	Stdout         string
	Stderr         string
	ExitCode       int
	Cwd            string          // optional working directory trailer when a custom Exec changes cwd
	TimedOut       bool            // true when execution hit its deadline (partial stdout/stderr preserved)
	Timeout        time.Duration   // effective deadline when TimedOut is true
	Truncated      bool            // true when stdout or stderr exceeded output budget
	ArtifactPath   string          // path to full spilled output artifact when available
	BackgroundJobs []BackgroundJob // real OS background processes started during this command
}

type BackgroundJob struct {
	Job     int
	PID     int
	Command string
}
