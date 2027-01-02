# Permissions, Approvals & Security Boundaries

Axle's security architecture is built on **two orthogonal layers**:

1. **Hard Boundary (`agsh` + OS Kernel Sandbox)** — Binary (`Allow` / `Deny`). Defines what the environment can physically touch: filesystem read/write scope, sensitive path & environment protection, and network posture (`all` / `none`). One `PathGuard` source of truth compiles into both user-space checks (`LocalFS` `read`/`edit`/`write`, shell redirections, `cd`) and the OS kernel sandbox (macOS Seatbelt / Linux Landlock). **Never bypassable by approvals or child processes.**
2. **Permission Rules & Approvals (`permission` + `runtime.Approver`)** — Three-way (`Allow` / `Ask` / `Deny`). Inside the hard boundary, governs autonomous actions vs. human approval via four monotonic modes plus minimal delta rules. Whenever `Approver` is `nil`, every `Ask` fails closed (`Deny`).

```text
Hard Boundary (OS Sandbox + PathGuard + Immutable Red Lines)
  > Permission.Checkers (layered Go/MCP tool rules; PermissionPass falls through)
  > Permission.Rules (mode baseline + explicit delta rules; default: standard)
```

### Strict Separation of Mechanism and Permission

- **`agsh/`** owns pure shell execution, OS sandboxing, binary `PathGuard`, env scrubbing, and objective command classification—zero knowledge of modes, `Ask`, or approvals.
- **`workspace/`** owns `LocalFS` and `AgshExec`—zero dependency on `permission/`.
- **`permission/`** owns the rule engine (`*permission.Engine`, `permission.Rules`) and shell hooks driving all tools uniformly (`read`, `edit`, `write`, `bash`, MCP, and custom Go tools).

---

## 1. Choosing Your Setup

Start with two settings on `axle.Config.Permission`: **`Rules`** (mode + optional deltas) and **`Approver`**.

| Goal | Configuration |
| :--- | :--- |
| Safe out-of-the-box autonomy with hard red lines | Leave defaults (`permission.ModeStandard`) |
| Pick one of 4 monotonic restriction levels | Set `Permission.Rules.Mode` (`ModeReadOnly` / `ModeSupervised` / `ModeStandard` / `ModePermissive`) |
| Terminal / desktop confirmation prompt | Set `Permission.Approver` (`runtime.ApproverFunc`); return `*runtime.UserRejectionError` to send user feedback back to the model |
| Web / IM async approval card | Set `Permission.Approver` to `runtime.SuspendApprover()` with a persistent `Session.Dir` / `Session.Store` |
| Unattended fail-closed execution | Leave `Permission.Approver` nil (or wrap with `permission.DenyOnAsk`) |
| Custom path, command, env, or offline sandbox rules | Add delta fields on `Permission.Rules` or `permissions.json` |
| Custom Go or MCP tool policies | Add `Permission.Checkers` returning `runtime.PermissionPass` for unhandled tools |

---

## 2. Four Built-In Restriction Levels (`permission.Mode`)

Modes are ordered strictly from tightest to loosest. All four preserve immutable hard red lines (`sudo`, `dd`, catastrophic `rm`, `.git/hooks`, `.git/config`, `.axle/permissions.json`, `~/.config/axle`, sensitive host credentials & env vars) and OS sandbox workspace write containment:

| Mode | Allowed Autonomously (`Allow`) | Soft Fence (`Ask` → `Approver`, or `Deny` if `nil`) | Hard Red Lines & OS Sandbox (`Deny`) |
| :--- | :--- | :--- | :--- |
| `readonly` | Read-only tools and read-only commands | None (all mutations are denied, never prompts) | All writes, mutations, non-read-only tools; OS sandbox `AllowWrite: false`, `Network: none` |
| `supervised` | Read-only tools and read-only commands | All writes (`edit`/`write`), mutating/unknown/network commands, non-read-only custom/MCP tools | Hard red lines, out-of-workspace writes, sensitive paths/env |
| `standard` *(default)* | Workspace `read`/`edit`/`write`, builds/tests/scripts (`go`, `python`, `node`, `curl`, `git`), single-file `rm`, non-destructive custom/MCP tools | Destructive commands (`rm -rf`, `git reset --hard`, `git clean -f`, `docker rm/prune`), publishing & containers (`git push`, `publish`, `docker run/exec`), destructive custom/MCP tools (`Annotations.Destructive`) | Hard red lines, out-of-workspace writes, sensitive paths/env (`Path.DefaultRead: "allow"` for frictionless toolchains) |
| `permissive` | Workspace `read`/`edit`/`write`, non-red-line commands (including `rm -rf <subdir>`, `git push`), custom/MCP tools | None (never prompts) | Immutable hard red lines + OS sandbox workspace write containment & sensitive path denies |

Call `h.SetPermissionMode(mode)` at runtime to switch modes live—this atomically updates the checker, live `*permission.Engine`, `PathGuard`, and OS sandbox write/network posture while preserving explicit delta rules and any explicit `network: "none"` lock.

---

## 3. Synchronous vs. Asynchronous Approvals

