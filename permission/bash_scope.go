package permission

import (
	"encoding/json"
	"slices"
	"strings"
)

// BashApprovalScopeFromInput extracts a narrow session-approval key and display label
// directly from a bash ToolCall's raw JSON input.
func BashApprovalScopeFromInput(raw json.RawMessage) (key string, label string, ok bool) {
	cmd := ExtractBashCommand(raw)
	if cmd == "" {
		return "", "", false
	}
	return BashApprovalScope(cmd)
}

// BashApprovalScope extracts a narrow session-approval key and display label for a bash command
// (e.g. key="bash:go test", label="go test"). Only explicitly allowlisted, narrowly scoped
// development commands qualify for session-wide approval; commands with unsafe shell syntax,
// multiple distinct mutating commands, interpreters, destructive utilities, or high-impact
// git configuration/remote operations return ok=false so callers require one-shot approval.
func BashApprovalScope(command string) (key string, label string, ok bool) {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return "", "", false
	}

	var stackBuf [16]string
	if argv, fast := tryFastSplitSimpleCommand(trimmed, &stackBuf); fast {
		_, ro, _ := classifyCommandReadOnly(argv)
		if ro {
			return "", "", false
		}
		lbl, allowScope := argvApprovalLabel(argv)
		if !allowScope || lbl == "" {
			return "", "", false
		}
		return "bash:" + lbl, lbl, true
	}

	analysis := analyzeBashCommandAST(trimmed)
	if !analysis.Valid || analysis.HasUnsafeSyntax || analysis.ReadOnly {
		return "", "", false
	}

	var chosenLabel string
	for _, cmd := range analysis.Commands {
		if cmd.ReadOnly {
			continue
		}
		lbl, allowScope := commandApprovalLabel(cmd)
		if !allowScope {
			return "", "", false
		}
		if chosenLabel == "" {
			chosenLabel = lbl
		} else if chosenLabel != lbl {
			return "", "", false
		}
	}
	if chosenLabel == "" {
		return "", "", false
	}
	return "bash:" + chosenLabel, chosenLabel, true
}

// Allowlist of standalone commands eligible for session-level approval (e.g. formatters, linters, mkdir).
// Interpreters (python/node/ruby/sh) and destructive file utilities (rm/mv/cp/tee/sed/awk) are excluded.
var sessionScopedSimpleCommands = map[string]bool{
	"gofmt":         true,
	"goimports":     true,
	"golangci-lint": true,
	"staticcheck":   true,
	"mkdir":         true,
	"touch":         true,
	"prettier":      true,
	"eslint":        true,
	"tsc":           true,
	"pytest":        true,
	"ruff":          true,
	"vitest":        true,
	"jest":          true,
	"biome":         true,
}

// Allowlist of subcommand-based CLI commands eligible for session-level approval.
// Note: `git commit` may run local repo hooks; it is intentionally included as a frequent
// developer workflow command, whereas `git config`, `git remote`, `git push`, `git reset`,
// `git branch`, and `git tag` remain one-shot only.
var sessionScopedSubcommands = map[string]map[string]bool{
	"git": {
		"add":         true,
		"commit":      true,
		"checkout":    true,
		"switch":      true,
		"fetch":       true,
		"pull":        true,
		"merge":       true,
		"rebase":      true,
		"cherry-pick": true,
		"stash":       true,
		"restore":     true,
		"revert":      true,
	},
	"go": {
		"test":     true,
		"build":    true,
		"vet":      true,
		"fmt":      true,
		"generate": true,
		"mod":      true,
		"list":     true,
		"work":     true,
	},
	"cargo": {
		"test":   true,
		"build":  true,
		"check":  true,
		"clippy": true,
		"fmt":    true,
		"doc":    true,
		"bench":  true,
	},
	"npm": {
		"test":      true,
		"lint":      true,
		"build":     true,
		"typecheck": true,
		"check":     true,
		"fmt":       true,
		"format":    true,
		"install":   true,
		"ci":        true,
	},
	"pnpm": {
		"test":      true,
		"lint":      true,
		"build":     true,
		"typecheck": true,
		"check":     true,
		"fmt":       true,
		"format":    true,
		"install":   true,
	},
	"yarn": {
		"test":      true,
		"lint":      true,
		"build":     true,
		"typecheck": true,
		"check":     true,
		"fmt":       true,
		"format":    true,
		"install":   true,
	},
	"bun": {
		"test":      true,
		"lint":      true,
		"build":     true,
		"typecheck": true,
		"check":     true,
		"fmt":       true,
		"format":    true,
		"install":   true,
	},
	"docker": {
		"build":   true,
		"compose": true,
	},
}

