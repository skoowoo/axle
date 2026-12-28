// Package policy provides fast, deterministic shell fact classification,
// AST script inspection, and binary filesystem boundary guards for agsh.
//
// Policy workflow actions (such as Allow/Ask/Deny or human approval prompts)
// belong in the embedding host/agent, which plugs into agsh runtime hooks
// (BeforeRun, BeforeExec, BeforeFile, BeforeDir).
package policy

import "strings"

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

// ParseCommandCategory parses a case-insensitive command category name.
func ParseCommandCategory(s string) (CommandCategory, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "readonly", "read-only":
		return CategoryReadOnly, true
	case "mutating":
		return CategoryMutating, true
	case "destructive":
		return CategoryDestructive, true
	case "network":
		return CategoryNetwork, true
	case "exec_wrapper", "exec-wrapper":
		return CategoryExecWrapper, true
	case "unknown":
		return CategoryUnknown, true
	default:
		return CategoryUnknown, false
	}
}

// MarshalJSON encodes CommandCategory as a lowercase JSON string.
func (c CommandCategory) MarshalJSON() ([]byte, error) {
	return []byte(`"` + c.String() + `"`), nil
}

// UnmarshalJSON decodes a lowercase JSON string into CommandCategory.
func (c *CommandCategory) UnmarshalJSON(data []byte) error {
	s := strings.Trim(string(data), `"`)
	if parsed, ok := ParseCommandCategory(s); ok {
		*c = parsed
	} else {
		*c = CategoryUnknown
	}
	return nil
}

// CommandRequest describes a resolved command invocation (post-expansion at runtime,
// or extracted statically during Inspect).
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

// FileRequest describes a filesystem access from Open/ReadDir/Stat handlers or static inspection.
type FileRequest struct {
	Path string // absolute path, or relative path resolved against Cwd / PathGuard root
	Op   FileOp
	Cwd  string
}
