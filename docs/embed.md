# Embedding Axle (Go SDK)

Embed Axle into any Go application via the single-import root package `github.com/skoowoo/axle` (`axle.Open`). You pass models, workspace, tools, skills, and storage explicitly and get back a ready-to-run `*axle.Harness`.

> **SDK & dependency boundary**:
> - `axle.Open` never reads `~/.config/axle`, never scans `$HOME` for skills, and makes zero network calls on startup (context windows come from in-memory presets). Always `defer h.Close()` to release plugins, shells, and any auto-created temporary workspace.
> - CLI, TUI, ACP, and TOML config live in the separate `cmd/axle` Go module — importing `github.com/skoowoo/axle` pulls **zero** TUI/CLI/TOML dependencies, and MCP (`mcpclient`) is compiled in only when you opt in via `mcpclient.WithServers`.

---

## 1. Mental Model & Lifecycle

```text
axle.Config (+ optional modules) ──▶ axle.Open ──▶ *axle.Harness
                                                      ├── Session(id) ──▶ *axle.Session
                                                      │     ├── Run / RunText / ResumeSuspended
                                                      │     ├── Steer / FollowUp / IsRunning
                                                      │     ├── History / Compact / Fork
                                                      │     └── Pending / CancelPending
                                                      ├── SetPermissionMode / Cwd / Router / Store
                                                      └── Close() (cleanup)
```

| Core Type | Role |
| :--- | :--- |
| `axle.Config` | Assembly-time config organized by resource (`Model`, `Prompt`, `Tools`, `Workspace`, `Permission`, `Stop`, `Session`, `Sinks`) |
| `axle.Extension` (`runtime.Extension`) | Optional external module hook passed to `axle.Open(ctx, cfg, exts...)` (e.g. `mcpclient.WithServers`) |
| `*axle.Harness` | Process/workspace handle returned by `Open`; exposes `Session(id)`, `Router`, `Store`, `Agent`, `Cwd()`, `SetPermissionMode()`, `PermissionEngine()`, `Close()`, plus convenience `Run`/`RunText`/`ResumeSuspended` |
| `*axle.Session` | Lightweight handle bound to one conversation ID (`h.Session(id)`); unifies `Run`, `RunText`, `ResumeSuspended`, `Steer`, `FollowUp`, `IsRunning`, `History`, `Compact`, `Fork`, `Pending`, `CancelPending` (empty `id` auto-generates a UUID) |
| `EventSink` | Streaming lifecycle callback (`EventTextDelta`, `EventToolStart`/`End`, `EventSuspended`, `EventRunEnd`, etc.) |

---

## 2. Minimal Example

