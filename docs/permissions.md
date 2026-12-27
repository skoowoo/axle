# Permissions, Approvals & Security Boundaries

Axle's permission model is built on **two orthogonal dimensions**:

1. **Restriction Level (`PermissionMode` / `agsh.FileConfig` / `PermissionPolicy`)** defines the autonomous fence (`Allow`), soft fence (`Ask`), and hard red lines (`Deny`).
2. **Approval Behavior (`runtime.Approver`)** decides what happens when an action hits a soft fence (`Ask`): if `Approver` is set, prompt or suspend for human confirmation; if `Approver` is `nil`, fail closed (`Deny`). Hard red lines and OS kernel sandbox blocks always fail closed and can never be bypassed by approval.

```text
PermissionPolicy > Workspace.Shell > PermissionMode (default: standard)
```

- **Command policy (Shell AST + post-expansion `argv`)**: Governed by `agsh` command rules (`Mode`, `Allow`/`Ask`/`Deny`, `DenyCatastrophicRM`).
- **Path boundaries**: Enforced by the OS kernel sandbox (Seatbelt / Landlock) for child processes and by `agsh.PathGuard` for host-process I/O (`LocalFS` `read`/`edit`/`write`, shell redirections, `cd`) — no best-effort user-space `argv` path guessing.
- **Custom Go & MCP tools**: Governed by `PermissionMode` or `PermissionPolicyFunc`.
- **Approval UX**: Governed solely by `Approver` (blocking prompt, cross-process suspend, or unattended fail-closed when `nil`).

---

## 1. Pick Your Setup

| Goal | What to Configure |
| :--- | :--- |
| Safe out-of-the-box 8/10 autonomy with hard red lines | Nothing (default `permission.ModeStandard`) |
| Pick one of 4 monotonic restriction levels | `Config.PermissionMode` (`ModeReadOnly` / `ModeSupervised` / `ModeStandard` / `ModePermissive`) |
| Terminal prompt / IM approval card | `Config.Approver` (`ApproverFunc` / `SuspendApprover()`) |
| Unattended fail-closed execution | Omit `Approver` (or wrap with `permission.DenyOnAsk(pol)`) |
| Custom rules for Go or MCP tools | `Config.PermissionPolicy` (`PermissionPolicyFunc`) |
| Fine-grained paths, shell rules, strict read isolation, or no-network sandbox | `Config.Workspace.Shell` (`agsh.FileConfig`, optionally starting from `permission.FileConfig(mode)`) |

---

## 2. Four Built-In Restriction Levels (`PermissionMode`)

Levels are ordered monotonically from strictest to loosest. All four keep hard red lines (`sudo`/`dd`/catastrophic `rm`, `.git/hooks`, `.git/config`, `.axle/agsh.json`, `~/.config/axle`, sensitive host paths/env vars) and OS sandbox workspace write containment:

| Level | Allowed Autonomously (`Allow`) | Soft Fence (`Ask` → `Approver`, or `Deny` if `nil`) | Hard Red Lines & OS Sandbox (`Deny`) |
| :--- | :--- | :--- | :--- |
| `permission.ModeReadOnly` | Read-only tools and read-only commands | None (all mutations are `Deny`, never prompts) | All writes, mutations, non-read-only tools; OS sandbox `AllowWrite: false`, `Network: none` |
| `permission.ModeSupervised` | Read-only tools and read-only commands | All writes (`edit`/`write`), mutating/unknown/network commands, non-read-only custom/MCP tools | Hard red lines, out-of-workspace writes, sensitive paths/env |
| `permission.ModeStandard` *(default, 8/10)* | Workspace `read`/`edit`/`write`, builds/tests/scripts (`go`, `python`, `node`, `curl`, `git`), single-file `rm`, non-destructive custom/MCP tools | Destructive commands (`rm -rf`, `git reset --hard`, `git restore .`, `git clean -f`, `docker * prune`, `docker rm/rmi/volume rm`), publishing & container execution (`git push`, `npm/docker/cargo publish`, `docker run/exec`), `destructiveHint` custom/MCP tools | Hard red lines, out-of-workspace writes, sensitive paths/env (`RestrictReads: false` so standard toolchains work frictionlessly) |
| `permission.ModePermissive` | Workspace `read`/`edit`/`write`, non-red-line commands (including `rm -rf <subdir>`, `git push`), custom/MCP tools | None (never prompts) | Minimum hard red lines + OS sandbox workspace write containment & sensitive path denies |

Switch levels live at runtime (e.g., from an IDE or ACP client):

```go
err := h.SetPermissionMode(permission.ModeReadOnly)
```

