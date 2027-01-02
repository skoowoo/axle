# `agsh` — Sandboxed Agent Shell

`agsh` is a lightweight, containerless POSIX/Bash shell kernel built for AI agents—embeddable as a standalone Go module (`github.com/skoowoo/axle/agsh`) or runnable as a standalone CLI. Zero Docker, zero daemon.

---

## 1. Design Principle & Capabilities

`agsh` focuses strictly on **shell mechanism and objective facts**. Higher-level permission modes (`Allow` / `Ask` / `Deny`) and human approval flows live in Axle's [`permission/`](./permissions.md) package (or your own host hooks), keeping `agsh` completely free of agent business vocabulary.

- **Two-layer agent runtime**: Each `Run` starts fresh at the workspace root (zero cwd or environment drift), while the parent `Shell` tracks real OS background jobs (`&`, `jobs`, `wait`, `kill`) and terminates all process groups cleanly on `Close()`.
- **Containerless OS sandboxing**: Enforces workspace write containment, read-only posture, and network modes (`all` / `none`) natively via macOS Seatbelt and Linux Landlock.
- **Symlink-aware `PathGuard`**: Single binary boundary enforcing workspace paths and blocking sensitive host credentials (SSH, AWS, Docker, `.git/hooks`, `.git/config`), plus secret environment scrubbing and non-interactive mode to prevent hanging prompts.
- **Post-expansion binary hooks (`agsh.Hooks`)**: Inspect scripts (`BeforeRun`), post-expansion command invocations (`BeforeExec`, with resolved `argv` and objective risk category), and shell file opens (`BeforeFile`). Return `nil` to allow or any `error` to block (wrapped errors unwrap via `BlockError.Unwrap()`).
- **Bounded output & auditing**: Caps stdout/stderr with UTF-8-safe sanitization, spills oversized output lazily to readable artifact files, supports structured JSONL audit sinks, and lets hosts register pure-Go in-process builtins that participate in pipes and redirections.
- **Embed-first**: Standalone Go module that never reads disk config unless you explicitly call `agsh.LoadConfigFile`.

---

## 2. Core Surface & Programmable Hooks

| Component | Responsibility |
| :--- | :--- |
| **`Shell`** | Executes scripts (`Run`), performs static AST inspection (`Inspect`, `IsReadOnlyScript`), reports OS sandbox status (`EnvironmentInfo`), updates live write/network posture (`SetAllowWrite`, `SetNetworkMode`), manages background jobs, and cleans up on `Close()`. |
| **`PathGuard`** | Symlink-aware filesystem boundary (`Check`, `CheckDirChange`, `AddRule`, `AllowRead`/`AllowWrite`, `DenyRead`/`DenyWrite`, `SetTempWriteAllowed`). |
| **`Classifier`** | Objective command risk classification (`Classify`, `IsAlwaysReadOnly`, `SetCategory`). |
| **`agsh.Hooks`** | Binary host hooks (`BeforeRun`, `BeforeExec`, `BeforeFile`) wired into `agsh.Config.Hooks`. |
| **`BuiltinRegistry`** | Pure-Go in-process commands participating in POSIX pipes/redirections (still gated by `BeforeExec`). |
| **`Sandbox`** | OS/process isolation backend (`auto`, `strict`, `seatbelt`, `landlock`, `off`, or custom `Sandbox` implementation). |
| **`AuditSink`** | Structured execution and file-access audit sink (`AuditFunc`, `OpenAuditFile`, `MultiAuditSink`). |

> **Using `agsh` inside `axle.Open`**: Pass shell runtime knobs (`Builtins`, `BaseEnv`, `OutputLimit`, `ArtifactDir`, `AuditLog`, `Audit`) via `axle.Config.Workspace.Shell` (`*workspace.ShellOptions`); `bash` inherits `Tools.Timeout`. Pass permission rules (`Mode`, `Sandbox`, `Path`, `Command`, `Env`) via `axle.Config.Permission.Rules`.

---

## 3. Standalone CLI

Install the SDK or CLI:

```sh
go get github.com/skoowoo/axle/agsh                       # Go SDK
go install github.com/skoowoo/axle/agsh/cmd/agsh@latest   # Standalone CLI
```

Common commands:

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

## 4. Examples

### Go SDK: Sandboxed Shell with `PathGuard`, Hooks & Audit Log

```go
func main() {
	agsh.MaybeRunTrampoline() // Required on line 1 for Linux Landlock (no-op on macOS)

	ws, _ := os.Getwd()
	pg := agsh.NewPathGuard(agsh.PathGuardConfig{
		Root: ws,
		Rules: []agsh.BoundaryRule{
			{Deny: true, Op: agsh.FileWrite, Path: ".git/hooks", Reason: "hooks are protected"},
			{Deny: true, Op: agsh.FileWrite, Path: ".git/config", Reason: "git config is protected"},
		},
	})
	sb, _ := agsh.ResolveSandbox("auto")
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
	if err != nil {
		log.Fatal(err)
	}
	defer sh.Close()

	res := sh.Run(context.Background(), "go test ./...")
	fmt.Printf("exit=%d denied=%v\n%s", res.ExitCode, res.Denied, res.Stdout.Text)
}
```

### Standalone Shell Configuration (`agsh.json`)

Full template in [agsh/config.example.json](../agsh/config.example.json) (load opt-in via `agsh.LoadConfigFile`):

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

> When using Axle's CLI/TUI/ACP or `axle.Open`, declarative permission files use [`permissions.json`](./permissions.md#6-declarative-rules-files) (`permission.Rules`), while shell runtime knobs live on `agsh.json` (standalone) or `axle.Config.Workspace.Shell` (SDK).
