# Embedding Axle (Go SDK)

Embed Axle into any Go application via the assembly backbone package `github.com/skoowoo/axle` (`axle.Open`), importing domain subsystem packages (`llmprovider`, `tool`, `policy`, `prompt`, `permission`, `session`, `skill`, `workspace`, `observe`, `mcpclient`) directly for customization and `runtime` for kernel contracts and events. You pass models, workspace, tools, skills, and storage explicitly and get back a ready-to-run `*axle.Harness`.

> **SDK & dependency boundary**:
> - `axle.Open` never reads `~/.config/axle`, never scans `$HOME` for skills, and makes zero network calls on startup (context windows come from in-memory presets). Always `defer h.Close()` to release plugins, shells, and any auto-created temporary workspace.
> - CLI, TUI, ACP, and TOML config live in the separate `cmd/axle` Go module — importing `github.com/skoowoo/axle` pulls **zero** TUI/CLI/TOML dependencies, and MCP (`mcpclient`) is compiled in only when you opt in via `mcpclient.WithServers`.

---

## 1. Mental Model & Lifecycle

```text
axle.Config (+ optional extensions) ──▶ axle.Open ──▶ *axle.Harness (embeds *runtime.Agent)
                                                         ├── Execution: Run / RunText / ResumeSuspended
                                                         ├── Live Control: Steer / FollowUp / IsRunning
                                                         ├── Suspension: Pending / CancelPending
                                                         └── Host Resources: Router / Store / Cwd / SetPermissionMode / Close

session subsystem (independent)     ──▶ session.History / session.Exists / session.Fork / session.Compact
```

| Core Type | Role |
| :--- | :--- |
| `axle.Config` | Assembly-time config organized by subsystem (`Model`, `Prompt`, `Tools`, `Skills`, `Workspace`, `Permission`, `Policies`, `Session`, `Sinks`) |
| `runtime.Extension` | Optional external module hook passed to `axle.Open(ctx, cfg, exts...)` (e.g. `mcpclient.WithServers`) |
| `*axle.Harness` | Assembled runtime returned by `Open`; embeds `*runtime.Agent` directly (`Run`, `RunText`, `ResumeSuspended`, `Steer`, `FollowUp`, `IsRunning`, `Pending`, `CancelPending`, `SetAsyncCompaction`) and manages host resources (`Router`, `Store`, `Cwd()`, `Skills()`, `SetPermissionMode()`, `PermissionEngine()`, `Close()`) |
| `session` package | Independent session timeline subsystem (`session.History`, `session.Exists`, `session.HasCompactedHistory`, `session.Fork`, `session.Compact`, `session.Open`) — works offline on `runtime.SessionStore` or coordinated with a live `*runtime.Agent` |
| `runtime.EventSink` | Streaming lifecycle callback (`runtime.EventTextDelta`, `EventToolStart`/`End`, `EventSuspended`, `EventRunEnd`, etc.) |

---

## 2. Minimal Example

```go
import (
	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/runtime"
)

h, err := axle.Open(ctx, axle.Config{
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
	return err
}
defer h.Close()

_, err = h.RunText(ctx, "demo", "Introduce yourself in one sentence.")
```

- **Default workspace**: Leaving `Workspace.Cwd` empty creates an isolated temporary directory (`h.Cwd()`), automatically deleted on `h.Close()`. Set `Workspace: axle.WorkspaceConfig{DisableWorkspace: true}` to disable the workspace and all built-in file/shell tools.
- **Default permissions**: Configure `Permission.Rules` (including `Mode`) and `Permission.Approver`. The default mode is the built-in 8/10 baseline (`permission.ModeStandard`). See [Permissions & Security](./permissions.md).
- **Env helper**: Call `llmprovider.RouterConfig{}.WithEnv()` to backfill empty API keys from process environment variables only.
- **Runnable example**: See [`examples/quickstart/main.go`](../examples/quickstart/main.go) for a complete example covering streaming, custom tools (`tool.NewFunc`), and `axle.RunTypedText`.
- **Linux Landlock sandbox requirement**: Any Go binary embedding `axle` on Linux **must** call `axle.MaybeRunTrampoline()` as the very first line of `main()` so child processes can apply Landlock LSM rules cleanly via self-exec:
  ```go
  func main() {
      axle.MaybeRunTrampoline()
      // ... rest of your server / app startup
  }
  ```

