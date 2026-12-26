# Embedding Axle

Embed Axle into any Go application via `harness.Open`. You pass models, workspace, tools, skills, and storage explicitly and get back a ready-to-run `*harness.Harness`.

> **SDK boundary**: `harness.Open` never reads `~/.config/axle`, never scans `$HOME` for skills, and makes zero network calls on startup (context windows come from in-memory presets). Always `defer h.Close()` to release MCP connections, shells, and any auto-created temporary workspace.

---

## 1. Mental Model & Lifecycle

```text
harness.Config ──▶ harness.Open ──▶ *harness.Harness
                                       ├── RunText / Run / RunTyped
                                       ├── Sink (stream events)
                                       ├── Steer / FollowUp / Resume
                                       └── Close() (cleanup)
```

| Core Type | Role |
| :--- | :--- |
| `harness.Config` | Declarative entry point for models, workspace, tools, skills, permissions, and sessions |
| `harness.Harness` | Handle returned by `Open`; exposes `Agent`, `Router`, `Store`, `MCP`, `Cwd()`, `SetPermissionMode()`, `Close()` |
| `*runtime.Agent` | Execution engine (`Run`, `Steer`, `FollowUp`, `Resume`, `Compact`, `Fork`) |
| `SessionID` | Identifies a continuous conversation; empty auto-generates a new ID |
| `EventSink` | Streaming lifecycle callback (`EventTextDelta`, `EventToolStart`/`End`, `EventSuspended`, `EventRunEnd`, etc.) |

---

## 2. Minimal Example

```go
h, err := harness.Open(ctx, harness.Config{
	Router: provider.RouterConfig{
		DeepSeek: provider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
	},
	Sink: runtime.EventSinkFunc(func(ev runtime.Event) {
		if ev.Type == runtime.EventTextDelta {
			fmt.Print(ev.Delta)
		}
	}),
})
if err != nil {
	return err
}
defer h.Close()

_, err = h.RunText(ctx, "demo", "Introduce yourself in one sentence.")
```

- **Default workspace**: Omitting `Cwd` creates an isolated temporary directory (`h.Cwd()`), automatically deleted on `h.Close()`. Set `DisableWorkspace: true` to disable the workspace and all built-in file/shell tools.
- **Default permissions**: Uses the built-in 8/10 `agsh` safety baseline (`permission.ModeStandard`). See [Permissions & Security](./permissions.md).
- **Env helper**: Call `RouterConfig.WithEnv()` to backfill empty API keys from process environment variables only.
- **Linux Landlock sandbox requirement**: Any Go binary embedding `harness` / `agsh` on Linux **must** call `agsh.MaybeRunTrampoline()` as the very first line of `main()` so child processes can apply Landlock LSM rules cleanly via self-exec:
  ```go
  func main() {
      agsh.MaybeRunTrampoline()
      // ... rest of your server / app startup
  }
  ```

---

## 3. Production Setup (Tools, Skills, MCP, Sessions, Approvals)

```go
h, err := harness.Open(ctx, harness.Config{
	Router: provider.RouterConfig{
		DefaultModel: "deepseek/deepseek-flash",
		DeepSeek:     provider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
	},
	Cwd:            cwd,
	Instructions:   "You are a concise engineering assistant.",
	Skills:         []runtime.SkillSource{skill.NewFSSource(embeddedSkills, "skills")},
	Tools:          hostTools,
	MCPServers:     mcpServers,
	MCPOptions:     mcpclient.ConnectOptions{BestEffort: true},
	SessionDir:     sessionDir,
	PermissionMode: permission.ModeSupervised,
	Approver:       hostApprover,
	Sink:           eventSink,
	AgentOptions: []runtime.Option{
		runtime.WithMaxTotalTokens(100_000),
		runtime.WithDoomLoopLimit(3),
	},
})
if err != nil {
	return err
}
defer h.Close()
```

Key options at a glance:
- **Workspace**: Use `Workspace.WrapFS` with `workspace.DenyDirs(fs, dirs...)` to hide specific subtrees, or `DisableWorkspace: true` to disable workspace and all built-in tools.
- **Skills**: Load from disk (`NewDirSource`), `embed.FS` (`NewFSSource`), memory (`NewStaticSource`), or pre-selected paths (`NewPathSource`). Disk skill dirs are automatically mounted read-only.
- **MCP**: `BestEffort: true` keeps starting even if one server is offline (check `h.MCP.Statuses()`). Server Resources and Prompts are auto-exposed as read-only helper tools unless disabled in `MCPOptions`.
- **Sessions**: `SessionDir` uses local JSONL + `blobs/` + automatic L1/L2/L3 compaction; `SessionStore` plugs in a custom backend; omitting both uses memory.
- **Images**: Convert local image paths with `workspace.ImageFileBlocks` (supports `Root` confinement and `SkipInvalid: true`).