```go
import "github.com/skoowoo/axle"

h, err := axle.Open(ctx, axle.Config{
	Model: axle.ModelConfig{
		Router: axle.RouterConfig{
			DeepSeek: axle.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
		},
	},
	Sinks: []axle.EventSink{axle.EventSinkFunc(func(ev axle.Event) {
		if ev.Type == axle.EventTextDelta {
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
- **Default permissions**: Configure `Permission.Rules` (including `Mode`) and `Permission.Approver`. The default mode is the built-in 8/10 baseline (`axle.ModeStandard`). See [Permissions & Security](./permissions.md).
- **Env helper**: Call `RouterConfig.WithEnv()` to backfill empty API keys from process environment variables only.
- **Runnable example**: See [`examples/quickstart/main.go`](../examples/quickstart/main.go) for a complete single-import example covering streaming, custom tools, and `axle.RunTyped`.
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
		Router: axle.RouterConfig{
			DefaultModel: "deepseek/deepseek-flash",
			DeepSeek:     axle.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
		},
	},
	Prompt: axle.PromptConfig{
		Instructions: "You are a concise engineering assistant.",
	},
	Tools: axle.ToolsConfig{
		Static: hostTools,
		Skills: []axle.SkillSource{skill.NewFSSource(embeddedSkills, "skills")},
	},
	Workspace: axle.WorkspaceConfig{
		Cwd: cwd,
	},
	Permission: axle.PermissionConfig{
		Rules: &permission.Rules{Mode: permission.ModeSupervised},
		Approver:     hostApprover,
	},
	Stop: axle.StopConfig{
		StopConditions: []runtime.StopCondition{
			runtime.MaxSteps(64),
			runtime.RepeatFailLimit(3),
			runtime.MaxTotalTokens(100_000),
		},
	},
	Session: axle.SessionConfig{
		Dir: sessionDir,
	},
	Sinks: []axle.EventSink{eventSink},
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
- **Images**: Convert local image paths with `axle.ImageFileBlocks` / `axle.ImageFileBlock` (supports `Root` confinement and `SkipInvalid: true`).

### 3.1 Long-Lived Server Pattern (Shared Router + Cached Harness + Per-Run Overrides)

In long-lived servers (desktop apps, web backends, multi-channel bots), separate lifecycles into three layers instead of calling `axle.Open`/`Close` on every turn:

1. **Process-wide (`axle.Router` + `SessionStore`)**: Create one `axle.BuildRouter(cfg)` (shares the HTTP connection pool) and pass it via `Model.LLMProvider` — `axle.Open` automatically inherits `router.DefaultModel()` when `Model.Model` is empty. Call `router.Reload(newCfg)` to hot-swap API keys without tearing down active harnesses.
2. **Long-lived per workspace/bot (`*axle.Harness`)**: Keep `Workspace.Cwd`, `Prompt.Instructions`, `Tools.Skills`, and `Tools.Static` stable so prompt caching (`StaticPrefix`) stays byte-stable and `h.Session(id).Steer()` / `FollowUp()` work across turns.
3. **Per invocation (`axle.RunInput` / `axle.ResumeInput`)**: Pass per-request `Reminder` (turn-wide ephemeral context), `Sink` (e.g., an HTTP SSE stream), `Approver` (e.g., interactive UI approver for chat, `runtime.DenyApprover()` for unattended cron/background jobs, or `runtime.SuspendApprover()` for async IM cards), and `Meta`. Inside tools and interceptors, read per-invocation state via `runtime.RunInfoFromContext(ctx)` (`RunID`, `SessionID`, `Meta`).

> For raw, tool-less, instruction-less single-turn LLM completions (such as welcome messages or classifiers), call `runtime.New(runtime.WithLLMProvider(router), runtime.WithModel(model))` or `router.Stream(...)` directly rather than `axle.Open`.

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

### 5.1 Structured Output (`runtime.RunTyped[T]`)

Derives a JSON Schema from a Go struct, decodes the final answer into `T`, and feeds parse/validation errors back to the model for automatic retries (default: 2):

```go
type Decision struct {
	Action string `json:"action" jsonschema:"approve or reject"`
	Reason string `json:"reason"`
}

out, err := runtime.RunTyped[Decision](ctx, h.Agent, runtime.RunInput{
	SessionID: sessionID,
	Blocks:    []runtime.ContentBlock{runtime.TextBlock("Review this ticket...")},
})
// out.Value is Decision
```

Customize with `WithTypedValidator`, `WithTypedRetries`, and `WithTypedName`. When `RunInput.NoPersist` is true, `RunTyped` keeps an ephemeral in-memory history across repair retries without touching `SessionStore`; if a run stops early (e.g. `StopSuspended`), `RunTyped` returns immediately with `out.Result` intact.

### 5.2 Isolated Sub-Agents (`axle.NewSubAgentTool`)

Sub-agents are exposed as regular `runtime.Tool` instances for **parallel, autonomous, auxiliary** subtasks whose noisy exploration should stay out of the parent agent's context window:
- **Tool-shaped & parallel-safe**: Declares `Annotations.SubAgent = true` and `Annotations.Concurrency = runtime.ToolConcurrencyParallel`, so multiple sub-agent calls in a single parent turn run concurrently (each with its own temp directory and ephemeral session).
- **Zero approval & no nesting**: No prompts, no `ask_user`, no `Suspend`; any `Ask` fails closed (`Deny`), and nested sub-agents are structurally forbidden.
- **Ephemeral writable workspace + broad read access**: Each invocation gets a fresh temporary writable directory deleted on exit (`Sandbox.IsolateWrites: true` confines writes strictly inside that directory, with `TMPDIR`/`XDG_CACHE_HOME`/`GOCACHE` redirected inside the scratch workspace so host `/tmp` and caches are never touched). The enclosing parent agent's workspace (`Cwd`, `ExtraWritableDirs`, `ReadOnlyDirs`) is automatically inherited read-only, and non-sensitive host reads are allowed by default (`Path.DefaultRead: "allow"` with sensitive credential paths hard-denied; customize via `Rules` using the same permission model as the main agent). Seed extra scratch inputs with `CopyPaths` or in-memory `Files`, or attach extra `ReadOnlyDirs`.
- **Distilled result only & prompt-cache friendly**: Intermediate steps stay inside the sub-agent's ephemeral session; only the final concise answer returns to the parent (with a tool-less synthesis turn if `MaxSteps` is reached mid-tool-loop, plus built-in compaction). Random temp paths are injected via an ephemeral `RunReminder` rather than `StaticPrefix` so parallel/repeated calls share prompt caches.
- **Automatic rollup**: Token usage rolls into parent `TotalUsage` and `MaxTotalTokens`; child events forward as `EventSubAgent`.

```go
router := axle.BuildRouter(routerCfg)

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
s := h.Session(sessionID)