| Dimension | Synchronous (`ApproverFunc` / TUI) | Cross-Process Async (`runtime.SuspendApprover()`) |
| :--- | :--- | :--- |
| **Execution** | Blocks inside `Approve()` until the user responds | Persists a checkpoint to `SessionStore` and returns immediately with `StopSuspended` |
| **Across restarts** | State ends if the process exits | Any process resumes later via `h.ResumeSuspended` with the one-time `Token` (or aborts via `h.CancelPending`) |
| **`bash` timing** | Post-expansion inside `agsh` | Pre-flight suspend in `tool.Runner`, executes inside `agsh` after approval |

See [Embedding Guide (Cross-Process Suspend and Resume)](./embed.md#cross-process-suspend-and-resume) and [`examples/suspend_resume/main.go`](../examples/suspend_resume/main.go).

---

## 4. Fine-Grained Rules, Checkers & Enforcement Notes

- **Layered Go/MCP checkers (`Permission.Checkers`)**: Evaluated ahead of the `Mode` baseline and survive live `SetPermissionMode` switches. Return `runtime.PermissionPass` for calls you do not govern so `agsh` and mode guardrails stay intact.
- **Delta rules (`Permission.Rules`)**: Express only what differs from the chosen mode—for example `Sandbox.Network: "none"`, `Path.DefaultRead: "deny"`, `Path.DenyRead` / `DenyWrite`, `Command.Allow` / `Ask` / `Deny`, or `Env.Allow` / `Deny`.
- **Live inspection & hot updates**: Inspect OS sandbox status and warnings via `h.ShellEnvironmentInfo()`, or update the live engine via `h.PermissionEngine()`.
- **User-space vs. kernel-space enforcement**: Command rules (`command.allow`/`ask`/`deny`) govern direct commands invoked in `agsh`. Child processes spawned by interpreters (`python`, `node`, `make`) are contained by the OS kernel sandbox (`PathGuard` + `network`). Under `sandbox.backend = "auto"`, missing kernel enforcement surfaces a warning in `ShellEnvironmentInfo().SandboxWarning`; set `sandbox.backend = "strict"` to fail closed instead.

---

## 5. Sub-Agent Security Model

Isolated sub-agents (`axle.NewSubAgentTool`) run under a locked-down security posture (`permission.SubAgentPreset()`):

- **Zero approval & no nesting**: Every `Ask` fails closed (`permission.DenyOnAsk` + `runtime.DenyApprover()`), `ask_user` and `Suspend` are forbidden, and nested sub-agents are structurally stripped and rejected.
- **Ephemeral write isolation**: Writes are strictly confined to a fresh temporary workspace deleted on exit (`Sandbox.IsolateWrites: true`, redirecting `TMPDIR`, `XDG_CACHE_HOME`, and `GOCACHE` inside the scratch directory) with `Sandbox.Network: "none"` by default.
- **Read-only parent inheritance**: The parent workspace is inherited read-only, and non-sensitive host reads are allowed by default while hard-denying sensitive credential paths (customizable via `SubAgentConfig.Rules`).

---

## 6. Declarative Rules Files

CLI, TUI, and ACP load `permissions.json` automatically in precedence order (the active rules file is always write-protected):

1. `--permission-rules <path>`
2. `<cwd>/.axle/permissions.json` *(or legacy `<cwd>/.axle/policy.json`)*
3. `~/.config/axle/permissions.json` *(or legacy `~/.config/axle/policy.json`)*
4. Built-in `standard` preset

Passing `--permission-mode` overrides the mode baseline and OS sandbox write/network posture while preserving explicit delta rules from the file.

---

## 7. Examples

### Declarative `permissions.json` (Mode + Minimal Delta)

```json
{
  "mode": "standard",
  "sandbox": { "backend": "auto", "network": "all" },
  "path": { "default_read": "allow", "deny_read": ["secrets/"] },
  "command": { "allow": ["git push"], "deny": ["curl"] },
  "env": { "allow": ["GITHUB_TOKEN"] }
}
```

### Go SDK: Offline Sandbox + Custom Tool Checker + Approval Callback

```go
h, err := axle.Open(ctx, axle.Config{
	Model:     axle.ModelConfig{Router: routerCfg},
	Workspace: axle.WorkspaceConfig{Cwd: "/path/to/repo"},
	Permission: axle.PermissionConfig{
		Rules: &permission.Rules{
			Mode:    permission.ModeStandard,
			Sandbox: permission.SandboxRules{Network: "none"},
			Path:    permission.PathRules{DenyRead: []string{"secrets/"}},
		},
		Checkers: []runtime.PermissionChecker{
			runtime.PermissionCheckerFunc(func(_ context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
				if spec.Annotations.Destructive {
					return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "destructive tool"}, nil
				}
				return runtime.PermissionDecision{Action: runtime.PermissionPass}, nil
			}),
		},
		Approver: runtime.ApproverFunc(func(_ context.Context, call runtime.ToolCall, reason string) (bool, error) {
			return confirmPrompt(call.Name, reason), nil
		}),
	},
})
```

See [CLI & Headless Integration Guide](./cli.md) and [`agsh` Agent Shell](./agsh.md).