### 3.1 Long-Lived Server Pattern (Shared Router + Cached Harness + Per-Run Overrides)

In long-lived servers (desktop apps, web backends, multi-channel bots), separate lifecycles into three layers instead of calling `harness.Open`/`Close` on every turn:

1. **Process-wide (`provider.Router` + `SessionStore`)**: Create one `provider.BuildRouter(cfg)` (shares the HTTP connection pool) and pass it via `Config.Provider`. Call `router.Reload(newCfg)` to hot-swap API keys without tearing down active harnesses.
2. **Long-lived per workspace/bot (`*harness.Harness`)**: Keep `Cwd`, `Instructions`, `Skills`, and `Tools` stable so prompt caching (`StaticPrefix`) stays byte-stable and `h.Agent.Steer()` / `h.Agent.FollowUp()` work across turns.
3. **Per invocation (`runtime.RunInput` / `runtime.ResumeInput`)**: Pass per-request `Sink` (e.g., an HTTP SSE stream), `Approver` (e.g., interactive UI approver for chat, `runtime.DenyApprover()` for unattended cron/background jobs, or `runtime.SuspendApprover()` for async IM cards), and `Meta`. Inside tools and interceptors, read per-invocation state via `runtime.RunInfoFromContext(ctx)` (`RunID`, `SessionID`, `Meta`).

> For raw, tool-less, instruction-less single-turn LLM completions (such as welcome messages or classifiers), call `runtime.New(runtime.WithProvider(router), runtime.WithModel(model))` or `router.Stream(...)` directly rather than `harness.Open`.

---

## 4. Runtime Events

Every event carries `RunID` (matching `RunResult.RunID`), `SessionID`, and `Step`. Events are serialized per run and do not block across concurrent sessions.

| Tier | Events | Purpose |
| :--- | :--- | :--- |
| **Core** | `EventTextDelta`, `EventToolStart`, `EventToolEnd`, `EventRunEnd` | Minimum set for a working UI: streamed answer, tool progress (`ToolResult.Locations`, `Blocks`), and final summary (`StopReason` via `runtime.Stop*` constants, `Usage`, `Step`, `DurationMs`) |
| **Rich UX** | `EventThoughtDelta`, `EventUsage`, `EventCompactStart`/`End`, `EventSubAgent`, `EventSuspended`, `EventError` | Reasoning stream, per-call usage (`TTFTMs`, `DurationMs`), compaction telemetry (`Compact.BeforeTokens`/`AfterTokens`), child sub-agent events, async suspension, and structured errors (`ErrorKind`, `Retryable`) |
| **Control & Notices** | `EventRunStart`, `EventStepStart`/`End`, `EventSteer`, `EventStatus` | Run/step boundaries (`EventStepEnd` carries `Message`, `Usage`, `TTFTMs`), steering confirmation, and user-facing notices (retries, doom-loop stops, MCP reconnects) |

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

Customize with `WithTypedValidator`, `WithTypedRetries`, and `WithTypedName`.

### 5.2 Isolated Sub-Agents (`harness.NewSubAgentTool`)

Sub-agents are built for **autonomous, zero-approval, low-harm, isolated** delegated tasks:
- **Zero approval & non-interactive**: No prompts, no `ask_user`, no `Suspend`; any `Ask` fails closed.
- **No nesting**: Structurally prevented from invoking other sub-agents.
- **Ephemeral workspace**: Fresh temp directory per call, deleted on exit; mount inputs via `ReadOnlyPaths`, `CopyPaths`, or in-memory `Files` (or dynamically via `AddReadOnlyPaths` / `AddCopyPaths` / `AddFile`).
- **Domain tools**: Pass custom read-only Go tools via `SubAgentConfig.Tools` (nested sub-agents, interactive tools, and `destructiveHint` tools are stripped/denied automatically).
- **Automatic rollup**: Token usage rolls into parent `TotalUsage` and `MaxTotalTokens`; child events forward as `EventSubAgent`.