// Redirect an active run after the current tool completes (skips unstarted tools in the batch).
// Returns false if no run is active for this session.
if !s.Steer(axle.TextBlock("Stop and inspect only prod logs")) {
	_, err = s.RunText(ctx, "Stop and inspect only prod logs")
}

// Queue a follow-up turn to run automatically once the current turn finishes.
s.FollowUp(axle.TextBlock("Summarize the findings in Markdown"))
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
res, err := hA.Session(sid).RunText(ctx, "Deploy v1.4.0")
_ = hA.Close()
token := res.PendingAction.Token

// Process B (hours later): resume using the same Session.Dir
approved := true
sB := hB.Session(sid)
res, err = sB.ResumeSuspended(ctx, axle.ResumeInput{
	Token:    token,
	Approved: &approved, // For SuspendKindTool, pass ToolResult instead
})
```

Call `sB.CancelPending(ctx, "timed out")` to abort and unlock a suspended session (or inspect `sB.Pending(ctx)`). See the runnable example in [`examples/suspend_resume/main.go`](../examples/suspend_resume/main.go). Resume restores the checkpointed step, usage, elapsed time, and tool-failure counters so stop conditions and the next loop-state reminder continue from the same run progress.

### 5.5 Dynamic Reminders (Run vs. Step)

To inject changing context (memory/RAG, live tenant state, mid-run notices) without breaking `StaticPrefix` prompt caching or polluting persisted session history, Axle attaches reminders as an ephemeral `<system-reminder>` tail message:

| Scope | API | Persistence | When to Use |
| :--- | :--- | :--- | :--- |
| **Run-wide** (all steps in one `Run`) | `RunInput.Reminder` or `Prompt.RunReminders` | Ephemeral (preserved across `Suspend`/`Resume`, never written to `SessionStore`) | Memory/RAG recall, live ticket/user context, per-run constraints (`Prompt.RunReminders` runs once per `Run`) |
| **Single-step** (one model call only) | `Prompt.StepReminders` | Ephemeral (not carried over to the next step; return `""` when silent) | Live status probes, mid-run mode/state drift notices |
| **Built-in loop notices** (every model call) | Runtime-injected | Ephemeral (never written to `SessionStore`) | Step budget, elapsed time, previous-step tool/parallel usage, wrap-up and failure notices |
| **Session history** (persisted) | `h.Session(sid).Steer(...)` | Written to `SessionStore` | Mid-run user corrections or new facts that should remain in conversation history |

```go
h, err := axle.Open(ctx, axle.Config{
	Model: axle.ModelConfig{Router: routerCfg},
	Prompt: axle.PromptConfig{
		// Runs once at the start of each Run; reused across every step of that run.
		RunReminders: []runtime.RunReminder{
			runtime.RunReminderFunc(func(ctx context.Context, st runtime.ReminderState) (string, error) {
				return recallMemories(ctx, st.Meta["user_id"], st.Input), nil
			}),
		},
		// Runs before each individual model call; applies only to that single step.
		StepReminders: []runtime.StepReminder{
			runtime.StepReminderFunc(func(ctx context.Context, st runtime.ReminderState) (string, error) {
				return liveWarningIfAny(st.SessionID), nil
			}),
		},
	},
})

