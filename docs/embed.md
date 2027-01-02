# Embedding Axle (Go SDK)

Embed Axle in any Go application through root package `github.com/skoowoo/axle`. You pass an explicit `axle.Config` grouped by domain and receive a ready-to-run `*axle.Harness`—the single SDK facade over Axle's stateless microkernel and autonomous subsystems.

> **Dependency & startup guarantees**:
> - `axle.Open` never reads `~/.config/axle`, never scans `$HOME` for skills, and makes zero network calls on startup. Always call `defer h.Close()` to release shells, extensions, and any auto-created temporary workspace.
> - CLI, TUI, ACP, and TOML config live in the separate `cmd/axle` module. Importing `github.com/skoowoo/axle` pulls zero CLI/TUI/TOML dependencies, and MCP (`mcpclient`) is compiled in only if you explicitly attach it via `mcpclient.WithServers`.

---

## 1. Mental Model & Lifecycle

```text
axle.Config (+ optional runtime.Extension) ──▶ axle.Open ──▶ *axle.Harness
                                                                ├── Execution: Run / RunText / ResumeSuspended
                                                                ├── Live Control: Steer / FollowUp / IsRunning
                                                                ├── Suspension: Pending / CancelPending
                                                                └── Host Controls: Router / Store / Cwd / SetPermissionMode / Close

session package (independent)              ──▶ session.History / Exists / Fork / Compact / Delete
```

| Core Component | Responsibility |
| :--- | :--- |
| **`axle.Config`** | Assembly-time configuration grouped by subsystem: `Model`, `Prompt`, `Tools`, `Skills`, `Workspace`, `Permission`, `Policies`, `Session`, and `Sinks`. Zero values are safe defaults. |
| **`*axle.Harness`** | Single assembled SDK facade returned by `axle.Open`. Coordinates model/tool middleware chains, per-session execution, steering, suspend/resume, and resource cleanup. |
| **`runtime.Extension`** | Optional external module hook passed to `axle.Open(ctx, cfg, exts...)` (such as `mcpclient.WithServers`), automatically closed on `h.Close()`. |
| **`session` package** | Autonomous session timeline service for history inspection, forking, manual compaction, and deletion—usable offline against a `runtime.SessionStore` or lock-coordinated through `h.SessionService()`. |
| **`runtime.EventSink`** | Streaming lifecycle callback receiving incremental output, tool progress, compaction telemetry, sub-agent events, and terminal run summaries. |

### Safe Out-of-the-Box Defaults

- **Workspace**: Leaving `Workspace.Cwd` empty creates an isolated temporary workspace (`h.Cwd()`) that is automatically deleted on `h.Close()`. Set `Workspace.DisableWorkspace: true` to disable the workspace and all built-in file/shell tools.
- **Permissions**: Defaults to `permission.ModeStandard` (workspace reads/writes and standard dev commands allowed; destructive or publishing actions require approval; when no `Approver` is configured, approvals fail closed). See [Permissions & Security](./permissions.md).
- **Sessions**: Setting `Session.Dir` enables local JSONL + `blobs/` persistence, automatic cache-warm compaction, and on-demand `recall_history`. Passing `Session.Store` plugs in a custom backend. Omitting both keeps sessions in memory.
- **Linux Landlock sandbox**: Any Go binary embedding Axle on Linux must call `axle.MaybeRunTrampoline()` as the very first statement in `main()` so sandboxed child processes can apply Landlock kernel rules cleanly via self-exec (a no-op on macOS and non-trampoline invocations).

---

## 2. Production & Long-Lived Server Architecture

In long-lived applications (desktop apps, HTTP backends, multi-channel bots), separate lifecycles into three tiers instead of calling `axle.Open` and `Close` on every turn:

1. **Process-wide (`*llmprovider.Router` + `runtime.SessionStore`)**: Create one shared router via `llmprovider.BuildRouter` (reusing one HTTP connection pool) and pass it through `Model.LLMProvider`. Call `router.Reload` to hot-swap API keys without restarting active harnesses.
2. **Long-lived per workspace or bot (`*axle.Harness`)**: Keep `Workspace.Cwd`, `Prompt.Instructions`, `Skills`, and `Tools.Static` stable across turns so LLM prompt caches remain hot and mid-run `Steer` / `FollowUp` work seamlessly.
3. **Per invocation (`axle.RunInput` / `axle.ResumeInput`)**: Pass request-scoped `Reminder` (ephemeral turn context), `Sink` (e.g., an HTTP SSE writer), `Approver` (interactive UI prompt, `runtime.DenyApprover()` for unattended jobs, or `runtime.SuspendApprover()` for async approval cards), `NoPersist` / `SessionStore` overrides, and `Meta`. Tools and interceptors inspect per-invocation metadata via `runtime.RunInfoFromContext(ctx)`.

