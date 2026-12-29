# Permissions, Approvals & Security Boundaries

Axle's security model is built on **two orthogonal layers**:

1. **Hard Boundary (`agsh` + OS Kernel Sandbox)** — Binary (`Allow` / `Deny`). Defines what the environment can physically touch: filesystem read/write scope, sensitive path & env protection, and network (`all` / `none`). Compiled from one `PathGuard` source of truth into both user-space (`LocalFS` `read`/`edit`/`write`, shell redirections, `cd`) and the OS kernel (macOS Seatbelt / Linux Landlock). **Never bypassable by approvals or child processes.**
2. **Permission Rules & Approvals (`permission` + `runtime.Approver`)** — Three-way (`Allow` / `Ask` / `Deny`). Inside the hard boundary, defines autonomous autonomy vs. human approval via 4 monotonic modes (`readonly` / `supervised` / `standard` / `permissive`) plus minimal delta overrides. When `Approver` is `nil`, `Ask` fails closed (`Deny`).

```text
Hard Boundary (OS Sandbox + PathGuard + Immutable Red Lines)
  > Permission.Checkers (Engine-evaluated Go/MCP overrides)
  > Permission.Rules (mode baseline + explicit delta rules; default mode: standard)
```

- **Mechanism vs. permission separation**:
  - **`agsh/`** owns pure shell execution, OS sandboxing, binary `PathGuard`, env scrubbing, and objective command classification (`Classifier`, `Inspect`, `IsReadOnlyScript`) — zero concept of modes, `Ask`, or human approvals.
  - **`workspace/`** owns `LocalFS` (delegating all bound-`PathGuard` checks directly to `PathGuard`) and `AgshExec` — zero dependency on `permission/`.
  - **`permission/`** owns the unified rule engine (`*permission.Engine`, `permission.Rules`) and shell hooks (`permission.NewShellHooks`) driving all tools (`read`/`edit`/`write`/`bash`/MCP/custom).

---

## 1. Pick Your Setup

Start with two knobs: **`permissions.json` / `Permission.Rules`** and **`Permission.Approver`**. Mode lives on `Rules.Mode`. Everything else is an optional delta.

| Goal | What to Configure |
| :--- | :--- |
| Safe out-of-the-box 8/10 autonomy with hard red lines | Nothing (default `permission.ModeStandard`) |
| Pick one of 4 monotonic restriction levels | `Permission.Rules.Mode` (`ModeReadOnly` / `ModeSupervised` / `ModeStandard` / `ModePermissive`) |
| Terminal prompt / IM approval card | `Permission.Approver` (`runtime.ApproverFunc` / `runtime.SuspendApprover()`) |
| Unattended fail-closed execution | Omit `Permission.Approver` (or wrap with `permission.DenyOnAsk(pol)`) |
| Custom paths, command overrides, strict read isolation, or offline sandbox | `Permission.Rules` or `permissions.json` (minimal delta, or starting from `permission.Preset(mode)`) |
| Custom rules for Go or MCP tools | `Permission.Checkers` (`runtime.PermissionCheckerFunc` returning `runtime.PermissionPass` when unhandled) |

---

## 2. Four Built-In Restriction Levels (`permission.Mode`)

Levels are ordered monotonically from strictest to loosest. All four keep immutable hard red lines (`sudo`/`dd`/catastrophic `rm`, `.git/hooks`, `.git/config`, `.axle/permissions.json`, `.axle/policy.json`, `~/.config/axle`, sensitive host paths & env vars) and OS sandbox workspace write containment:

