# agsh

**A sandboxed POSIX/Bash shell built for AI agents — embeddable as a lightweight Go SDK or run as a standalone CLI.**

Zero Docker, zero daemon.

### Highlights

- **Bypass-Resistant Command Policy** — Evaluates commands, redirections, and globs *after* shell expansion, with built-in risk classification (`readonly` / `mutating` / `destructive` / `network`), hot-updatable rules, and dry-run `Explain`.
- **Containerless OS Sandbox** — Enforces workspace file boundaries and network modes (`all` / `localhost` / `none`) natively via macOS Seatbelt and Linux Landlock.
- **Built-In Secret & Hang Protection** — Blocks sensitive host paths (SSH/AWS/Docker credentials, `.git/hooks`), scrubs secret environment variables, and disables interactive prompts.
- **Agent-Ready Runtime** — Two-layer runtime: stateless per-`Run` shell execution (zero cwd/env drift) backed by a top-level `Shell` manager that tracks real OS background jobs (`&`, `jobs`, `wait`, `kill`) and cleans up all process groups automatically on `Close()`, plus bounded output with artifact spilling, structured JSONL audit logs, and custom Go builtins.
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

### Policy, Approvals & Sandbox

```go
eng := agsh.NewEngine(agsh.PolicyConfig{
	Mode:      agsh.ModeAsk,
	PathGuard: agsh.NewPathGuard(agsh.PathGuardConfig{Root: ws}),
}).
	Allow("go test", "go build").
	Deny("rm -rf *", "git push --force").
	Ask("git push", "npm publish").
	AddRule(agsh.Rule{Action: agsh.Deny, Category: agsh.CategoryDestructive}).
	DenyRead(agsh.DefaultSensitivePaths()...).
	DenyWrite(".git/hooks", ".git/config")

approver := agsh.ApproverFunc(func(ctx context.Context, req agsh.ApprovalRequest) (bool, error) {
	ok, remember := askUser(ctx, req)
	if ok && remember && req.Decision.Scope != "" {
		eng.Allow(req.Decision.Scope) // Hot-update for the session
	}
	return ok, nil
})

sb, _ := agsh.ResolveSandbox("auto") // "auto" | "strict" | "seatbelt" | "landlock" | "off"
auditSink, _ := agsh.OpenAuditFile(filepath.Join(ws, ".agsh/audit.jsonl"))

sh, err := agsh.New(agsh.Config{
	Dir:      ws,
	Policy:   eng,
	Approver: approver,
	Env:      agsh.EnvConfig{NonInteractive: true, DenySensitive: true},
	Sandbox:  agsh.SandboxConfig{Backend: sb, Network: agsh.NetworkLocalhost},
	Audit:    auditSink,
	Output:   agsh.OutputConfig{MaxBytes: 32 * 1024, MaxLines: 500, Sanitize: true},
	Timeout:  2 * time.Minute,
})
defer sh.Close()

exp := sh.Explain("git status && rm -rf tmp") // Dry-run analysis
res := sh.Run(context.Background(), "go test ./...")
```

Opt-in JSON policy loading (never automatic in SDK):

```go
fc, err := agsh.LoadConfigFile("agsh.json") // or agsh.ParseConfig(jsonBytes)
cfg, eng, err := fc.BuildConfig(ws, "")
sh, err := agsh.New(cfg)
```

In-process Go builtins (still policy-checked):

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
agsh doctor                                               # Check OS sandbox support (--json)
agsh -c "git status && go list ./..."                     # Run in default ask mode + auto sandbox
agsh --mode readonly -c "git log --oneline -5"            # Read-only mode
agsh ./script.sh                                          # Run script file (or pipe via stdin)
agsh --config agsh.json --json -c "go test ./..."         # Custom policy + JSON output
agsh explain --mode readonly "git status && rm -rf tmp"   # Dry-run policy analysis
```

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-c "<script>"` | — | Execute command string (omit for script file or stdin) |
| `--config <file\|->` | `~/.config/agsh/config.json` | JSON policy file (`-` disables auto-loading) |
| `--mode <readonly\|ask\|allowlist\|bypass>` | `ask` | Baseline policy mode |
| `--cwd <dir>` | Current directory | Working directory & workspace root |
| `--json` | `false` | Structured JSON output |

Exit codes: `0` ok · external exit code · `2` flag/config/syntax error · `124` timeout · `126` policy denied · `127` command not found.

---

## Policy Modes & Configuration

Precedence: `Explicit Deny > Explicit Ask > Explicit Allow > Baseline Mode`

| Mode | Read-Only | Mutating / Unknown | Writes | Use Case |
| :--- | :--- | :--- | :--- | :--- |
| `readonly` | Allow | Deny | Deny | Exploration |
| `ask` *(default)* | Allow | Ask | Ask | Interactive agents |
| `allowlist` | Deny | Deny | Deny | Strict explicit allowlist |
| `bypass` | Allow | Allow | Allow | Trusted automation (still enforces `Deny` & `PathGuard`) |

CLI config template (full schema in [config.example.json](../agsh/config.example.json)):

```json
{
  "mode": "ask",
  "timeout": "2m",
  "command": {
    "allow": ["go test", "go build"],
    "deny": ["rm -rf /", "git push --force"],
    "ask": ["git push", "npm publish"],
    "deny_categories": ["destructive"],
    "deny_catastrophic_rm": true
  },
  "path": {
    "root": ".",
    "deny_write": [".git/hooks", ".git/config"],
    "deny_sensitive_paths": true
  },
  "env": { "non_interactive": true, "deny_sensitive": true },
  "sandbox": { "backend": "auto", "network": "all" },
  "output": { "max_bytes": 32768, "max_lines": 500, "sanitize": true }
}
```

---

## Core API

| Type | Key Methods / Fields |
| :--- | :--- |
| **`DefaultEngine`** | `Allow`, `Deny`, `Ask`, `AddRule`, `RemoveRule`, `SetMode` · `AllowRead`, `AllowWrite`, `DenyRead`, `DenyWrite`, `AskRead`, `AskWrite` |
| **`Shell`** | `Run(ctx, script)`, `Explain(script)`, `IsReadOnlyScript(script)`, `EnvironmentInfo()`, `Dir()`, `SetNetworkMode(mode)`, `BackgroundJobs()`, `WaitBackground()`, `Reset()`, `Close()` |
| **`Result`** | `RunID`, `ExitCode`, `Cwd`, `DurationMs`, `TimedOut`, `Denied`, `DenyReason`, `BackgroundJobs`, `Stdout`/`Stderr` (`Text`, `Truncated`, `ArtifactPath`), `Err` |