func commandApprovalLabel(cmd ParsedCommand) (string, bool) {
	return argvApprovalLabel(cmd.Args)
}

func argvApprovalLabel(argv []string) (string, bool) {
	if len(argv) == 0 {
		return "", false
	}
	base, trusted := normalizeTrustedCommand(argv[0])
	if !trusted {
		return "", false
	}
	args := argv[1:]

	if sessionScopedSimpleCommands[base] {
		return base, true
	}

	if base == "git" {
		sub, _, ok, _ := parseGitSubcommand(args)
		if !ok || sub == "" || !sessionScopedSubcommands["git"][sub] {
			return "", false
		}
		return "git " + sub, true
	}

	if base == "make" {
		idx := slices.IndexFunc(args, func(s string) bool {
			return s != "" && !strings.HasPrefix(s, "-") && !strings.ContainsRune(s, '=')
		})
		if idx < 0 {
			return "", false
		}
		return "make " + args[idx], true
	}

	allowedSubs, ok := sessionScopedSubcommands[base]
	if !ok {
		return "", false
	}
	idx := slices.IndexFunc(args, func(s string) bool {
		return s != "" && !strings.HasPrefix(s, "-")
	})
	if idx < 0 {
		return "", false
	}
	sub := args[idx]
	if (base == "npm" || base == "pnpm" || base == "yarn" || base == "bun") && sub == "run" {
		if idx+1 < len(args) && args[idx+1] != "" && !strings.HasPrefix(args[idx+1], "-") {
			return base + " run " + args[idx+1], true
		}
		return "", false
	}
	if !allowedSubs[sub] {
		return "", false
	}
	return base + " " + sub, true
}

// commandMatchesPrefixTokens checks whether a parsed command's argv starts with all pre-tokenized
// tokens in prefTokens with zero allocations. For git, leading safe global flags (such as `-C <dir>`)
// are skipped so `git -C repo status` matches `["git", "status"]`.
func commandMatchesPrefixTokens(cmd ParsedCommand, prefTokens []string) bool {
	if len(prefTokens) == 0 || len(cmd.Args) == 0 {
		return false
	}

	if strings.ContainsRune(prefTokens[0], '/') {
		if len(cmd.Args) < len(prefTokens) {
			return false
		}
		for i, tok := range prefTokens {
			if cmd.Args[i] != tok {
				return false
			}
		}
		return true
	}

	base, trusted := normalizeTrustedCommand(cmd.Name)
	if !trusted || base != prefTokens[0] {
		return false
	}
	if len(prefTokens) == 1 {
		return true
	}

	rest := cmd.Args[1:]
	if base == "git" {
		if sub, subArgs, ok, _ := parseGitSubcommand(rest); ok && sub != "" {
			if sub != prefTokens[1] {
				return false
			}
			if len(subArgs) < len(prefTokens)-2 {
				return false
			}
			for i := 2; i < len(prefTokens); i++ {
				if subArgs[i-2] != prefTokens[i] {
					return false
				}
			}
			return true
		}
	}

	if len(rest) < len(prefTokens)-1 {
		return false
	}
	for i := 1; i < len(prefTokens); i++ {
		if rest[i-1] != prefTokens[i] {
			return false
		}
	}
	return true
}