---

## 3. Production Setup (Tools, Skills, MCP, Sessions, Approvals)

```go
var mcpMgr *mcpclient.Manager
h, err := axle.Open(ctx, axle.Config{
	Model: axle.ModelConfig{
		Router: llmprovider.RouterConfig{
			DefaultModel: "deepseek/deepseek-flash",
			DeepSeek:     llmprovider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
		},
	},
	Prompt: axle.PromptConfig{
		Instructions: "You are a concise engineering assistant.",
	},
	Tools: axle.ToolsConfig{
		Static: hostTools,
	},
	Skills: axle.SkillsConfig{Sources: []skill.Source{skill.NewFSSource(embeddedSkills, "skills")}},
	Workspace: axle.WorkspaceConfig{
		Cwd: cwd,
	},
	Permission: axle.PermissionConfig{
		Rules:    &permission.Rules{Mode: permission.ModeSupervised},
		Approver: hostApprover,
	},
	Policies: axle.PolicyConfig{Chain: policy.WithGuards(
		policy.MaxSteps(64),
		policy.RepeatFail(3),
		policy.MaxTotalTokens(100_000),
	)},
	Session: axle.SessionConfig{
		Dir: sessionDir,
	},
	Sinks: []runtime.EventSink{eventSink},
},
	// Optional MCP module (closed automatically on h.Close()):
	mcpclient.WithServers(mcpServers, mcpclient.ConnectOptions{BestEffort: true}, func(m *mcpclient.Manager) {
		mcpMgr = m
	}),
)
if err != nil {
	return err
}
defer h.Close()
```

