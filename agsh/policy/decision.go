// Package policy provides fast, deterministic command and path security policies
// for agsh, supporting both static AST pre-analysis and zero-allocation runtime
// argv/file-open enforcement.
package policy

import "strings"

// Action is the policy verdict for a command or filesystem operation.
type Action uint8

const (
	// Allow permits the operation immediately.
	Allow Action = iota
	// Ask requires explicit approval (via an Approver) before proceeding.
	Ask
	// Deny blocks the operation unconditionally.
	Deny
)

func (a Action) String() string {
	switch a {
	case Allow:
		return "allow"
	case Ask:
		return "ask"
	case Deny:
		return "deny"
	default:
		return "unknown"
	}
}

// MarshalJSON encodes Action as a lowercase JSON string.
func (a Action) MarshalJSON() ([]byte, error) {
	return []byte(`"` + a.String() + `"`), nil
}

// UnmarshalJSON decodes a lowercase JSON string into Action.
func (a *Action) UnmarshalJSON(data []byte) error {
	s := strings.Trim(string(data), `"`)
	switch s {
	case "allow":
		*a = Allow
	case "ask":
		*a = Ask
	case "deny":
		*a = Deny
	default:
		*a = Deny
	}
	return nil
}

// Mode controls the baseline execution posture.
type Mode uint8

const (
	// ModeReadOnly allows only strictly read-only commands and read-only file opens;
	// every mutation, write redirection, or unknown command is denied.
	ModeReadOnly Mode = iota
	// ModeAsk allows read-only commands and read-only file opens automatically,
	// and requires approval (Ask) for mutating or unclassified operations.
	ModeAsk
	// ModeAllowlist denies everything unless explicitly matched by an Allow rule.
	ModeAllowlist
	// ModeBypass allows all operations unless matched by an explicit Deny rule.
	ModeBypass
)

func (m Mode) String() string {
	switch m {
	case ModeReadOnly:
		return "readonly"
	case ModeAsk:
		return "ask"
	case ModeAllowlist:
		return "allowlist"
	case ModeBypass:
		return "bypass"
	default:
		return "unknown"
	}
}

// ParseMode parses a case-insensitive mode name.
func ParseMode(s string) (Mode, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "readonly", "read-only", "ro":
		return ModeReadOnly, true
	case "ask", "safe", "default":
		return ModeAsk, true
	case "allowlist", "allow-list", "strict":
		return ModeAllowlist, true
	case "bypass", "yolo", "unrestricted":
		return ModeBypass, true
	default:
		return ModeReadOnly, false
	}
}

// CommandCategory classifies the semantic risk of a single resolved command argv.
type CommandCategory uint8

const (
	CategoryUnknown CommandCategory = iota
	CategoryReadOnly
	CategoryMutating
	CategoryDestructive
	CategoryNetwork
	CategoryExecWrapper // interpreters / shells / privilege wrappers (sh, python, sudo, env, xargs...)
)

func (c CommandCategory) String() string {
	switch c {
	case CategoryReadOnly:
		return "readonly"
	case CategoryMutating:
		return "mutating"
	case CategoryDestructive:
		return "destructive"
	case CategoryNetwork:
		return "network"
	case CategoryExecWrapper:
		return "exec_wrapper"
	default:
		return "unknown"
	}
}

// MarshalJSON encodes CommandCategory as a lowercase JSON string.
func (c CommandCategory) MarshalJSON() ([]byte, error) {
	return []byte(`"` + c.String() + `"`), nil
}

// UnmarshalJSON decodes a lowercase JSON string into CommandCategory.
func (c *CommandCategory) UnmarshalJSON(data []byte) error {
	s := strings.Trim(string(data), `"`)
	switch s {
	case "readonly":
		*c = CategoryReadOnly
	case "mutating":
		*c = CategoryMutating
	case "destructive":
		*c = CategoryDestructive
	case "network":
		*c = CategoryNetwork
	case "exec_wrapper":
		*c = CategoryExecWrapper
	default:
		*c = CategoryUnknown
	}
	return nil
}

// Decision is the structured outcome of a policy evaluation.
type Decision struct {
	Action   Action          `json:"action"`
	Category CommandCategory `json:"category,omitempty"`
	Reason   string          `json:"reason,omitempty"`
	Rule     string          `json:"rule,omitempty"`
	Scope    string          `json:"scope,omitempty"`
}

// CommandRequest describes a resolved command invocation (post-expansion at runtime,
// or extracted statically during Explain).
type CommandRequest struct {
	Argv []string
	Cwd  string
}

// FileOp is a bitmask describing filesystem access operations.
type FileOp uint8

const (
	FileRead FileOp = 1 << iota
	FileWrite
	FileReadDir
	FileStat

	// FileReadAny matches any read-like operation (read, readdir, stat).
	FileReadAny = FileRead | FileReadDir | FileStat
	// FileAny matches both read and write operations.
	FileAny = FileReadAny | FileWrite
)

// Matches reports whether op covers target. A zero op matches any operation (FileAny).
func (op FileOp) Matches(target FileOp) bool {
	if op == 0 {
		return true
	}
	return (op & target) != 0
}

func (op FileOp) String() string {
	switch op {
	case FileRead:
		return "read"
	case FileWrite:
		return "write"
	case FileReadDir:
		return "readdir"
	case FileStat:
		return "stat"
	case FileReadAny:
		return "read"
	case 0, FileAny:
		return "any"
	default:
		return "unknown"
	}
}

// FileRequest describes a filesystem access from Open/ReadDir/Stat handlers or static explain.
type FileRequest struct {
	Path string // absolute path, or relative path resolved against Cwd / PathGuard root
	Op   FileOp
	Cwd  string
}

// Engine evaluates both command executions and shell-level file accesses.
// Implementations must be safe for concurrent use.
type Engine interface {
	EvalCommand(req CommandRequest) Decision
	EvalFile(req FileRequest) Decision
}
