# Permissions, Approvals & Security Boundaries

Axle's permission model is built on **two orthogonal dimensions**:

1. **Permission Policy (`permission.Engine` / `permission.PolicyConfig` / `PermissionMode` / `PermissionPolicy`)** defines the autonomous fence (`Allow`), soft fence (`Ask`), and hard red lines (`Deny`) using one vocabulary (`runtime.PermissionAction`).
2. **Approval Behavior (`runtime.Approver`)** decides what happens when an action hits a soft fence (`Ask`): if `Approver` is set, prompt or suspend for human confirmation; if `Approver` is `nil`, fail closed (`Deny`). Hard red lines and OS kernel sandbox blocks always fail closed and can never be bypassed by approval.

```text
Safety.Policy > Safety.Policies > Safety.FileConfig / Safety.Rules / Safety.PathRules > Safety.Mode (default: standard)
```

- **Mechanism vs. Policy separation**:
  - **`agsh/`** is the pure shell execution, OS sandbox, binary `PathGuard`, and objective fact layer (`Classifier`, `Inspect`, `NormalizeCommandArgv`, binary hooks `BeforeRun`/`BeforeExec`/`BeforeFile`/`BeforeDir`) — it has zero concept of modes, `Allow`/`Ask`/`Deny`, or human approvals.
  - **`workspace/`** is a pure filesystem & shell executor (`LocalFS`, `AgshExec`) with zero dependency on `permission/`.
  - **`permission/`** is the single unified rule engine (`*permission.Engine`, `permission.PolicyConfig`, `permission.Controller`) and approval bridge (`permission.NewShellHooks`) driving all tools (`read`/`edit`/`write`/`bash`/MCP/custom) through `runtime.PermissionAction`, `ToolSpec.Annotations`, `runtime.ResourceInspector`, and `runtime.Approver`.
- **Path boundaries**: Enforced by the OS kernel sandbox (Seatbelt / Landlock) for child processes and by `agsh.PathGuard` for host-process I/O (`LocalFS` `read`/`edit`/`write`, shell redirections, `cd`) — no best-effort user-space `argv` path guessing.
- **Custom Go & MCP tools**: Governed by `permission.Engine` (`PermissionMode` preset) or layered `Safety.Policies` (`PermissionPolicyFunc`).
- **Approval UX**: Governed solely by `runtime.Approver` (blocking prompt, cross-process suspend, or unattended fail-closed when `nil`).

---

## 1. Pick Your Setup

| Goal | What to Configure |
| :--- | :--- |
| Safe out-of-the-box 8/10 autonomy with hard red lines | Nothing (default `permission.ModeStandard`) |
| Pick one of 4 monotonic restriction levels | `Safety.Mode` (`ModeReadOnly` / `ModeSupervised` / `ModeStandard` / `ModePermissive`) |
| Terminal prompt / IM approval card | `Safety.Approver` (`runtime.ApproverFunc` / `runtime.SuspendApprover()`) |
| Unattended fail-closed execution | Omit `Safety.Approver` (or wrap with `permission.DenyOnAsk(pol)`) |
| Custom rules for Go or MCP tools | `Safety.Policies` (`runtime.PermissionPolicyFunc` returning `runtime.PermissionPass` when unhandled) |
| Fine-grained paths, shell rules, strict read isolation, or no-network sandbox | `Safety.FileConfig`, `Safety.Rules`, `Safety.PathRules` (optionally starting from `permission.Preset(mode)`) |

---

## 2. Four Built-In Restriction Levels (`PermissionMode`)

Levels are ordered monotonically from strictest to loosest. All four keep hard red lines (`sudo`/`dd`/catastrophic `rm`, `.git/hooks`, `.git/config`, `.axle/policy.json`, `~/.config/axle`, sensitive host paths/env vars) and OS sandbox workspace write containment:

| Level | Allowed Autonomously (`Allow`) | Soft Fence (`Ask` → `Approver`, or `Deny` if `nil`) | Hard Red Lines & OS Sandbox (`Deny`) |
| :--- | :--- | :--- | :--- |
| `permission.ModeReadOnly` | Read-only tools and read-only commands | None (all mutations are `Deny`, never prompts) | All writes, mutations, non-read-only tools; OS sandbox `AllowWrite: false`, `Network: none` |
| `permission.ModeSupervised` | Read-only tools and read-only commands | All writes (`edit`/`write`), mutating/unknown/network commands, non-read-only custom/MCP tools | Hard red lines, out-of-workspace writes, sensitive paths/env |
| `permission.ModeStandard` *(default, 8/10)* | Workspace `read`/`edit`/`write`, builds/tests/scripts (`go`, `python`, `node`, `curl`, `git`), single-file `rm`, non-destructive custom/MCP tools | Destructive commands (`rm -rf`, `git reset --hard`, `git restore .`, `git clean -f`, `docker * prune`, `docker rm/rmi/volume rm`), publishing & container execution (`git push`, `npm/docker/cargo publish`, `docker run/exec`), destructive custom/MCP tools (`Annotations.Destructive`) | Hard red lines, out-of-workspace writes, sensitive paths/env (`Path.DefaultRead: "allow"` so standard toolchains work frictionlessly) |
| `permission.ModePermissive` | Workspace `read`/`edit`/`write`, non-red-line commands (including `rm -rf <subdir>`, `git push`), custom/MCP tools | None (never prompts) | Minimum hard red lines + OS sandbox workspace write containment & sensitive path denies |