> **Bare-metal microkernel**: For simple, tool-less, instruction-less dialogue completions without workspace, policies, or compaction, call `runtime.Run` directly with only a `runtime.Model` (a nil `Conversation` defaults to an ephemeral in-memory slice).

---

## 3. Runtime Events, Stop Reasons & Error Classification

Every emitted `runtime.Event` carries `RunID` (matching `RunResult.RunID`), `SessionID`, and `Step`. Events are serialized per run and never block concurrent sessions.

| Tier | Events | Purpose |
| :--- | :--- | :--- |
| **Core** | `EventTextDelta`, `EventToolStart`, `EventToolEnd`, `EventRunEnd` | Minimum set for a working UI: streamed answer, tool lifecycle (`Locations`, multimodal `Blocks`), and final summary (`Message`, normalized `StopReason`, `Usage`, `Step`, `DurationMs`). |
| **Rich UX** | `EventThoughtDelta`, `EventUsage`, `EventCompactStart`/`End`, `EventSubAgent`, `EventSuspended`, `EventError` | Reasoning stream, per-call latency/usage (`TTFTMs`, `DurationMs`), compaction metrics, child sub-agent events, async suspension, and structured errors. |
| **Control & Notices** | `EventRunStart`, `EventStepStart`/`End`, `EventSteer`, `EventStatus` | Run/step boundaries, steering confirmations, and user-facing notices (retries, repeat-fail cutoffs, MCP reconnects). |

- **Normalized stop reasons**: All providers map finish reasons onto `runtime.Stop*` constants (`StopEndTurn`, `StopMaxTokens`, `StopMaxSteps`, `StopTokenBudget`, `StopMaxDuration`, `StopRepeatFail`, `StopRefusal`, `StopSuspended`, `StopCancelled`, `StopError`).
- **Unified error classification**: Call `runtime.ClassifyError(err)` to inspect error category (`ErrKindAuth`, `ErrKindRateLimit`, `ErrKindServer`, `ErrKindNetwork`, `ErrKindContextOverflow`, `ErrKindBadRequest`, etc.) and whether retrying is safe.

---

## 4. Built-In Capabilities

### Structured Output (`axle.RunTyped` / `axle.RunTypedText`)

Derives a JSON Schema from a Go struct `T`, sends it to the model, decodes and validates the final answer into `T`, and automatically runs repair turns on parse or validation failure (default: 2 retries). Customize with `WithTypedValidator`, `WithTypedRetries`, and `WithTypedName`. When `RunInput.NoPersist` is set, repair retries share an ephemeral in-memory history without touching the configured store; early stops (such as `StopSuspended`) return immediately with the partial `RunResult`.

### Isolated Sub-Agents (`axle.NewSubAgentTool`)

Exposes an autonomous, isolated sub-agent as a regular `runtime.Tool` for noisy auxiliary exploration or parallel research subtasks:

- **Parallel-safe tool**: Declares `SubAgent` and parallel concurrency so multiple sub-agent calls in one parent turn execute concurrently.
- **Zero approval & no nesting**: Runs strictly unattended (`Ask` fails closed, `ask_user` and `Suspend` are forbidden) and structurally disallows nested sub-agents.
- **Isolated scratch workspace**: Each call gets a fresh temporary writable directory deleted on exit, with writes strictly confined inside it while inheriting the parent workspace read-only (plus optional `ReadOnlyDirs`, `CopyPaths`, or in-memory `Files`). Random temp paths are injected via an ephemeral run reminder so prompt caches stay warm across repeated calls.
- **Distilled result & automatic rollup**: Intermediate steps stay private inside the sub-agent's ephemeral session; only the concise final answer returns to the parent (with a tool-less synthesis turn if `MaxSteps` is reached mid-loop). Token usage rolls automatically into the parent's `RunResult.TotalUsage`, `EventRunEnd.Usage`, and shared `MaxTotalTokens` budget, and child events forward as `EventSubAgent`.