This atomically updates the agent's policy, prompt mode hint, backing `agsh` engine rules, and OS sandbox network posture while preserving custom rules, session approvals, and PathGuard boundaries.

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

Pair `runtime.SuspendApprover()` with a persistent `SessionDir` (or `SessionStore`). On `Ask`, `Run` persists a checkpoint and returns immediately with `StopReason == "suspended"`; any process can later call `Agent.Resume` with the one-time `Token` (or `Agent.CancelPending` on timeout). See [Embedding Guide §5.4](./embed.md#54-cross-process-suspend-and-resume) and [`examples/suspend_resume/main.go`](../examples/suspend_resume/main.go).

| Dimension | Synchronous (`tui.Bridge` / `ApproverFunc`) | Cross-Process (`runtime.SuspendApprover()`) |
| :--- | :--- | :--- |
| **Waiting** | Blocks goroutine inside `Approve()` | Persists checkpoint, returns immediately |
| **Restarts** | State lost on process exit | Resumable from any process via `Token` |
| **`bash` timing** | Post-expansion inside `agsh` | Pre-flight suspend in `runtime`, executes in `agsh` after approval |

---

## 4. Fine-Grained Control (`PermissionPolicy` & `Workspace.Shell`)

### Custom Tool & MCP Rules (`PermissionPolicy`)

Wrap a base policy with `runtime.PermissionPolicyFunc` to gate custom Go or MCP tools by name, arguments, or metadata (such as `destructiveHint`):

```go
base := permission.NewModePolicy(permission.ModeSupervised)

PermissionPolicy: runtime.PermissionPolicyFunc(func(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
	if strings.HasPrefix(call.Name, "github__list_") {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if dest, _ := spec.Meta["destructiveHint"].(bool); dest {
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "destructive MCP call denied"}, nil
	}
	return base.Evaluate(ctx, call, spec)
}),
```

> To keep `agsh` workspace file boundaries alongside custom tool rules, compile your `agsh.FileConfig` first and use `permission.NewAgshPolicy(eng, cwd)` as `base`.

### Fine-Grained Path, Shell & OS Sandbox Controls (`Workspace.Shell`)

Start from any built-in level via `permission.FileConfig(mode)` (or `workspace.DefaultAgshFileConfig()`), customize any field (for example enabling strict OS kernel read isolation `RestrictReads: true`, disabling network `Network: "none"`, or turning off sandboxing in a container `Backend: "off"`), and pass it via `Workspace.Shell`:

```go
fc, _ := permission.FileConfig(permission.ModeStandard)
fc.Sandbox.Network = "none"                            // "none" | "localhost" | "all"
fc.Path.RestrictReads = true                           // opt into OS kernel strict read isolation
fc.Path.DenyRead = append(fc.Path.DenyRead, "secrets/")
fc.Command.Allow = append(fc.Command.Allow, "git push")

h, err := axle.Open(ctx, axle.Config{
	Router: routerCfg,
	Cwd:    "/path/to/repo",
	Workspace: &axle.WorkspaceConfig{
		Shell: &workspace.AgshConfig{FileConfig: &fc},
	},
})
```

---

## 5. Sub-Agent Security Model

Sub-agents (`axle.NewSubAgentTool`) are structurally locked down for autonomous, low-harm work:
- **Zero approval**: All `Ask` decisions become `Deny` (`permission.DenyOnAsk`), `ask_user` is stripped, and `Suspend` is forbidden.
- **No nesting**: Sub-agents can never spawn nested sub-agents.
- **Isolated temp workspace**: Uses `workspace.SubAgentAgshFileConfig()` — built on `ModeStandard` with `Ask` upgraded to `Deny`, writes limited to the ephemeral temp dir (`DenyTempWrite: true`), OS kernel reads restricted to the temp dir + explicit `ReadOnlyPaths` (`RestrictReads: true`), network disabled (`Network: "none"`), and auto-deleted on exit.

---

## 6. Declarative Policy Files & CLI Mode Override (CLI / TUI / ACP)

When running the CLI, TUI, or ACP server, `agsh` loads policy JSON in precedence order:

1. `--shell-config <path>`
2. `<cwd>/.axle/agsh.json` (project policy)
3. `~/.config/axle/agsh.json` (user policy)
4. Built-in `standard` 8/10 baseline (`permission.FileConfig(permission.ModeStandard)`)

In the CLI, `--permission-mode readonly|supervised|standard|permissive` overrides the restriction level (and OS sandbox network posture) directly on the command line while preserving any custom rules loaded from an `agsh.json` file.

See [CLI & Headless Integration Guide](./cli.md) and [`agsh` Documentation](../agsh/README.md).