Key options at a glance:
- **Workspace**: Set `Permission.Rules.Path.DenyRead` / `DenyWrite` to hide or write-protect subtrees uniformly across `read`/`edit`/`write`, `bash`, and OS sandboxes, or `Workspace: axle.WorkspaceConfig{DisableWorkspace: true}` to disable workspace and all built-in tools.
- **Skills**: Load from disk (`NewDirSource`), `embed.FS` (`NewFSSource`), memory (`NewStaticSource`), or pre-discovered metadata (`NewMetaSource`). Disk skill dirs are automatically mounted read-only.
- **MCP (opt-in module)**: Pass `mcpclient.WithServers(servers, opts, onReady)` to `axle.Open`. `BestEffort: true` keeps starting even if one server is offline (inspect `mcpMgr.Statuses()`). Intentionally supports **MCP Tools only** — standalone MCP Resources, Prompts, and Sampling/Roots are not supported (see [Tools & Extensions](./tools.md#remote--local-mcp-tools)).
- **Sessions**: `Session.Dir` uses local JSONL + `blobs/` + automatic cache-warm compaction and `recall_history`; `Session.Store` plugs in a custom backend; omitting both uses memory.
- **Images**: Convert local image paths with `workspace.ImageFileBlocks` / `workspace.ImageFileBlock` (supports `Root` confinement and `SkipInvalid: true`).

### 3.1 Long-Lived Server Pattern (Shared Router + Cached Harness + Per-Run Overrides)

In long-lived servers (desktop apps, web backends, multi-channel bots), separate lifecycles into three layers instead of calling `axle.Open`/`Close` on every turn:

1. **Process-wide (`*llmprovider.Router` + `runtime.SessionStore`)**: Create one `llmprovider.BuildRouter(cfg)` (shares the HTTP connection pool) and pass it via `Model.LLMProvider` — `axle.Open` automatically inherits `router.DefaultModel()` when `Model.Model` is empty. Call `router.Reload(newCfg)` to hot-swap API keys without tearing down active harnesses.
2. **Long-lived per workspace/bot (`*axle.Harness`)**: Keep `Workspace.Cwd`, `Prompt.Instructions`, `Skills`, and `Tools.Static` stable so prompt caching (`StaticPrefix`) stays byte-stable and `h.Steer(sid, ...)` / `h.FollowUp(sid, ...)` work across turns.
3. **Per invocation (`runtime.RunInput` / `runtime.ResumeInput`)**: Pass per-request `Reminder` (turn-wide ephemeral context), `Sink` (e.g., an HTTP SSE stream), `Approver` (e.g., interactive UI approver for chat, `runtime.DenyApprover()` for unattended cron/background jobs, or `runtime.SuspendApprover()` for async IM cards), and `Meta`. Inside tools and interceptors, read per-invocation state via `runtime.RunInfoFromContext(ctx)` (`RunID`, `SessionID`, `Meta`).

> For raw, tool-less, instruction-less single-turn LLM completions (such as welcome messages or classifiers), call `runtime.New(runtime.WithLLMProvider(router), runtime.WithModel(model))` or `router.Stream(...)` directly rather than `axle.Open`. `runtime.New` only requires `WithLLMProvider` (defaulting `SessionStore` to an in-memory `runtime.EphemeralStore` and `SessionEngine` to a pass-through projector without compaction); registering tools or tool sources also requires `WithToolDispatcher`.

---

## 4. Runtime Events

Every event carries `RunID` (matching `RunResult.RunID`), `SessionID`, and `Step`. Events are serialized per run and do not block across concurrent sessions.

| Tier | Events | Purpose |
| :--- | :--- | :--- |
| **Core** | `EventTextDelta`, `EventToolStart`, `EventToolEnd`, `EventRunEnd` | Minimum set for a working UI: streamed answer, tool progress (`ToolResult.Locations`, `Blocks`), and final summary (`Message`, normalized `StopReason` via `runtime.Stop*`, `Usage`, `Step`, `DurationMs`) |
| **Rich UX** | `EventThoughtDelta`, `EventUsage`, `EventCompactStart`/`End`, `EventSubAgent`, `EventSuspended`, `EventError` | Reasoning stream, per-call usage (`TTFTMs`, `DurationMs`), compaction telemetry (`Compact.BeforeTokens`/`AfterTokens`), child sub-agent events, async suspension, and structured errors (`ErrorKind`, `Retryable`) |
| **Control & Notices** | `EventRunStart`, `EventStepStart`/`End`, `EventSteer`, `EventStatus` | Run/step boundaries (`EventStepEnd` carries `Message`, `Usage`, `TTFTMs`), steering confirmation, and user-facing notices (retries, repeat-fail stops, MCP reconnects) |

### 4.1 Stop Reasons & Error Classification

All built-in providers normalize finish reasons onto `runtime.Stop*` constants (`StopEndTurn`, `StopMaxTokens`, `StopMaxSteps`, `StopTokenBudget`, `StopMaxDuration`, `StopRepeatFail`, `StopRefusal`, `StopSuspended`, `StopCancelled`, `StopError`). Classify errors programmatically with `runtime.ClassifyError` (or `llmprovider.IsErrorKind`):

```go
res, err := h.RunText(ctx, sessionID, prompt)
if err != nil {
	kind, retryable := runtime.ClassifyError(err) // ErrKindAuth, ErrKindRateLimit, ErrKindContextOverflow, ...
	return fmt.Errorf("agent failed (kind=%s retryable=%v): %w", kind, retryable, err)
}
switch res.StopReason {
case runtime.StopEndTurn:
	fmt.Println(res.Message.Text())
case runtime.StopSuspended:
	// Persist res.PendingAction.Token and resume later via h.ResumeSuspended(...)
case runtime.StopMaxTokens, runtime.StopMaxSteps, runtime.StopTokenBudget, runtime.StopMaxDuration, runtime.StopRepeatFail:
	// Handle bounded/truncated run explicitly
}
```

---

## 5. Advanced Patterns

### 5.1 Structured Output (`axle.RunTyped[T]`)

Derives a JSON Schema from a Go struct, decodes the final answer into `T`, and feeds parse/validation errors back to the model for automatic retries (default: 2):

```go
type Decision struct {
	Action string `json:"action" jsonschema:"approve or reject"`
	Reason string `json:"reason"`
}

out, err := axle.RunTypedText[Decision](ctx, h, sessionID, "Review this ticket...")
// Or pass a full runtime.RunInput to axle.RunTyped[Decision](ctx, h, in)
// out.Value is Decision
```

Customize with `axle.WithTypedValidator`, `axle.WithTypedRetries`, and `axle.WithTypedName`. Both `*axle.Harness` and `*runtime.Agent` satisfy `axle.Runner`, so `axle.RunTyped[T]` and `axle.RunTypedText[T]` work identically with either. When `RunInput.NoPersist` is true, `RunTyped` keeps a shared ephemeral in-memory history across repair retries without touching the agent's configured `SessionStore`. If a run stops early (e.g. `StopSuspended`), `RunTyped` returns immediately with `out.Result` intact.

### 5.2 Isolated Sub-Agents (`axle.NewSubAgentTool`)

Sub-agents are exposed as regular `runtime.Tool` instances for **parallel, autonomous, auxiliary** subtasks whose noisy exploration should stay out of the parent agent's context window:
- **Tool-shaped & parallel-safe**: Declares `Annotations.SubAgent = true` and `Annotations.Concurrency = runtime.ToolConcurrencyParallel`, so multiple sub-agent calls in a single parent turn run concurrently (each with its own temp directory and ephemeral session).
- **Zero approval & no nesting**: No prompts, no `ask_user`, no `Suspend`; any `Ask` fails closed (`Deny`), and nested sub-agents are structurally forbidden.
- **Ephemeral writable workspace + broad read access**: Each invocation gets a fresh temporary writable directory deleted on exit (`Sandbox.IsolateWrites: true` confines writes strictly inside that directory, with `TMPDIR`/`XDG_CACHE_HOME`/`GOCACHE` redirected inside the scratch workspace so host `/tmp` and caches are never touched). The enclosing parent agent's workspace (`Cwd`, `ExtraWritableDirs`, `ReadOnlyDirs`) is automatically inherited read-only, and non-sensitive host reads are allowed by default (`Path.DefaultRead: "allow"` with sensitive credential paths hard-denied; customize via `Rules` using the same permission model as the main agent). Seed extra scratch inputs with `CopyPaths` or in-memory `Files`, or attach extra `ReadOnlyDirs`.
- **Distilled result only & prompt-cache friendly**: Intermediate steps stay inside the sub-agent's ephemeral session; only the final concise answer returns to the parent (with a tool-less synthesis turn if `MaxSteps` is reached mid-tool-loop, plus built-in compaction). Random temp paths are injected via an ephemeral run-wide `Reminder` rather than `StaticPrefix` so parallel/repeated calls share prompt caches.
- **Automatic rollup**: Token usage rolls into parent `TotalUsage` and `MaxTotalTokens`; child events forward as `EventSubAgent`.

```go
router := llmprovider.BuildRouter(routerCfg)

subTool, err := axle.NewSubAgentTool(axle.SubAgentConfig{
	Name:          "subagent",
	Description:   "Delegate focused auxiliary research or analysis to an isolated sub-agent and return only a concise final result.",
	LLMProvider:   router,
	Model:         "deepseek/deepseek-flash", // optional: pin a faster/cheaper model
	ReadOnlyDirs: []string{"./docs"},        // optional extra read-only paths (parent workspace is inherited automatically)
	CopyPaths:     []string{"./testdata/sample.json"},
	Files:         map[string][]byte{"checklist.md": []byte("- Check edge cases\n")},
	MaxSteps:      12,
})
// Pass router via Model.LLMProvider and subTool via Tools.Static in axle.Open
```

See the complete runnable example in [`examples/subagent/main.go`](../examples/subagent/main.go).

### 5.3 Mid-Run Intervention (`Steer` & `FollowUp`)

```go
// Redirect an active run after the current tool completes (skips unstarted tools in the batch).
// Returns false if no run is active for this session.
if !h.Steer(sessionID, runtime.TextBlock("Stop and inspect only prod logs")) {
	_, err = h.RunText(ctx, sessionID, "Stop and inspect only prod logs")
}

// Queue a follow-up turn to run automatically once the current turn finishes.
h.FollowUp(sessionID, runtime.TextBlock("Summarize the findings in Markdown"))
```

### 5.4 Cross-Process Suspend and Resume

For web backends, IM approval cards, or webhooks where blocking a goroutine is impossible, Axle serializes the mid-batch checkpoint to a persistent `SessionStore` and returns immediately with `StopReason == "suspended"`:

- **Async approval (`SuspendKindApproval`)**: Set `Approver: runtime.SuspendApprover()`. Resume later with `Approved`.
- **Async tool (`SuspendKindTool`)**: Return `runtime.Suspend("waiting webhook", payload)` from `Tool.Execute`. Resume later with `ToolResult`.

```go
// Process A: suspends immediately and exits
hA, _ := axle.Open(ctx, axle.Config{
	Tools:   axle.ToolsConfig{Static: myTools},
	Permission:  axle.PermissionConfig{Rules: &permission.Rules{Mode: permission.ModeSupervised}, Approver: runtime.SuspendApprover()},
	Session: axle.SessionConfig{Dir: "/data/sessions"},
})
res, err := hA.RunText(ctx, sid, "Deploy v1.4.0")
_ = hA.Close()
token := res.PendingAction.Token

// Process B (hours later): resume using the same Session.Dir
approved := true
res, err = hB.ResumeSuspended(ctx, runtime.ResumeInput{
	SessionID: sid,
	Token:     token,
	Approved:  &approved, // For SuspendKindTool, pass ToolResult instead
})
```

Call `hB.CancelPending(ctx, sid, "timed out")` to abort and unlock a suspended session (or inspect `hB.Pending(ctx, sid)`). See the runnable example in [`examples/suspend_resume/main.go`](../examples/suspend_resume/main.go). Resume restores the checkpointed step, usage, elapsed time, and tool-failure counters so stop conditions and the next loop-state reminder continue from the same run progress.

### 5.5 Dynamic Reminders (Run vs. Step)

To inject changing context (memory/RAG, live tenant state, mid-run notices) without breaking `StaticPrefix` prompt caching or polluting persisted session history, Axle attaches reminders as an ephemeral `<system-reminder>` tail message:

| Scope | API | Persistence | When to Use |
| :--- | :--- | :--- | :--- |
| **Run-wide** (all steps in one `Run`) | `RunInput.Reminder` or `Prompt.RunReminders` | Ephemeral (preserved across `Suspend`/`Resume`, never written to `SessionStore`) | Memory/RAG recall, live ticket/user context, per-run constraints (`Prompt.RunReminders` runs once per `Run`) |
| **Single-step** (one model call only) | `Prompt.StepReminders` | Ephemeral (not carried over to the next step; return `""` when silent) | Live status probes, mid-run mode/state drift notices |
| **Built-in loop notices** (every model call) | Runtime-injected | Ephemeral (never written to `SessionStore`) | Step budget, elapsed time, previous-step tool/parallel usage, wrap-up and failure notices |
| **Session history** (persisted) | `h.Steer(sid, ...)` | Written to `SessionStore` | Mid-run user corrections or new facts that should remain in conversation history |

```go
h, err := axle.Open(ctx, axle.Config{
	Model: axle.ModelConfig{Router: routerCfg},
	Prompt: axle.PromptConfig{
		// Runs once at the start of each Run; reused across every step of that run.
		RunReminders: []runtime.Reminder{
			runtime.ReminderFunc(func(ctx context.Context, st runtime.ReminderState) (string, error) {
				return recallMemories(ctx, st.Meta["user_id"], st.Input), nil
			}),
		},
		// Runs before each individual model call; applies only to that single step.
		StepReminders: []runtime.Reminder{
			runtime.ReminderFunc(func(ctx context.Context, st runtime.ReminderState) (string, error) {
				return liveWarningIfAny(st.SessionID), nil
			}),
		},
	},
})

// Or pass a one-off run-wide reminder directly on a single call:
_, err = h.Run(ctx, runtime.RunInput{
	SessionID: sid,
	Blocks:    []runtime.ContentBlock{runtime.TextBlock("Review the open ticket")},
	Reminder:  "<ticket id=\"TK-42\" priority=\"high\" />",
})
```

See [Prompt Management](./prompts.md) for cache breakpoints and context inspection (`--dump-context` / `/context`).

---

## 6. `axle.Config` Reference & Programmable Customization

Every programmable customization hook lives directly on the domain resource object where you look for it — there is no separate plugin framework or parallel registry:

```text
axle.Config
 ├── Model      (ModelConfig)           Model, LLMProvider/Router, Reasoning, Interceptors, Retry
 ├── Prompt     (PromptConfig)          Instructions, RunReminders, StepReminders, Composer, ProjectContext
 ├── Tools      (ToolsConfig)           Static, Sources, Dispatcher, Interceptors, MaxConcurrency, Timeout
 ├── Skills     (SkillsConfig)          Sources: lazy-loaded Agent Skills (Tools + Prompt + Workspace read-only mounts)
 ├── Workspace  (WorkspaceConfig)       Cwd, DisableWorkspace, ExtraWritableDirs, ReadOnlyDirs, FS, Exec, Shell (*workspace.ShellOptions)
 ├── Permission (PermissionConfig)      Rules, Checkers (Engine PermissionPass), Approver
 ├── Policies   (PolicyConfig)          Chain: MaxSteps, RepeatFail, MaxTotalTokens, MaxDuration, WrapUp, Notices
 ├── Session    (SessionConfig)         Dir, Store, Engine (runtime.SessionEngine), AsyncCompaction
 └── Sinks      ([]runtime.EventSink)   Lifecycle event subscribers
```

| Resource | Programmable Hooks | Typical Use |
| :--- | :--- | :--- |
| **`Model`** | `LLMProvider`, `Interceptors` (`runtime.ModelInterceptor`), `Retry` (`runtime.RetryPolicy`) | Custom LLM backend or shared `*llmprovider.Router`, per-step routing/telemetry/context dumps, custom backoff |
| **`Prompt`** | `Instructions`, `RunReminders`, `StepReminders`, `Composer`, `ProjectContext` | Static identity, RAG/memory recall, live step probes, custom `SystemPrompt` or project context loader (`prompt.ProjectContextSource` / `prompt.NoProjectContext`) |
| **`Tools`** | `Static` (`tool.NewFunc`/`tool.NewResultFunc`/`builtin.NewAskUserTool`), `Sources` (`runtime.ToolSourceFunc`), `Dispatcher` (`dispatch.New(...)`), `Interceptors` (`runtime.ToolInterceptor`), `Timeout` | Custom/overridden Go tools, step-dynamic tools, custom wave scheduler/truncator, auditing/caching/redaction middleware; bash inherits `Timeout` |
| **`Skills`** | `Sources` (`skill.NewDirSource`, `NewFSSource`, `NewStaticSource`, `NewMetaSource`) | Lazy-loaded Agent Skills wired across `load_skill`, `<available_skills>`, and read-only mounts |
| **`Workspace`** | `FS`, `Exec`, `Shell` (`*workspace.ShellOptions`: `Builtins`, `BaseEnv`, `OutputLimit`, `ArtifactDir`, `AuditLog`, `Audit`) | Virtual/remote FS, custom shell executor, pure-Go `agsh` builtins, structured `AuditSink` |
| **`Permission`** | `Rules` (including `Mode` and `Sandbox.Backend`), `Checkers` (`runtime.PermissionCheckerFunc` + `runtime.PermissionPass`), `Approver` | Declarative `permissions.json` delta rules, Engine-evaluated tool checkers preserved across `SetPermissionMode`, sync/async approvals |
| **`Policies`** | `Chain` (`policy.DefaultPolicies`, `policy.WithGuards`, `policy.MaxSteps`, `policy.MaxTotalTokens`, `policy.MaxDuration`, `policy.RepeatFail`, `policy.StopFunc`, `policy.WrapUp`, `policy.Notices`) | Empty `Chain` uses `policy.DefaultPolicies()`; a non-empty `Chain` is the complete policy chain (use `policy.WithGuards(...)` to customize guards while keeping wrap-up and notices) |
| **`Session`** | `Dir`, `Store`, `Engine` (`compact.DefaultEngine(...)`, `compact.NewEngine(...)`, or custom `runtime.SessionEngine`), `AsyncCompaction` | Custom DB/Redis/S3 store (`session.BlobReader`, `session.HistoryReader`, `session.Forker`, `session.CompactionChecker`), custom compaction trigger/compactor/history view. Empty `Engine` uses `compact.DefaultEngine()`. Set `AsyncCompaction: true` (or call `h.SetAsyncCompaction(true)`) for long-lived hosts |
| **`Sinks`** | `[]runtime.EventSink` (`runtime.EventSinkFunc`) | Multi-sink lifecycle event streaming (plus per-call `RunInput.Sink` / `Approver` / `Meta`) |

### 6.1 Common Customization Snippets (`axle` + `runtime`)

```go
h, err := axle.Open(ctx, axle.Config{
	Model: axle.ModelConfig{
		Router: routerCfg,
		Interceptors: []runtime.ModelInterceptor{
			func(next runtime.StreamFunc) runtime.StreamFunc {
				return func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
					info, _ := runtime.RunInfoFromContext(ctx)
					log.Printf("run=%s model=%s msgs=%d", info.RunID, req.Model, len(req.Messages))
					return next(ctx, req)
				}
			},
		},
	},
	Prompt: axle.PromptConfig{
		Instructions: "Always cite ticket IDs when referencing incidents.",
	},
	Tools: axle.ToolsConfig{
		Sources: []runtime.ToolSource{
			runtime.ToolSourceFunc(func(ctx context.Context, state runtime.ToolSourceState) ([]runtime.Tool, error) {
				return dynamicToolsForStep(ctx, sc.Step, sc.Meta), nil
			}),
		},
		Interceptors: []runtime.ToolInterceptor{
			func(next runtime.ToolExecFunc) runtime.ToolExecFunc {
				return func(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
					start := time.Now()
					res, err := next(ctx, call)
					metrics.ObserveTool(call.Name, time.Since(start), res.IsError)
					return res, err
				}
			},
		},
	},
	Permission: axle.PermissionConfig{
		Rules: &permission.Rules{Mode: permission.ModeStandard},
		// Layered checkers: return runtime.PermissionPass for unhandled tools to keep Mode/agsh guardrails intact.
		Checkers: []runtime.PermissionChecker{
			runtime.PermissionCheckerFunc(func(_ context.Context, call runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
				if call.Name == "delete_order" {
					return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "deletes customer order"}, nil
				}
				return runtime.PermissionDecision{Action: runtime.PermissionPass}, nil
			}),
		},
		Approver: hostApprover,
	},
	Policies: axle.PolicyConfig{Chain: policy.WithGuards(append(policy.DefaultGuards(), policy.MaxDuration(2*time.Minute))...)},
})
```

### 6.2 Which Package Should I Import? & SDK Stability

Root package `github.com/skoowoo/axle` is strictly the assembly and lifecycle backbone (`Open`, `Config`, `Harness`, `Runner`, `RunTyped`/`RunTypedText`, `NewSubAgentTool`, `MaybeRunTrampoline`) with zero duplicate aliases. Import each subsystem package directly for domain configuration and extensions, and `runtime` for kernel contracts and events:

| Need | Package | Notes |
| :--- | :--- | :--- |
| Turnkey assembly & lifecycle (`Open`, `Harness`, `RunTyped`, `NewSubAgentTool`) | `github.com/skoowoo/axle` | Assembly backbone (embeds `*runtime.Agent`, zero alias wrappers) |
| Pure microkernel: state machine, subsystem ports, interceptors, reminders, suspend/resume | `github.com/skoowoo/axle/runtime` | Pure kernel (zero OS/UI/schema deps) |
| Unified loop governance policies (budgets, stop guards, wrap-up synthesis, loop notices, repeat-fail) | `github.com/skoowoo/axle/policy` | `DefaultPolicies`, `WithGuards`, `MaxSteps`, `MaxTotalTokens`, `MaxDuration`, `RepeatFail`, `StopFunc`, `WrapUp`, `Notices` |
| Session timeline operations (`History`, `Exists`, `HasCompactedHistory`, `Fork`, `Delete`, `Compact`), persistence, recall & compaction | `github.com/skoowoo/axle/session` (`session/store`, `session/compact`) | `session.History`, `session.Exists`, `session.HasCompactedHistory`, `session.Fork`, `session.Delete`, `session.Compact`, `session.Open`, `session.NewRecallToolSource`, `session.NewRecallCueReminder`, `store.NewJSONLStore`, `compact.DefaultEngine`, `compact.NewEngine` |
| Tool definition, parallel wave dispatcher, built-ins & sub-agents | `github.com/skoowoo/axle/tool` (`tool/dispatch`, `tool/builtin`) | `tool.NewFunc`, `tool.WrapAgent`, `dispatch.New`, `dispatch.WithTruncator`, `builtin.DefaultWorkspaceTools` |
| Context dumps, request analysis & `ContextRecorder` | `github.com/skoowoo/axle/observe` | `DumpToDir`, `DumpToWriter`, `NewContextRecorder`, `AnalyzeRequest`, `FormatRequest` |
| Connect remote/local MCP servers | `github.com/skoowoo/axle/mcpclient` | Opt-in `runtime.Extension` via `mcpclient.WithServers(...)`; zero compile cost when unused |
| Load Agent Skills from disk / `embed.FS` / memory | `github.com/skoowoo/axle/skill` | `Meta`, `Source`, `List`, `NewDirSource`, `NewFSSource`, `NewStaticSource`, `NewMetaSource` |
| Custom LLM gateways, `AuthFunc`, `WireCodec`, or `IsErrorKind` | `github.com/skoowoo/axle/llmprovider` | `NewOpenAICompat`, `NewHTTPProvider`, `Router.Reload` |
| Custom prompt sections & project context sources | `github.com/skoowoo/axle/prompt` | `NewComposer`, `Static`, `DefaultSections`, `DefaultProjectContextSource`, `ProjectContextSource` |
| Fine-grained permission rules, custom `FS`/`Exec`, or `agsh` hooks | `permission` / `workspace` / `agsh` | Pass delta rules via `Permission.Rules`, layered tool checkers via `Permission.Checkers`, shell runtime knobs via `Workspace.Shell` |

**Stability commitment**: Core interfaces (`LLMProvider`, `Tool`, `SessionStore`, `SessionEngine`, `Approver`, `EventSink`, `PermissionChecker`) keep stable method signatures — new capabilities are introduced via optional extension interfaces (`runtime.ReadOnlyClassifier`, `runtime.ResourceInspector`, `runtime.BudgetReporter`, `runtime.AsyncCompactor`, `session.BlobReader`, `session.HistoryReader`, `session.Forker`, `session.Deleter`, `session.CompactionChecker`, `session.ManualCompactor`, `llmprovider.ModelLister`) or additive struct fields/options. `skill.Source` includes `ReadSkill` so a listed skill can always be loaded.

---

## 7. Using `runtime.New` Directly

Skip `axle.Open` and call `runtime.New` directly when you want the minimal microkernel with zero built-in workspace, compaction, or policy defaults. `runtime.New` requires `WithLLMProvider` (`WithSessionStore` defaults to an in-memory `runtime.EphemeralStore` and `WithSessionEngine` defaults to pass-through projection without compaction); registering tools or tool sources also requires `WithToolDispatcher`. Plug in remaining subsystems via `runtime.WithSessionEngine`, `runtime.WithLoopPolicies`, and `runtime.WithPromptComposer`:

```go
ag, err := runtime.New(
	runtime.WithLLMProvider(prov),
	runtime.WithModel("deepseek/deepseek-flash"),
	runtime.WithSessionEngine(compact.DefaultEngine()),
	runtime.WithToolDispatcher(dispatch.New()),
	runtime.WithTools(hostTools...),
	runtime.WithEventSinks(sink),
)
```

See [`examples/custom_compactor/main.go`](../examples/custom_compactor/main.go) for a complete runnable example.

## Related Guides

[Permissions & Security](./permissions.md) · [Prompt Management](./prompts.md) · [Tools & Extensions](./tools.md) · [Sessions & Compaction](./sessions.md) · [LLM Providers & Routing](./llmprovider.md) · [ACP Integration](./acp.md) · [`agsh` Agent Shell](./agsh.md)