Switch levels live at runtime (e.g., from an IDE or ACP client):

```go
err := h.SetPermissionMode(permission.ModeReadOnly)
```

This atomically updates the agent's policy, prompt mode hint, live `*permission.Engine` defaults/preset rules, and OS sandbox posture (`AllowWrite`, `Network`) while preserving custom rules, session approvals, and PathGuard boundaries.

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

## 4. Fine-Grained Control (`Safety.Policies` & `Safety.FileConfig`)

### Custom Tool & MCP Rules (`Safety.Policies`)

Layer custom Go or MCP tool rules ahead of Axle's `Mode`/`agsh` baseline via `Safety.Policies` — return `runtime.PermissionPass` (`""`) for calls you do not govern so `agsh` guardrails stay intact and survive `h.SetPermissionMode(...)`:

```go
Safety: axle.SafetyConfig{
	Mode: axle.ModeStandard,
	Policies: []runtime.PermissionPolicy{
		runtime.PermissionPolicyFunc(func(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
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

> Use `Safety.Policy` (singular) only when you want to completely replace the built-in `Mode`/`agsh` policy.

### Fine-Grained Path, Shell & OS Sandbox Controls (`Safety.FileConfig`)

Start from any built-in preset via `permission.Preset(mode)`, customize any field (for example enabling allowlist-only OS kernel reads `Path.DefaultRead = "deny"`, disabling network `Network: "none"`, or turning off sandboxing in a container `Backend: "off"`), and pass it via `Safety.PolicyConfig` (or attach programmatic `Safety.CommandRules` / `Safety.PathRules`):

```go
fc, _ := permission.Preset(permission.ModeStandard)
fc.Sandbox.Network = "none"                            // "none" | "localhost" | "all"
fc.Path.DefaultRead = "deny"                           // "allow" (default) | "ask" | "deny" outside workspace
fc.Path.DenyRead = append(fc.Path.DenyRead, "secrets/")
fc.Command.Allow = append(fc.Command.Allow, "git push")

h, err := axle.Open(ctx, axle.Config{
	Model:     axle.ModelConfig{Router: routerCfg},
	Workspace: axle.WorkspaceConfig{Cwd: "/path/to/repo"},
	Safety:    axle.SafetyConfig{PolicyConfig: &fc},
})
```

Inspect or hot-update the live unified engine at runtime via `h.PermissionEngine()` (e.g. `AllowCommand`, `AllowWrite`, `AddCommandRule`).

---

## 5. Sub-Agent Security Model

Sub-agents (`axle.NewSubAgentTool`) are structurally locked down for autonomous, parallel auxiliary work:
- **Zero approval**: All `Ask` decisions become `Deny` (`permission.DenyOnAsk`), `ask_user` is stripped, and `Suspend` is forbidden.
- **No nesting**: Sub-agents can never spawn nested sub-agents.
- **Isolated temp workspace + broad non-sensitive reads**: Uses `permission.SubAgentPreset()` — built on `ModeStandard` with `Ask` upgraded to `Deny`, writes strictly confined to the per-invocation ephemeral temp dir (`DenyTempWrite: true`, auto-deleted on exit), network disabled by default (`Network: "none"`), and parent workspace directories automatically inherited read-only. By default (`Path.DefaultRead: "allow"`), both `read` and `bash` allow non-sensitive host reads while hard-denying sensitive credential paths (`~/.ssh`, `~/.aws`, `~/.gnupg`, `~/.config/axle`, etc.); customize via `SubAgentConfig.PolicyConfig` (e.g., setting `fc.Path.DefaultRead = "deny"` or adding `DenyRead`) or `SubAgentConfig.PathRules`.

---

## 6. Declarative Policy Files & CLI Mode Override (CLI / TUI / ACP)

When running the CLI, TUI, or ACP server, Axle loads declarative `permission.PolicyConfig` JSON in precedence order:

1. `--policy-config <path>`
2. `<cwd>/.axle/policy.json` (project policy)
3. `~/.config/axle/policy.json` (user policy)
4. Built-in `standard` preset (`permission.Preset(permission.ModeStandard)`)

Declarative `policy.json` files express policy directly via `command.default` (`allow|ask|deny`), `path.default_write` (`allow|ask|deny`), and explicit rule lists — there is no separate shell mode vocabulary to translate:

```json
{
  "timeout": "2m",
  "command": {
    "default": "allow",
    "allow": ["go test", "go build"],
    "ask": ["git push", "npm publish"],
    "ask_categories": ["destructive"],
    "deny": ["sudo", "dd"],
    "deny_catastrophic_rm": true
  },
  "path": {
    "root": ".",
    "default_write": "allow",
    "deny_write": [".git/hooks", ".git/config"],
    "deny_sensitive_paths": true
  },
  "sandbox": { "backend": "auto", "network": "all" }
}
```

In the CLI, `--permission-mode readonly|supervised|standard|permissive` applies one of the four built-in presets (and updates OS sandbox write/network posture) while preserving any custom rules loaded from a `policy.json` file.

See [CLI & Headless Integration Guide](./cli.md) and [`agsh` Documentation](./agsh.md).
