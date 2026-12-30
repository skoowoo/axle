# agsh

**A sandboxed POSIX/Bash shell kernel built for AI agents — embeddable as a lightweight Go SDK or run as a standalone CLI.**

Zero Docker, zero daemon.

### Architecture Principle

`agsh` focuses strictly on **shell mechanism and objective facts**:
- POSIX/Bash execution, real OS background jobs (`&`, `jobs`, `wait`, `kill`), bounded output spilling, and custom Go builtins.
- Containerless OS sandboxing (macOS Seatbelt / Linux Landlock) and binary workspace `PathGuard` (symlink-aware path boundaries & sensitive-path protection).
- Objective command/script analysis (`Classifier`, `NormalizeCommandArgv`, `Inspect`, `IsReadOnlyScript`) and binary host hooks (`agsh.Hooks`: `BeforeRun`, `BeforeExec`, `BeforeFile`).

Higher-level agent permission policies (`Allow`/`Ask`/`Deny`, presets/modes, and human approval workflows) live in Axle's [`permission/`](./permissions.md) package (or in your own Go host hooks) — `agsh` stays free of agent business vocabulary.

### Highlights

- **Post-Expansion Binary Hooks (`agsh.Hooks`)** — Intercepts scripts (`BeforeRun`), commands (`BeforeExec`, with post-expansion `argv` and objective risk category), and shell file opens (`BeforeFile`). Return `nil` to allow or any `error` to block (wrapped errors are preserved via `BlockError.Unwrap()`).
- **Containerless OS Sandbox** — Enforces workspace file boundaries, read-only posture, and network modes (`all` / `none`) natively via macOS Seatbelt and Linux Landlock.
- **Built-In Secret & Hang Protection** — Blocks sensitive host paths (SSH/AWS/Docker credentials, `.git/hooks`), scrubs secret environment variables, and disables interactive prompts.
- **Agent-Ready Runtime** — Two-layer runtime: stateless per-`Run` shell execution (zero cwd/env drift) backed by a top-level `Shell` manager that tracks real OS background jobs and cleans up all process groups automatically on `Close()`, plus bounded output with artifact spilling, structured JSONL audit logs, and custom Go builtins.
- **Embed-First** — Standalone Go module (`github.com/skoowoo/axle/agsh`) with a single-import API that never reads disk configs implicitly.

---

## Install

```sh
go get github.com/skoowoo/axle/agsh                       # Go SDK
go install github.com/skoowoo/axle/agsh/cmd/agsh@latest   # Standalone CLI
```

---

## Go SDK Quickstart

### Minimal

```go
func main() {
	agsh.MaybeRunTrampoline() // Required on line 1 for Linux Landlock (no-op on macOS)

	ws, _ := os.Getwd()
	sh, err := agsh.New(agsh.Config{
		Dir:     ws,
		Sandbox: agsh.SandboxConfig{Backend: agsh.AutoSandbox()},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer sh.Close()

	res := sh.Run(context.Background(), "git status && ls -la")
	fmt.Printf("exit=%d denied=%v\n%s", res.ExitCode, res.Denied, res.Stdout.Text)
}
```

### PathGuard, Host Hooks & Sandbox

```go
pg := agsh.NewPathGuard(agsh.PathGuardConfig{
	Root: ws,
	Rules: []agsh.BoundaryRule{
		{Deny: true, Op: agsh.FileWrite, Path: ".git/hooks", Reason: "hooks are protected"},
		{Deny: true, Op: agsh.FileWrite, Path: ".git/config", Reason: "git config is protected"},
	},
})

sb, _ := agsh.ResolveSandbox("auto") // "auto" | "strict" | "seatbelt" | "landlock" | "off"
auditSink, _ := agsh.OpenAuditFile(filepath.Join(ws, ".agsh/audit.jsonl"))

sh, err := agsh.New(agsh.Config{
	Dir:       ws,
	PathGuard: pg,
	Hooks: agsh.Hooks{
		BeforeExec: func(ctx context.Context, ev agsh.ExecEvent) error {
			if ev.Category == agsh.CategoryDestructive {
				return fmt.Errorf("destructive command blocked: %v", ev.Argv)
			}
			return nil
		},
	},
	Env:     agsh.EnvConfig{NonInteractive: true, DenySensitive: true},
	Sandbox: agsh.SandboxConfig{Backend: sb, Network: agsh.NetworkNone},
	Audit:   auditSink,
	Output:  agsh.OutputConfig{MaxBytes: 32 * 1024, MaxLines: 500, Sanitize: true},
	Timeout: 2 * time.Minute,
})
defer sh.Close()

insp := sh.Inspect("git status && rm -rf tmp") // Pure static AST inspection
res := sh.Run(context.Background(), "go test ./...")
```

Opt-in JSON shell config loading (never automatic in SDK):

```go
fc, err := agsh.LoadConfigFile("agsh.json") // or agsh.ParseConfig(jsonBytes)
cfg, err := fc.BuildConfig(ws, "")
sh, err := agsh.New(cfg)
```

In-process Go builtins (still checked by `BeforeExec` hooks):

