# agsh

**agsh** is a sandboxed POSIX/Bash shell built for AI agents — embeddable as a Go SDK or run as a standalone CLI. Built on `mvdan.cc/sh/v3/interp`, it replaces human-interactive shell features with **Command, Path, and Env guardrails**, a **containerless OS sandbox**, **structured auditing**, and **output budgets**.

Independent Go submodule (`github.com/skoowoo/axle/agsh`) with only two dependencies (`mvdan.cc/sh/v3`, `golang.org/x/sys`, Go 1.26+).

---

## Why agsh

| Layer | What It Enforces |
| :--- | :--- |
| **Command** | Evaluates every command **after** variable, subshell, and glob expansion (blocks `CMD=rm; $CMD -rf /`). Extensible classifier (`readonly` / `mutating` / `destructive` / `network` / `exec_wrapper`), `Allow`/`Ask`/`Deny` rules, lock-free hot updates, and static AST `Explain` |
| **Path** | Workspace root confinement, symlink escape prevention, and separate read/write `Allow`/`Ask`/`Deny` rules (prefixes, `~/`, globs like `.env*`, custom matchers), mirrored into the OS sandbox |
| **Env** | Child env allow/deny globs, built-in secret scrubbing (`*_TOKEN`, `*_API_KEY`, `*_SECRET`, `SSH_AUTH_SOCK`), explicit injection, and non-interactive defaults to prevent hangs |
| **OS Sandbox** | Native macOS Seatbelt and Linux Landlock (ABI v4 TCP restrictions) with network modes (`all` / `localhost` / `none`) — no Docker or daemon required |
| **Audit & Runtime** | `0600` JSONL audit stream, stateful `Shell` across `Run` calls, process-group timeout cleanup, OOM-safe `MaxBytes`/`MaxLines` truncation with artifact spilling, ANSI cleaning, and pure-Go builtins |

---

## Install

```sh
go get github.com/skoowoo/axle/agsh                 # Go SDK
go install github.com/skoowoo/axle/agsh/cmd/agsh@latest  # CLI
```

---

## CLI Quickstart

```sh
agsh doctor                                         # Probe OS sandbox capabilities (--json)
agsh -c "git status && go list ./..."               # Run in default ask mode + auto sandbox
agsh --mode readonly -c "git log --oneline -5"      # Read-only execution
agsh ./script.sh                                    # Execute script file (or pipe via stdin)
agsh --config agsh.json --json -c "go test ./..."   # Structured JSON output
agsh explain --mode readonly "git status && rm -rf tmp"  # Static AST dry-run analysis
```

### Flags & Exit Codes