| Level | Allowed Autonomously (`Allow`) | Soft Fence (`Ask` → `Approver`, or `Deny` if `nil`) | Hard Red Lines & OS Sandbox (`Deny`) |
| :--- | :--- | :--- | :--- |
| `permission.ModeReadOnly` | Read-only tools and read-only commands | None (all mutations are `Deny`, never prompts) | All writes, mutations, non-read-only tools; OS sandbox `AllowWrite: false`, `Network: none` |
| `permission.ModeSupervised` | Read-only tools and read-only commands | All writes (`edit`/`write`), mutating/unknown/network commands, non-read-only custom/MCP tools | Hard red lines, out-of-workspace writes, sensitive paths/env |
| `permission.ModeStandard` *(default, 8/10)* | Workspace `read`/`edit`/`write`, builds/tests/scripts (`go`, `python`, `node`, `curl`, `git`), single-file `rm`, non-destructive custom/MCP tools | Destructive commands (`rm -rf`, `git reset --hard`, `git restore .`, `git clean -f`, `docker * prune`, `docker rm/rmi/volume rm`), publishing & container execution (`git push`, `npm/docker/cargo publish`, `docker run/exec`), destructive custom/MCP tools (`Annotations.Destructive`) | Hard red lines, out-of-workspace writes, sensitive paths/env (`Path.DefaultRead: "allow"` so standard toolchains work frictionlessly) |
| `permission.ModePermissive` | Workspace `read`/`edit`/`write`, non-red-line commands (including `rm -rf <subdir>`, `git push`), custom/MCP tools | None (never prompts) | Immutable hard red lines + OS sandbox workspace write containment & sensitive path denies |

Switch levels live at runtime (e.g., from an IDE or ACP client):

```go
err := h.SetPermissionMode(permission.ModeReadOnly)
```

This atomically updates the agent's permission checker, live `*permission.Engine`, `PathGuard`, and OS sandbox posture (`AllowWrite`, `Network`) while preserving explicit user delta rules and any explicit `network: "none"` setting.

---

## 3. Approval Callbacks (`Approver`)

### Synchronous (Terminal / Desktop)

```go
Approver: runtime.ApproverFunc(func(ctx context.Context, call runtime.ToolCall, reason string) (bool, error) {
	if !confirmPrompt(call.Name, reason) {
		// Returning *runtime.UserRejectionError feeds feedback cleanly back to the model
		return false, &runtime.UserRejectionError{Reason: "do not modify production config"}
	}
	return true, nil
}),
```

### Asynchronous Cross-Process (Web / IM Cards / Serverless)