```go
reg := agsh.NewBuiltinRegistry()
reg.Register("hello", func(ctx context.Context, io agsh.BuiltinIO, args []string) (uint8, error) {
	fmt.Fprintln(io.Stdout, "from builtin")
	return 0, nil
})
// Pass via agsh.Config{Builtins: reg}
```

---

## Standalone CLI

```sh
agsh doctor                                     # Check OS sandbox support (--json)
agsh -c "git status && go list ./..."           # Run inside auto OS sandbox + PathGuard
agsh --readonly -c "git log --oneline -5"       # Read-only shell + no-write sandbox
agsh ./script.sh                                # Run script file (or pipe via stdin)
agsh --config agsh.json --json -c "go test ./..."
agsh inspect "git status && rm -rf tmp"         # Static AST command & redirect analysis
```

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-c "<script>"` | — | Execute command string (omit for script file or stdin) |
| `--config <file\|->` | `~/.config/agsh/config.json` | JSON shell config file (`-` disables auto-loading) |
| `--readonly` | `false` | Block writes and disable sandbox write access |
| `--cwd <dir>` | Current directory | Working directory & workspace root |
| `--json` | `false` | Structured JSON output |

Exit codes: `0` ok · external exit code · `2` flag/config/syntax error · `124` timeout · `126` blocked by guard/hook · `127` command not found.

---

## Shell Configuration (`agsh.FileConfig`)

Standalone `agsh` JSON schema (full template in [config.example.json](../agsh/config.example.json)):

```json
{
  "timeout": "2m",
  "read_only": false,
  "path": {
    "root": ".",
    "default_read": "allow",
    "deny_write": [".git/hooks", ".git/config"],
    "deny_sensitive_paths": true
  },
  "env": { "non_interactive": true, "deny_sensitive": true },
  "sandbox": { "backend": "auto", "network": "all" },
  "output": { "max_bytes": 32768, "max_lines": 500, "sanitize": true }
}
```

> When using Axle's CLI/TUI/ACP or Go SDK (`axle.Open`), declarative rules files use [`permission.Rules`](./permissions.md#6-declarative-rules-files--cli-mode-override-cli--tui--acp): a `mode` baseline plus `sandbox` / `path` / `command` / `env` deltas. Shell runtime knobs such as `timeout`, `output`, and `audit_log` stay on this standalone `agsh.FileConfig` schema, or on `axle.Config.Workspace.Shell` when embedding.

---

## Core API

| Type | Key Methods / Fields |
| :--- | :--- |
| **`PathGuard`** | `Check(FileRequest) PathCheck`, `CheckDirChange(dir)`, `AddRule`, `AllowRead`, `AllowWrite`, `DenyRead`, `DenyWrite`, `SetTempWriteAllowed` |
| **`Classifier`** | `Classify(argv) (CommandCategory, string)`, `IsAlwaysReadOnly(argv)`, `SetCategory(prefix, cat)` |
| **`Shell`** | `Run(ctx, script)`, `Inspect(script)`, `IsReadOnlyScript(script)`, `EnvironmentInfo()`, `Dir()`, `SetAllowWrite(bool)`, `SetNetworkMode(mode)`, `BackgroundJobs()`, `WaitBackground()`, `Reset()`, `Close()` |
| **`Result`** | `RunID`, `ExitCode`, `Cwd`, `DurationMs`, `TimedOut`, `Denied`, `DenyReason`, `BackgroundJobs`, `Stdout`/`Stderr` (`Text`, `Truncated`, `ArtifactPath`), `Err` |

### Programmable Hooks (`agsh.Config`)

| Hook | Field on `agsh.Config` | Purpose |
| :--- | :--- | :--- |
| `agsh.Hooks` (`BeforeRun` / `BeforeExec` / `BeforeFile`) | `Hooks` | Binary host guard hooks (`nil` allows; returned `error` blocks and unwraps via `BlockError`) |
| `agsh.BuiltinRegistry` (`agsh.BuiltinFunc`) | `Builtins` | Register pure-Go in-process commands participating in POSIX pipes and redirections |
| `*agsh.PathGuard` / `*agsh.Classifier` | `PathGuard`, `Classifier` | Workspace path boundaries and objective command risk classification |
| `agsh.Sandbox` (`agsh.SandboxProfile`) | `Sandbox.Backend` | Custom OS/process isolation backend (`Capabilities`, `WrapCommand`) |
| `agsh.AuditSink` (`AuditFunc`, `MultiAuditSink`) | `Audit` | Structured execution & file audit consumer (fan out multiple sinks with `agsh.MultiAuditSink`) |

> When embedding `agsh` inside `axle.Open`, pass shell runtime knobs (`Builtins`, `BaseEnv`, `OutputLimit`, `ArtifactDir`, `AuditLog`, `Audit`) via `axle.Config.Workspace.Shell` (`*workspace.ShellOptions`). Bash inherits `Tools.Timeout`. Pass permission rules (`Rules` including `Mode` and `Sandbox.Backend`, `Checkers`, `Approver`) via `axle.Config.Permission`.