### Mid-Run Intervention (`Steer` & `FollowUp`)

- **`h.Steer(sessionID, blocks...)`**: Redirects an active run at the next tool boundary (skipping unstarted tools in the current batch) and records the steering message in session history. Returns `false` if no run is active.
- **`h.FollowUp(sessionID, blocks...)`**: Queues a follow-up turn to execute automatically once the active turn finishes.

### Cross-Process Suspend and Resume

For web servers, IM approval cards, or webhooks where holding a goroutine open is impossible, Axle persists a mid-batch checkpoint to `SessionStore` and returns immediately with `StopReason == runtime.StopSuspended` and a one-time `PendingAction.Token`:

- **Async approval (`SuspendKindApproval`)**: Set `Permission.Approver` to `runtime.SuspendApprover()`. Resume later from any process via `h.ResumeSuspended` with `Approved`.
- **Async external tool (`SuspendKindTool`)**: Return `runtime.Suspend(reason, payload)` from a tool. Resume later via `h.ResumeSuspended` with `ToolResult`.
- **Inspection & cancellation**: Query active checkpoints with `h.Pending(ctx, sid)` or abort and unlock the session with `h.CancelPending(ctx, sid, reason)`. Resuming restores step counts, token usage, elapsed time, and failure counters seamlessly.

### Dynamic Reminders (Run vs. Step)

Inject changing context without invalidating the cached static prompt prefix or polluting persisted history. All reminders merge into a single ephemeral `<system-reminder>` message at the tail of each model request:

| Scope | Configured Via | Lifetime | Typical Use |
| :--- | :--- | :--- | :--- |
| **Run-wide** | `axle.RunInput.Reminder` or `Prompt.RunReminders` | Evaluated once per run; reused across every step (preserved across suspend/resume) | Memory/RAG recall, live ticket/user context, per-run constraints |
| **Single-step** | `Prompt.StepReminders` | Evaluated before each model call; applies to that step only | Live status probes, mid-run mode/state change notices |
| **Built-in loop notices** | Automatic (`policy.Notices`) | Every model call | Step budget, elapsed time, previous-step tool summary, wrap-up and failure warnings |
| **Persisted steering** | `h.Steer` | Written to `SessionStore` | Mid-run user corrections that belong in permanent history |

See [Prompt Management](./prompts.md) for cache layout and context inspection.

---

## 5. Customization & Package Map

Every customization hook lives directly on the domain struct in `axle.Config`—there is no parallel registry or plugin bus:

| Config Field | Key Extension Points | Typical Use |
| :--- | :--- | :--- |
| **`Model`** | `LLMProvider`, `Router`, `Middlewares` (`runtime.ModelMiddleware`), `Retry` | Custom provider or shared router, request logging/context dumping/routing middleware, custom retry backoff |
| **`Prompt`** | `Instructions`, `RunReminders`, `StepReminders`, `Composer`, `ProjectContext` | Role instructions, RAG/memory reminders, custom system prompt or project-context loader |
| **`Tools`** | `Static`, `Sources` (`runtime.ToolSource`), `Truncator`, `Interceptors`, `MaxConcurrency`, `Timeout` | Custom/overridden Go tools, step-dynamic tools, output truncation, audit/timing middleware; `bash` inherits `Timeout` |
| **`Skills`** | `Sources` (`NewDirSource`, `NewFSSource`, `NewStaticSource`, `NewMetaSource`) | Lazy-loaded Agent Skills wired across `load_skill`, `<available_skills>`, and read-only mounts |
| **`Workspace`** | `Cwd`, `DisableWorkspace`, `ExtraWritableDirs`, `ReadOnlyDirs`, `FS`, `Exec`, `Shell` | Virtual/remote FS, custom shell executor, `agsh` Go builtins, structured audit sinks |
| **`Permission`** | `Rules` (includes `Mode` and `Sandbox`), `Checkers`, `Approver` | Mode baseline + minimal delta rules, layered Go/MCP checkers (`PermissionPass`), sync/async approvals |
| **`Policies`** | `Chain` (`DefaultPolicies`, `WithGuards`, `MaxSteps`, `MaxTotalTokens`, `MaxDuration`, `RepeatFail`, `WrapUp`, `Notices`) | Guardrail budgets and loop-state notices (non-empty `Chain` replaces the default chain; use `WithGuards` to keep default notices) |
| **`Session`** | `Dir`, `Store`, `Engine`, `AsyncCompaction` | Custom DB/Redis/S3 store, custom compaction trigger/compactor/history view, post-run async pre-compaction |
| **`Sinks`** | `[]runtime.EventSink` | Lifecycle event subscribers (complemented by per-call `RunInput.Sink`) |

