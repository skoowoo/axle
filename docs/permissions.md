# Permissions, Approvals & Security Boundaries

Axle's permission model has just **two stages**:

1. **Policy (`PermissionPolicy` / `agsh`)** decides whether a tool call is **`Allow`**, **`Deny`**, or **`Ask`**.
2. **Approver (`runtime.Approver`)** runs **only on `Ask`**. If unset, every `Ask` fails closed (`Deny`).

```text
PermissionPolicy > Workspace.Shell > PermissionMode > Default baseline
```

- **Local files & shell (`read`/`glob`/`grep`/`edit`/`write`/`bash`)**: Governed by `agsh` as the single source of truth (PathGuard + shell AST + env scrubbing + OS sandbox).
- **Custom Go & MCP tools**: Governed by `PermissionMode` or `PermissionPolicyFunc`.
- **Approval UX**: Governed by `Approver` (blocking prompt, cross-process suspend, or unattended deny).

---

## 1. Pick Your Setup

| Goal | What to Configure |
| :--- | :--- |
| Safe out-of-the-box autonomy with hard red lines | Nothing (default 8/10 baseline) |
| Read-only / ask on every write / allow everything | `Config.PermissionMode` (`ModeReadOnly` / `ModeAsk` / `ModeBypass`) |
| Terminal prompt / IM approval card | `Config.Approver` (`ApproverFunc` / `SuspendApprover()`) |
| Custom rules for Go or MCP tools | `Config.PermissionPolicy` (`PermissionPolicyFunc`) |
| Fine-grained paths, shell rules, or no-network sandbox | `Config.Workspace.Shell` (`agsh.FileConfig`) |
| Unattended jobs / zero-approval sub-agents | Omit `Approver`, or wrap with `permission.DenyOnAsk(pol)` |

---

## 2. Five Integration Patterns

### 2.1 Default 8/10 Baseline (Zero Config)

Leaving `PermissionMode`, `PermissionPolicy`, and `Approver` unset activates `workspace.DefaultAgshFileConfig()`:

- **Allow**: In-workspace reads/writes/edits, standard build/test/script commands (`go test`, `python`, `node`, `curl`, etc.), and single-file `rm`.
- **Deny (hard red lines)**: Out-of-workspace writes, OS sandbox escapes, sensitive paths (`~/.ssh`, `~/.aws`, etc.) and sensitive env vars, `sudo`/`dd`/catastrophic `rm`, and writes to `.git/hooks`, `.git/config`, or `.axle/agsh.json`.
- **Ask (high-impact)**: Destructive commands (`rm -rf`, `git reset --hard`, `git restore .`, `git clean -f`) and publishing (`git push`, `npm publish`, `docker push`, `cargo publish`). Denied automatically if no `Approver` is set.

### 2.2 Coarse-Grained Modes (`PermissionMode`)

| Mode | Read-Only Tools & `bash` | Writes, Mutating `bash`, & Action Tools |
| :--- | :--- | :--- |
| `permission.ModeReadOnly` | Allow | **Deny** |
| `permission.ModeAsk` | Allow | **Ask** |
| `permission.ModeBypass` | Allow | **Allow** (keeps `agsh` PathGuard & OS sandbox) |

Switch modes live at runtime (e.g., from an IDE or ACP client):

```go
err := h.SetPermissionMode(permission.ModeReadOnly)
```

This atomically updates the agent's policy, prompt mode hint, and underlying `agsh` engine while preserving PathGuard and hard-deny rules.

### 2.3 Approval Callbacks (`Approver`)

#### Synchronous (Terminal / Desktop)

```go
Approver: runtime.ApproverFunc(func(ctx context.Context, call runtime.ToolCall, reason string) (bool, error) {
	if !confirmPrompt(call.Name, reason) {
		// Returning *runtime.UserRejectionError feeds feedback cleanly back to the model
		return false, &runtime.UserRejectionError{Reason: "do not modify production config"}
	}
	return true, nil
}),
```

#### Asynchronous Cross-Process (Web / IM Cards / Serverless)

Pair `runtime.SuspendApprover()` with a persistent `SessionDir` (or `SessionStore`). On `Ask`, `Run` persists a checkpoint and returns immediately with `StopReason == "suspended"`; any process can later call `Agent.Resume` with the one-time `Token` (or `Agent.CancelPending` on timeout). See [Embedding Guide §5.4](./embed.md#54-cross-process-suspend-and-resume) and [`examples/suspend_resume/main.go`](../examples/suspend_resume/main.go).

| Dimension | Synchronous (`tui.Bridge` / `ApproverFunc`) | Cross-Process (`runtime.SuspendApprover()`) |
| :--- | :--- | :--- |
| **Waiting** | Blocks goroutine inside `Approve()` | Persists checkpoint, returns immediately |
| **Restarts** | State lost on process exit | Resumable from any process via `Token` |
| **`bash` timing** | Post-expansion inside `agsh` | Pre-flight suspend in `runtime`, executes in `agsh` after approval |

### 2.4 Custom Tool & MCP Rules (`PermissionPolicy`)

Wrap a base policy with `runtime.PermissionPolicyFunc` to gate custom Go or MCP tools by name, arguments, or metadata (such as `destructiveHint`):

```go
base := permission.NewModePolicy(permission.ModeAsk)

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

### 2.5 Fine-Grained Path, Shell & Network Controls (`Workspace.Shell`)

Customize `workspace.DefaultAgshFileConfig()` and pass it via `Workspace.Shell`. The same config constrains both file tools and `bash`:

```go
fc := workspace.DefaultAgshFileConfig()
fc.Sandbox.Network = "none"                            // "none" | "localhost" | "all"
fc.Path.DenyRead = append(fc.Path.DenyRead, "secrets/")
fc.Command.Allow = append(fc.Command.Allow, "git push")

h, err := harness.Open(ctx, harness.Config{
	Router: routerCfg,
	Cwd:    "/path/to/repo",
	Workspace: &harness.WorkspaceConfig{
		Shell: &workspace.AgshConfig{FileConfig: &fc},
	},
})
```

---

## 3. Sub-Agent Security Model

Sub-agents (`harness.NewSubAgentTool`) are structurally locked down for autonomous, low-harm work:
- **Zero approval**: All `Ask` decisions become `Deny` (`permission.DenyOnAsk`), `ask_user` is stripped, and `Suspend` is forbidden.
- **No nesting**: Sub-agents can never spawn nested sub-agents.
- **Isolated temp workspace**: Uses `workspace.SubAgentAgshFileConfig()` — writes limited to the ephemeral temp dir (`DenyTempWrite: true`), reads restricted to the temp dir + explicit `ReadOnlyPaths` (`RestrictReads: true`), network disabled (`Network: "none"`), and auto-deleted on exit.

---

## 4. Declarative Policy Files (CLI / TUI / ACP)

When running the CLI, TUI, or ACP server, `agsh` loads policy JSON in precedence order:

1. `--shell-config <path>`
2. `<cwd>/.axle/agsh.json` (project policy)
3. `~/.config/axle/agsh.json` (user policy)
4. Built-in 8/10 baseline (`workspace.DefaultAgshFileConfig()`)

See [CLI Guide](./cli.md) and [`agsh` Documentation](../agsh/README.md).