Only 5 flags (shared by execution and `explain`; CLI `--mode` and `--cwd` override the config file):

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-c "<script>"` | — | Execute command string (omit to run a script file or stdin) |
| `--config <file\|->` | `~/.config/agsh/config.json` (auto-loaded if present) | JSON policy file; pass `-` to ignore default config |
| `--mode <readonly\|ask\|allowlist\|bypass>` | `ask` | Baseline policy mode |
| `--cwd <dir>` | Current directory | Working directory and default workspace root |
| `--json` | `false` | Emit structured JSON output |

Exit codes: `0` ok · external command exit code · `2` flag/config/syntax error · `124` timeout · `126` policy denied · `127` command not found / unreadable script.

---

## Policy Modes & Rule Precedence

```text
Explicit Deny  >  Explicit Ask  >  Explicit Allow  >  Baseline Mode
```

| Mode | Read-Only Commands | Mutating / Unknown Commands | File Writes | Use Case |
| :--- | :--- | :--- | :--- | :--- |
| `ModeReadOnly` | Allow | Deny | Deny | Read-only exploration |
| `ModeAsk` | Allow | Ask | Ask | Interactive agents (default) |
| `ModeAllowlist` | Deny | Deny | Deny | Strict explicit allowlist only |
| `ModeBypass` | Allow | Allow | Allow | Trusted automation (still enforces `Deny` & `PathGuard`) |

---

## CLI Configuration File (`~/.config/agsh/config.json`)

Only the standalone `agsh` CLI auto-loads a config file from disk (`~/.config/agsh/config.json` by default, `--config <file>` to override, or `--config -` to disable). Copy [config.example.json](./config.example.json) to `~/.config/agsh/config.json`. All fields are optional; unknown fields fail strictly:

```json
{
  "mode": "ask",
  "timeout": "2m",
  "command": {
    "allow": ["go test", "go build", "go vet"],
    "deny": ["rm -rf /", "git push --force"],
    "ask": ["git push", "npm publish"],
    "deny_categories": ["destructive"],
    "classify": {}
  },
  "path": {
    "root": ".",
    "restrict_reads": false,
    "allow_read": [],
    "allow_write": [],
    "deny_read": [],
    "deny_write": [".git/hooks", ".git/config"],
    "ask_read": [],
    "ask_write": [],
    "deny_sensitive_paths": true
  },
  "env": {
    "non_interactive": true,
    "deny_sensitive": true,
    "allow": [],
    "deny": [],
    "set": {}
  },
  "sandbox": {
    "backend": "auto",
    "network": "all",
    "deny_temp_write": false
  },
  "output": {
    "max_bytes": 32768,
    "max_lines": 500,
    "artifact_dir": "",
    "max_spill_bytes": 10485760,
    "sanitize": true,
    "disable_marker": false
  },
  "audit_log": ""
}
```

---

## Go SDK Integration

The root package `github.com/skoowoo/axle/agsh` re-exports all common types for **single-import** integration.

> **Strict SDK/CLI separation**: `agsh.New(agsh.Config{...})` is 100% programmatic — it **never** auto-loads `~/.config/agsh/config.json` or scans `$HOME`. Config file parsing/loading (`agsh.ParseConfig` / `agsh.LoadConfigFile`) is strictly opt-in if a caller explicitly wants it.

### 1. Minimal Setup

```go
func main() {
	// Required on line 1 of main() when using Linux Landlock (no-op on macOS/Windows).
	// To use an external binary instead, set sandbox.Landlock{TrampolinePath: "/path/to/agsh"}.
	agsh.MaybeRunTrampoline()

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

### 2. Full Programmatic Control

```go
// Build Command + Path engine (hot-updatable; Path rules sync to OS sandbox)
eng := agsh.NewEngine(agsh.PolicyConfig{
	Mode:      agsh.ModeAsk,
	PathGuard: agsh.NewPathGuard(agsh.PathGuardConfig{Root: ws}),
}).
	Allow("go test", "go build").
	Deny("rm -rf *", "git push --force").
	Ask("npm publish").
	AddRule(agsh.Rule{Name: "no-destructive", Action: agsh.Deny, Category: agsh.CategoryDestructive}).
	AllowRead("/shared/docs").
	DenyRead(agsh.DefaultSensitivePaths()...).
	DenyWrite(".git/hooks", ".git/config").
	AskWrite(".env*")

// Approval callback can dynamically cache approved scopes for the session
approver := agsh.ApproverFunc(func(ctx context.Context, req agsh.ApprovalRequest) (bool, error) {
	ok, remember := askUser(ctx, req)
	if ok && remember && req.Decision.Scope != "" {
		eng.Allow(req.Decision.Scope)
	}
	return ok, nil
})

sb, _ := agsh.ResolveSandbox("auto") // "auto" | "strict" | "seatbelt" | "landlock" | "off"
auditSink, _ := agsh.OpenAuditFile(filepath.Join(ws, ".agsh/audit.jsonl"))

sh, err := agsh.New(agsh.Config{
	SessionID: "sess-1",
	Dir:       ws,
	Policy:    eng,
	Approver:  approver,
	Env:       agsh.EnvConfig{NonInteractive: true, DenySensitive: true, Deny: []string{"CORP_*"}},
	Sandbox:   agsh.SandboxConfig{Backend: sb, Network: agsh.NetworkLocalhost},
	Audit:     auditSink,
	Output:    agsh.OutputConfig{MaxBytes: 32 * 1024, MaxLines: 500, ArtifactDir: filepath.Join(ws, ".agsh/artifacts"), Sanitize: true},
	Timeout:   2 * time.Minute,
})
defer sh.Close()

exp := sh.Explain("git status && rm -rf tmp") // Dry-run AST analysis
res := sh.Run(context.Background(), "go test ./...")
```

### 3. Opt-In JSON Policy Loading (When Explicitly Desired)

```go
fc, err := agsh.LoadConfigFile("agsh.json") // or agsh.ParseConfig(jsonBytes)
cfg, eng, err := fc.BuildConfig(ws, "")
cfg.Approver = myApprover
eng.Allow("make test") // Concurrency-safe hot update

sh, err := agsh.New(cfg)
```

### 4. In-Process Builtins & API Summary

Register pure-Go commands to intercept bare command names in-process (still policy-checked; explicit paths like `/bin/ls` still exec normally):

```go
reg := agsh.NewBuiltinRegistry()
reg.Register("hello", func(ctx context.Context, io agsh.BuiltinIO, args []string) (uint8, error) {
	fmt.Fprintln(io.Stdout, "from builtin")
	return 0, nil
})
// Pass via agsh.Config{Builtins: reg}
```

| API | Key Methods / Fields |
| :--- | :--- |
| **`DefaultEngine` (hot updates)** | Command: `Allow`, `Deny`, `Ask`, `AddRule`, `RemoveRule`, `SetMode` · Path: `AllowRead`, `AllowWrite`, `DenyRead`, `DenyWrite`, `DenyPath`, `AskRead`, `AskWrite`, `AddPathRule`, `RemovePathRule` |
| **`Shell`** | `Run(ctx, script) Result`, `Explain(script) Explanation`, `Dir() string`, `SetNetworkMode(mode)`, `WaitBackground()`, `Reset()`, `Close() error` |
| **`Result`** | `RunID`, `ExitCode`, `Cwd`, `DurationMs`, `TimedOut`, `Denied`, `DenyReason`, `Stdout`/`Stderr` (`Text`, `TotalBytes`, `TotalLines`, `Truncated`, `ArtifactPath`), `Err` |

**Background jobs**: Standard POSIX/Bash job control (`cmd > server.log 2>&1 &`, `jobs`, `wait`, `kill %1`, `kill $!`, `disown`, `nohup`) works natively across `Shell.Run` calls under the same policy, PathGuard, and OS sandbox. Background jobs survive per-`Run` timeouts and are cleanly terminated (by process group `-pgid`) when `Shell.Close()` is called.