### Which Package Should I Import?

| Need | Package |
| :--- | :--- |
| Assembly, lifecycle, typed runs, sub-agents (`Open`, `Config`, `Harness`, `RunTyped`, `NewSubAgentTool`, `MaybeRunTrampoline`) | `github.com/skoowoo/axle` |
| Microkernel loop & shared ABI (`runtime.Run`, ports, messages, events, records, stop reasons, errors) | `github.com/skoowoo/axle/runtime` |
| Multi-provider routing, unified `NewModel`, hot reload, custom codecs | `github.com/skoowoo/axle/llmprovider` |
| Prompt composition, sections, project context & `prompt.Middleware` | `github.com/skoowoo/axle/prompt` |
| Session service, timeline ops, JSONL/memory stores, rolling compaction | `github.com/skoowoo/axle/session` (`session/store`) |
| Typed Go tools, registry, wave runner & built-in workspace tools | `github.com/skoowoo/axle/tool` (`tool/builtin`) |
| Loop governance policies & shared token budgets | `github.com/skoowoo/axle/policy` |
| Permission rules, modes, engine & shell hooks | `github.com/skoowoo/axle/permission` |
| Workspace filesystem, shell adapter & `agsh` kernel | `github.com/skoowoo/axle/workspace`, `github.com/skoowoo/axle/agsh` |
| Context dumps, request analysis & `ContextRecorder` | `github.com/skoowoo/axle/observe` |
| Agent Skills & opt-in MCP tools | `github.com/skoowoo/axle/skill`, `github.com/skoowoo/axle/mcpclient` |

---

## 6. Examples

Complete runnable examples live in [`examples/`](../examples/):
- [`examples/quickstart/main.go`](../examples/quickstart/main.go) — Streaming output, custom Go tool (`tool.NewFunc`), and structured output (`axle.RunTypedText`).
- [`examples/subagent/main.go`](../examples/subagent/main.go) — Parallel isolated sub-agents with a shared router and workspace inheritance.
- [`examples/suspend_resume/main.go`](../examples/suspend_resume/main.go) — Cross-process async approval (`SuspendKindApproval`) and webhook tool (`SuspendKindTool`) suspend/resume.
- [`examples/custom_compactor/main.go`](../examples/custom_compactor/main.go) — Custom `session.Trigger` and `session.Compactor` wired into `axle.Open`.

### Minimal Embed

```go
func main() {
	axle.MaybeRunTrampoline() // Required on line 1 for Linux Landlock (no-op on macOS)

	h, err := axle.Open(context.Background(), axle.Config{
		Model: axle.ModelConfig{
			Router: llmprovider.RouterConfig{
				DeepSeek: llmprovider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
			},
		},
		Sinks: []runtime.EventSink{runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventTextDelta {
				fmt.Print(ev.Delta)
			}
		})},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer h.Close()

	if _, err := h.RunText(context.Background(), "demo", "Introduce yourself in one sentence."); err != nil {
		log.Fatal(err)
	}
}
```

### Bare-Metal Microkernel (`runtime.Run`)

Skip `axle.Open` when you only need a stateless model dialogue with zero built-in workspace, policy, or compaction defaults:

```go
res, err := runtime.Run(ctx, runtime.Deps{
	Model: llmprovider.NewModel(prov, nil),
}, runtime.RunInput{
	Model:  "deepseek/deepseek-flash",
	Blocks: []runtime.ContentBlock{runtime.TextBlock("Summarize this in one line.")},
})
```

## Related Guides

[Permissions & Security](./permissions.md) · [Prompt Management](./prompts.md) · [Tools & Extensions](./tools.md) · [Sessions & Compaction](./sessions.md) · [LLM Providers & Routing](./llmprovider.md) · [ACP Integration](./acp.md) · [`agsh` Agent Shell](./agsh.md)
