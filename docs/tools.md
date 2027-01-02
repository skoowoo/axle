# Tools & Extensions

Built-in workspace tools, custom Go tools, dynamic per-step tools, and remote MCP tools all implement the same `runtime.Tool` contract. They share one registry (`tool.Registry`), one two-phase wave runner (`tool.Runner`), one permission pipeline, one interceptor chain, and one UTF-8-safe output truncator.

---

## 1. Built-In Tools

`axle.Open` automatically attaches the four core workspace tools (`builtin.DefaultWorkspaceTools`) unless `Workspace.DisableWorkspace` is set:

| Tool | Role / Side Effect | Scheduling | Purpose |
| :--- | :--- | :--- | :--- |
| `read` | Read-only | Parallel | Read text files by line range or load images. |
| `edit` | Mutating | Exclusive barrier | Exact snippet replacement (supports multiple edits per call). |
| `write` | Mutating | Exclusive barrier | Create or overwrite a file. |
| `bash` | Dynamic read-only or mutating (`Shell`) | Parallel when pure read-only; exclusive when mutating | Run stateless shell commands in `agsh` (real OS `&` background jobs persist until `Close()`; oversized output spills lazily to an artifact file). |
| `ask_user` | Interactive | Exclusive barrier (always) | Optional tool (`builtin.NewAskUserTool`, enabled in TUI) to ask clarifying questions; exempt from single-call `Tools.Timeout`. |
| `subagent` | Isolated auxiliary (`SubAgent`) | Parallel | Optional tool (`axle.NewSubAgentTool`) delegating focused work to an isolated sub-agent; exempt from single-call `Tools.Timeout`. |

### Two-Phase Parallel Wave Scheduling

Axle separates **side-effect & permission traits** (`ReadOnly`, `Destructive`, `Shell`, `Interactive`, `SubAgent`) from **scheduling concurrency** (`ToolConcurrencyDefault`, `ToolConcurrencyParallel`, `ToolConcurrencyExclusive`):

- By default, read-only tools (static or dynamically classified via `runtime.ReadOnlyClassifier`) run in parallel, mutating and interactive tools act as exclusive barriers, and state-isolated tools such as `subagent` declare explicit parallel concurrency.
- Every contiguous parallel wave runs in **two phases**:
  1. **Phase 1 — Sequential admission**: Evaluates permissions and executes interactive or async approvals in call order so approval UIs never race and `Suspend` checkpoints remain deterministic.
  2. **Phase 2 — Concurrent execution**: Runs all admitted calls concurrently up to `Tools.MaxConcurrency` (default `8`), preserving call order in the returned batch and rolling up any child token usage (`ToolResult.Usage`).

---

## 2. Custom Go Tools & Overrides

- **Typed text tools (`tool.NewFunc`)**: Define a Go function with a typed input struct; Axle automatically derives the JSON Schema, unmarshals inputs, and formats errors. Inside any tool handler, read per-invocation `RunID`, `SessionID`, and `Meta` via `runtime.RunInfoFromContext(ctx)`.
- **Rich tools (`tool.NewResultFunc`)**: Same typed schema ergonomics, returning a full `runtime.ToolResult` with multimodal `Blocks`, file `Locations`, or structured `Meta`.
- **Tool annotations**: Tag tools with `tool.WithReadOnly()`, `tool.WithDestructive()`, `tool.WithConcurrency(...)`, or `tool.WithMeta(...)` so permissions and wave scheduling behave accurately without hardcoded name checks.
- **Overriding built-ins**: Tool registration deduplicates by `Name` and **later registrations win**—registering a custom tool named `"read"` in `Tools.Static` cleanly replaces the built-in `read` tool.

---

## 3. Dynamic Tools (`ToolSource`) & MCP

### Step-Dynamic Tools

Implement `runtime.ToolSource` (`runtime.ToolSourceFunc`) and attach it via `Tools.Sources` to change the available tool set per step based on `Step`, `SessionID`, or caller `Meta`. Built-in dynamic capabilities such as `load_skill` and `recall_history` use this same mechanism.

### Remote & Local MCP Tools (`mcpclient`)

Attach Streamable HTTP, SSE (with custom headers and OAuth2), or Stdio MCP servers to `axle.Open` via `mcpclient.WithServers(...)`. Connections close automatically on `h.Close()`, and `BestEffort: true` lets the harness start even when an optional server is offline.

> **Protocol scope**: Axle's MCP client intentionally supports **MCP Tools only** (`tools/list`, `tools/call`, `readOnlyHint`/`destructiveHint`, `allow_tools` filtering, multimodal tool results, progress notifications, and `tools/list_changed` refresh). Standalone MCP Resources, Prompts, and Sampling/Roots are intentionally unsupported—use Agent Skills (`SKILL.md`) for reusable prompt workflows and tools for data access.

---

## 4. Interceptors, Permissions & Truncation

- **Interceptors (`Tools.Interceptors`)**: Wrap `Tool.Execute` like HTTP middleware for audit logging, latency metrics, argument rewriting, or error normalization.
- **Permissions & Approvals (`Permission.Checkers` / `Approver`)**: Evaluated centrally during Phase 1 admission before any tool executes. See [Permissions & Security](./permissions.md).
- **Output Truncation (`Tools.Truncator`)**: Oversized tool outputs are capped by `tool.DefaultOutputTruncator` (UTF-8-safe **36 KiB** limit preserving head and tail) before entering conversation history.
- **Per-tool timeout (`Tools.Timeout`)**: Defaults to **5 minutes** (negative disables); built-in `bash` inherits the same clock.

---

## 5. Example

```go
type WeatherIn struct {
	City string `json:"city" jsonschema:"City name, e.g. Tokyo"`
}

weatherTool := tool.NewFunc(
	"get_weather",
	"Get current weather for a city",
	func(ctx context.Context, in WeatherIn) (string, error) {
		return fmt.Sprintf("%s: 22C, sunny", in.City), nil
	},
	tool.WithReadOnly(),
)

h, err := axle.Open(ctx, axle.Config{
	Model: axle.ModelConfig{Router: routerCfg},
	Tools: axle.ToolsConfig{
		Static: []runtime.Tool{weatherTool},
		Sources: []runtime.ToolSource{
			runtime.ToolSourceFunc(func(ctx context.Context, st runtime.ToolSourceState) ([]runtime.Tool, error) {
				if st.Step > 1 {
					return []runtime.Tool{publishReportTool}, nil
				}
				return nil, nil
			}),
		},
	},
},
	mcpclient.WithServers([]mcpclient.ServerConfig{
		{Name: "docs", URL: "http://127.0.0.1:8080/mcp"},
	}, mcpclient.ConnectOptions{BestEffort: true}),
)
if err != nil {
	return err
}
defer h.Close()
```

See [`examples/quickstart/main.go`](../examples/quickstart/main.go) for a complete runnable custom-tool example.