```go
researcher, err := harness.NewSubAgentTool(harness.SubAgentConfig{
	Name:          "researcher",
	Description:   "Research docs and code in an isolated workspace and return concise findings",
	Provider:      prov,
	Model:         "deepseek/deepseek-flash",
	ReadOnlyPaths: []string{"./docs", "./README.md"},
	CopyPaths:     []string{"./testdata/sample.json"},
	Files:         map[string][]byte{"checklist.md": []byte("- Check edge cases\n")},
	MaxSteps:      12,
})
// Add researcher to harness.Config.Tools
```

### 5.3 Mid-Run Intervention (`Steer` & `FollowUp`)

```go
// Redirect an active run after the current tool completes (skips unstarted tools in the batch).
// Returns false if no run is active for sessionID.
if !h.Agent.Steer(sessionID, runtime.TextBlock("Stop and inspect only prod logs")) {
	_, err = h.RunText(ctx, sessionID, "Stop and inspect only prod logs")
}

// Queue a follow-up turn to run automatically once the current turn finishes.
h.Agent.FollowUp(sessionID, runtime.TextBlock("Summarize the findings in Markdown"))
```

### 5.4 Cross-Process Suspend and Resume

For web backends, IM approval cards, or webhooks where blocking a goroutine is impossible, Axle serializes the mid-batch checkpoint to a persistent `SessionStore` and returns immediately with `StopReason == "suspended"`:

- **Async approval (`SuspendKindApproval`)**: Set `Approver: runtime.SuspendApprover()`. Resume later with `Approved`.
- **Async tool (`SuspendKindTool`)**: Return `runtime.Suspend("waiting webhook", payload)` from `Tool.Execute`. Resume later with `ToolResult`.

```go
// Process A: suspends immediately and exits
hA, _ := harness.Open(ctx, harness.Config{
	SessionDir:     "/data/sessions",
	PermissionMode: permission.ModeSupervised,
	Approver:       runtime.SuspendApprover(),
	Tools:          myTools,
})
res, err := hA.RunText(ctx, sid, "Deploy v1.4.0")
_ = hA.Close()
token := res.PendingAction.Token

// Process B (hours later): resume using the same SessionDir
approved := true
res, err = hB.Agent.Resume(ctx, runtime.ResumeInput{
	SessionID: sid,
	Token:     token,
	Approved:  &approved, // For SuspendKindTool, pass ToolResult instead
})
```

Call `hB.Agent.CancelPending(ctx, sid, "timed out")` to abort and unlock a suspended session. See the runnable example in [`examples/suspend_resume/main.go`](../examples/suspend_resume/main.go).

---

## 6. `harness.Config` Reference

| Group | Fields | Notes |
| :--- | :--- | :--- |
| **Model** | `Provider`, `Router`, `Model`, `Reasoning` | Set either `Provider` (custom/mock) or `Router` (API keys). Empty `Model` is inferred from `Router` |
| **Workspace** | `Cwd`, `DisableWorkspace`, `Workspace` | Empty `Cwd` creates an ephemeral temp workspace. `Workspace` configures `ExtraWritableDirs`, `ReadOnlyDirs`, `FS`, `WrapFS`, `Exec`, `Shell`, `ProjectContext` |
| **Capabilities** | `Instructions`, `Skills`, `Tools`, `MCPServers`, `MCPOptions` | `Instructions` enters the cacheable prefix; `Tools` override built-ins by name |
| **Safety** | `PermissionMode`, `PermissionPolicy`, `Approver`, `QuestionPrompter` | See [Permissions & Security](./permissions.md) |
| **State & Hooks** | `SessionDir`, `SessionStore`, `Sink`, `AgentOptions` | `AgentOptions` passes through any `runtime.Option` (`WithContextSources`, `WithCompactor`, `WithToolInterceptors`, etc.) |

---

## 7. Using `runtime.New` Directly

Skip `harness.Open` and call `runtime.New` directly when you want zero built-in workspace/MCP/compaction defaults or are writing pure unit tests:

```go
ag, err := runtime.New(
	runtime.WithProvider(prov),
	runtime.WithModel("deepseek/deepseek-flash"),
	runtime.WithTools(hostTools...),
	runtime.WithEventSinks(sink),
)
```

See [`examples/custom_compactor/main.go`](../examples/custom_compactor/main.go) for a complete runnable example.

## Related Guides

[Permissions & Security](./permissions.md) · [Prompt Management](./prompts.md) · [Tools & Extensions](./tools.md) · [Sessions & Compaction](./sessions.md) · [Providers & Routing](./providers.md) · [ACP Integration](./acp.md)