Pair `runtime.SuspendApprover()` with a persistent `Session.Dir` (or `Session.Store`). On `Ask`, `Run` persists a checkpoint and returns immediately with `StopReason == "suspended"`; any process can later call `Session.ResumeSuspended` with the one-time `Token` (or `Session.CancelPending` on timeout). See [Embedding Guide §5.4](./embed.md#54-cross-process-suspend-and-resume) and [`examples/suspend_resume/main.go`](../examples/suspend_resume/main.go).

| Dimension | Synchronous (`tui.Bridge` / `ApproverFunc`) | Cross-Process (`runtime.SuspendApprover()`) |
| :--- | :--- | :--- |
| **Waiting** | Blocks goroutine inside `Approve()` | Persists checkpoint, returns immediately |
| **Restarts** | State lost on process exit | Resumable from any process via `Token` |
| **`bash` timing** | Post-expansion inside `agsh` | Pre-flight suspend in `runtime`, executes in `agsh` after approval |

---

## 4. Fine-Grained Control (`Permission.Checkers` & `Permission.Rules`)

### Custom Tool & MCP Rules (`Permission.Checkers`)

Layer custom Go or MCP tool rules ahead of Axle's `Mode`/`agsh` baseline via `Permission.Checkers` — return `runtime.PermissionPass` (`""`) for calls you do not govern so `agsh` guardrails stay intact and survive `h.SetPermissionMode(...)`:

```go
Permission: axle.PermissionConfig{
	Rules: &permission.Rules{Mode: permission.ModeStandard},
	Checkers: []runtime.PermissionChecker{
		runtime.PermissionCheckerFunc(func(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
			if strings.HasPrefix(call.Name, "github__list_") {
				return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
			}
			if spec.Annotations.Destructive {
				return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "destructive MCP call denied"}, nil
			}
			return runtime.PermissionDecision{Action: runtime.PermissionPass}, nil
		}),
	},
}
```

### Fine-Grained Path, Shell & OS Sandbox Controls (`Permission.Rules`)

Pass a minimal delta `&permission.Rules{...}` (or start from `permission.Preset(mode)`) via `Permission.Rules`:

```go
fc := permission.Rules{
	Mode: permission.ModeStandard,
	Sandbox: permission.SandboxRules{
		Network: "none", // "all" (default) | "none"
	},
	Path: permission.PathRules{
		DefaultRead: "deny", // "allow" (default) | "deny" outside workspace + allow_read
		DenyRead:    []string{"secrets/"},
	},
	Command: permission.CommandRules{
		Allow: []string{"git push"},
	},
}

h, err := axle.Open(ctx, axle.Config{
	Model:     axle.ModelConfig{Router: routerCfg},
	Workspace: axle.WorkspaceConfig{Cwd: "/path/to/repo"},
	Permission:    axle.PermissionConfig{Rules: &fc},
})
```

Inspect active OS sandbox capabilities and any degradation warning via `h.ShellEnvironmentInfo()`, or hot-update the live engine via `h.PermissionEngine()` (e.g. `AllowCommand`, `DenyCommand`, or `PathGuard().AllowWrite` / `DenyRead`).

**Note on user-space vs. kernel-space enforcement**:
- Command rules (`command.allow`/`ask`/`deny`) govern direct commands invoked in `agsh` (`BeforeExec`). Child processes spawned by interpreters (`python`, `node`, `sh`, `make`) are contained by the OS kernel sandbox (`PathGuard` boundary + `network`).
- OS sandboxes enforce concrete directory/file prefixes. When `sandbox.backend` is `"auto"` and no enforcing OS sandbox is available (or the host kernel cannot enforce `network: "none"`), `ShellEnvironmentInfo().SandboxWarning` surfaces a warning; set `sandbox.backend = "strict"` to fail closed instead.

---

## 5. Sub-Agent Security Model

Sub-agents (`axle.NewSubAgentTool`) are structurally locked down for autonomous, parallel auxiliary work:
- **Zero approval**: assembly wraps the child checker in `permission.DenyOnAsk`. Runtime defaults the child Approver to `runtime.DenyApprover` and still rejects leftover `Ask` inside a sub-agent scope. `ask_user` is stripped, and `Suspend` is forbidden.
- **No nesting**: Runtime strips nested sub-agent and interactive tools from the child tool list and rejects them at dispatch.
- **Isolated ephemeral workspace + broad non-sensitive reads**: Uses `permission.SubAgentPreset()` — `ModeStandard` with `Ask` failing closed, `Sandbox.IsolateWrites: true` (confines writes strictly to the ephemeral temp workspace — no host `/tmp` or host `~/.cache`/`GOCACHE` writes, with `TMPDIR`/`XDG_CACHE_HOME`/`GOCACHE` redirected inside the temp workspace), `Sandbox.Network: "none"`, and parent workspace directories automatically inherited read-only. By default (`Path.DefaultRead: "allow"`), both `read` and `bash` allow non-sensitive host reads while hard-denying sensitive credential paths; customize via `SubAgentConfig.Rules` (e.g., setting `Path.DefaultRead = "deny"` or adding `DenyRead`).

---

## 6. Declarative Rules Files & CLI Mode Override (CLI / TUI / ACP)

When running the CLI, TUI, or ACP server, Axle loads declarative `permission.Rules` JSON in precedence order:

1. `--permission-rules <path>`
2. `<cwd>/.axle/permissions.json` (project rules)
3. `<cwd>/.axle/policy.json` (legacy project rules)
4. `~/.config/axle/permissions.json` (user rules)
5. `~/.config/axle/policy.json` (legacy user rules)
6. Built-in `standard` preset (`permission.Preset(permission.ModeStandard)`)

Declarative `permissions.json` files are **mode + minimal delta** (immutable hard red lines and sensitive path/env protection are always enforced automatically):

```json
{
  "mode": "standard",
  "sandbox": {
    "backend": "auto",
    "network": "all"
  },
  "path": {
    "default_read": "allow",
    "deny_read": ["secrets/"],
    "deny_write": [".git/hooks", ".git/config"]
  },
  "command": {
    "allow": ["git push"],
    "ask": [],
    "deny": ["curl"]
  },
  "env": {
    "allow": ["GITHUB_TOKEN"],
    "deny": []
  }
}
```

In the CLI, `--permission-mode readonly|supervised|standard|permissive` overrides the active mode baseline (and OS sandbox write/network posture) while cleanly preserving all explicit delta rules in `permissions.json`.

See [CLI & Headless Integration Guide](./cli.md) and [`agsh` Documentation](./agsh.md).