// Or pass a one-off run-wide reminder directly on a single call:
_, err = h.Run(ctx, axle.RunInput{
	SessionID: sid,
	Blocks:    []axle.ContentBlock{axle.TextBlock("Review the open ticket")},
	Reminder:  "<ticket id=\"TK-42\" priority=\"high\" />",
})
```

See [Prompt Management](./prompts.md) for cache breakpoints and context inspection (`--dump-context` / `/context`).

---

## 6. `axle.Config` Reference & Programmable Customization

Every programmable customization hook lives directly on the domain resource object where you look for it — there is no separate plugin framework or parallel registry:

```text
axle.Config
 ├── Model     (ModelConfig)      Model, LLMProvider/Router, Reasoning, Interceptors, Retry
 ├── Prompt    (PromptConfig)     Instructions, RunReminders, StepReminders, Composer, ProjectContext
 ├── Tools     (ToolsConfig)      Static, Sources, Interceptors, Skills, QuestionPrompter, Timeout
 ├── Workspace (WorkspaceConfig)  Cwd, DisableWorkspace, ExtraWritableDirs, ReadOnlyDirs, FS, Exec, Shell (*axle.ShellConfig)
 ├── Permission    (PermissionConfig)     Rules, Checkers (Engine PermissionPass), Approver
 ├── Stop      (StopConfig)       StopConditions
 ├── Session   (SessionConfig)    Dir, Store, Compactor, CompactTrigger
 └── Sinks     ([]EventSink)      Lifecycle event subscribers
```

| Resource | Programmable Hooks | Typical Use |
| :--- | :--- | :--- |
| **`Model`** | `LLMProvider`, `Interceptors` (`runtime.ModelInterceptor`), `Retry` (`runtime.RetryPolicy`) | Custom LLM backend or shared `*Router`, per-step routing/telemetry/context dumps, custom backoff |
| **`Prompt`** | `Instructions`, `RunReminders`, `StepReminders`, `Composer`, `ProjectContext` | Static identity, RAG/memory recall, live step probes, custom `SystemPrompt` or project context loader (`prompt.ProjectContextSource` / `prompt.NoProjectContext`) |
| **`Tools`** | `Static` (`NewFuncTool`/`NewResultTool`), `Sources` (`runtime.ToolSourceFunc`), `Interceptors` (`runtime.ToolInterceptor`), `Skills`, `QuestionPrompter`, `Timeout` | Custom/overridden Go tools, step-dynamic tools, auditing/caching/redaction middleware, Skills, `ask_user`; bash inherits `Timeout` |
| **`Workspace`** | `FS`, `Exec`, `Shell` (`Builtins`, `BaseEnv`, `OutputLimit`, `ArtifactDir`, `AuditLog`, `Audit`) | Virtual/remote FS, custom shell executor, pure-Go `agsh` builtins, structured `AuditSink` |
| **`Permission`** | `Rules` (including `Mode` and `Sandbox.Backend`), `Checkers` (`runtime.PermissionCheckerFunc` + `runtime.PermissionPass`), `Approver` | Declarative `permissions.json` delta rules, Engine-evaluated tool checkers preserved across `SetPermissionMode`, sync/async approvals |
| **`Stop`** | `StopConditions` (`runtime.DefaultStopConditions`, `MaxSteps`, `MaxTotalTokens`, `MaxDuration`, `RepeatFailLimit`) | Empty list uses `MaxSteps(64)` + `RepeatFailLimit(3)`; a non-empty list is the complete run guard set (append onto `runtime.DefaultStopConditions()` to keep defaults) |
| **`Session`** | `Dir`, `Store`, `Compactor`, `CompactTrigger` | Custom DB/Redis/S3 store (`BlobReader`, `SessionHistoryReader`, `SessionForker`), custom summarization, or trigger. Long-lived hosts call `h.SetAsyncCompaction(true)` after `Open` |
| **`Sinks`** | `[]EventSink` (`EventSinkFunc`) | Multi-sink lifecycle event streaming (plus per-call `RunInput.Sink` / `Approver` / `Meta`) |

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
	Stop: axle.StopConfig{
		StopConditions: append(runtime.DefaultStopConditions(), runtime.MaxDuration(2*time.Minute)),
	},
})
```

### 6.2 Which Package Should I Import? & SDK Stability

Root package `github.com/skoowoo/axle` keeps a concise entry-point surface (`Open`, `Config`, `Harness`, `Session`, `RunTyped`, `NewFuncTool`, `NewResultTool`, `NewSubAgentTool`, core event/mode aliases). Import focused subpackages directly for advanced customization:

| Need | Package | Notes |
| :--- | :--- | :--- |
| Standard embedding (`Open`, `Session`, `RunTyped`, `NewFuncTool`, sub-agents, images) | `github.com/skoowoo/axle` | Minimal primary entry point |
| Pure kernel types, interceptors, reminders, custom permission checkers, suspend/resume, stop conditions | `github.com/skoowoo/axle/runtime` | Pure kernel (zero OS/UI deps) |
| Context dumps, request analysis & `ContextRecorder` | `github.com/skoowoo/axle/observe` | `DumpToDir`, `DumpToWriter`, `NewContextRecorder`, `AnalyzeRequest`, `FormatRequest` |
| Connect remote/local MCP servers | `github.com/skoowoo/axle/mcpclient` | Opt-in `runtime.Extension` via `mcpclient.WithServers(...)`; zero compile cost when unused |
| Load Agent Skills from disk / `embed.FS` / memory | `github.com/skoowoo/axle/skill` | `NewDirSource`, `NewFSSource`, `NewStaticSource`, `NewMetaSource` |
| Direct JSONL session admin / blob GC / custom compactor | `github.com/skoowoo/axle/session` | `NewJSONLStore`, `GCBlobs`, `SummaryCompactor`, `ThresholdTrigger` |
| Custom LLM gateways, `AuthFunc`, `WireCodec`, or `IsErrorKind` | `github.com/skoowoo/axle/llmprovider` | `NewOpenAICompat`, `NewHTTPProvider`, `Router.Reload` |
| Custom prompt sections & project context sources | `github.com/skoowoo/axle/prompt` | `DefaultSections`, `DefaultProjectContext`, `ProjectContextSource` |
| Fine-grained permission rules, custom `FS`/`Exec`, or `agsh` hooks | `permission` / `workspace` / `agsh` | Pass delta rules via `Permission.Rules`, layered tool checkers via `Permission.Checkers`, shell runtime knobs via `Workspace.Shell` |

**Stability commitment**: Core interfaces (`LLMProvider`, `Tool`, `SessionStore`, `Approver`, `EventSink`, `PermissionChecker`) keep stable method signatures — new capabilities are introduced via optional extension interfaces (`ReadOnlyClassifier`, `BlobReader`, `BlobPrefixReader`, `SessionHistoryReader`, `SessionForker`, `ModelLister`, `skill.Reader`) or additive struct fields/options.

---

## 7. Using `runtime.New` Directly

Skip `axle.Open` and call `runtime.New` directly when you want zero built-in workspace/compaction defaults or are writing pure unit tests:

```go
ag, err := runtime.New(
	runtime.WithLLMProvider(prov),
	runtime.WithModel("deepseek/deepseek-flash"),
	runtime.WithTools(hostTools...),
	runtime.WithEventSinks(sink),
)
```

See [`examples/custom_compactor/main.go`](../examples/custom_compactor/main.go) for a complete runnable example.

## Related Guides

[Permissions & Security](./permissions.md) · [Prompt Management](./prompts.md) · [Tools & Extensions](./tools.md) · [Sessions & Compaction](./sessions.md) · [LLM Providers & Routing](./llmprovider.md) · [ACP Integration](./acp.md) · [`agsh` Agent Shell](./agsh.md)
