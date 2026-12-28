# Tool Injection & Extensions

Built-in workspace tools, custom Go tools, and remote MCP tools all implement `runtime.Tool`, sharing one concurrency scheduler, permission pipeline, interceptor chain, and output truncator.

---

## 1. Built-In Workspace Tools

`axle.Open` registers 4 workspace tools by default (also composable directly via `tool.DefaultBuiltins(fs, exec)`):

| Tool | Execution | Purpose |
| :--- | :--- | :--- |
| `read` | Read-only (concurrent) | Read text files by line range or load images |
| `edit` | Write (serial) | Exact snippet replacement (supports multiple edits per call) |
| `write` | Write (serial) | Create or overwrite a file |
| `bash` | Execute (concurrent when pure read-only; serial barrier when mutating) | Run stateless shell commands inside `agsh` (each call starts fresh at workspace root; `&` background jobs persist as real OS processes managed via `jobs`/`wait`/`kill` and cleaned up on `Close()`; overflowing output spills lazily to a readable artifact file) |
| `ask_user` | Read-only (interactive) | Auto-registered when `axle.Config.QuestionPrompter` is non-nil (default in TUI) to clarify ambiguities or confirm plans |

> **Concurrency**: Axle partitions tool calls in a turn into contiguous **read-only waves** executed in parallel (default limit: 8, configurable via `WithMaxToolConcurrency`), separated by sequential mutating barrier calls. Tools declare static read-only status via `ToolSpec.ReadOnly` or per-call status via the optional `runtime.ReadOnlyClassifier` interface (implemented by `bash` via `agsh`). `bash` keeps a minimal standard tool description, annotating only hard planning constraints (`read-only`, `network disabled`) when restricted.

---

## 2. Custom Go Tools (`NewFuncTool` & `NewTypedTool`)

`tool.NewFuncTool` creates a strongly typed `runtime.Tool` returning text with automatic JSON Schema generation and input unmarshaling. Use `tool.NewTypedTool` when you need a full `runtime.ToolResult` (multimodal `Blocks`, file `Locations`, or `Meta`) while keeping the same typed schema and option ergonomics:

```go
type WeatherIn struct {
    City string `json:"city" jsonschema:"City name, e.g. Tokyo"`
    Unit string `json:"unit,omitempty" jsonschema:"celsius or fahrenheit"`
}

weatherTool := tool.NewFuncTool(
    "get_weather",
    "Get current weather for a city",
    func(ctx context.Context, in WeatherIn) (string, error) {
        // Read per-run RunID / SessionID / Meta without recreating the tool per turn:
        info, _ := runtime.RunInfoFromContext(ctx)
        _ = info
        return fmt.Sprintf("%s: 22C, sunny", in.City), nil
    },
    tool.FuncToolReadOnly(), // Enables concurrency and skips approval in supervised mode (ModeSupervised)
)

// Rich tool returning multimodal Blocks + file Locations + destructiveHint annotation:
deleteNote := tool.NewTypedTool(
    "delete_note",
    "Delete a note",
    func(ctx context.Context, in struct{ Path string `json:"path"` }) (runtime.ToolResult, error) {
        return runtime.ToolResult{
            Content:   "deleted " + in.Path,
            Locations: []runtime.Location{{Path: in.Path, Action: "write"}},
        }, nil
    },
    tool.FuncToolDestructive(), // Sets Meta["destructiveHint"]=true (prompts in ModeStandard, denied in sub-agents)
)

ag, _ := runtime.New(
    runtime.WithProvider(router),
    runtime.WithTools(weatherTool, deleteNote),
)
```

Available options: `tool.FuncToolReadOnly()`, `tool.FuncToolDestructive()`, `tool.FuncToolMeta(map[string]any)`. Implement `runtime.Tool` (`Spec()` + `Execute()`) directly only when you need custom raw JSON schemas.

---

## 3. Overriding Built-In Tools

Tool registration **deduplicates by `Name` — later registrations win**. Override any built-in by registering a tool with the same name:

```go
ag, _ := runtime.New(
    runtime.WithProvider(router),
    runtime.WithTools(tool.DefaultBuiltins(fs, exec)...),
    runtime.WithTools(myCustomReadTool), // Name "read" replaces the built-in read tool
)
```

---

## 4. Dynamic Tools (`ToolSource`) & MCP

### Step-Dynamic Tools

Implement `runtime.ToolSource` to vary exposed tools per `step` or request `meta`:

```go
type StageTools struct{}

func (StageTools) Tools(ctx context.Context, step int, meta map[string]any) ([]runtime.Tool, error) {
    if step == 1 {
        return []runtime.Tool{searchTool}, nil
    }
    return []runtime.Tool{searchTool, writeReportTool}, nil
}
```

### Remote & Local MCP Tools

`mcpclient.WithServers` attaches Streamable HTTP, SSE (with custom headers and OAuth2), and Stdio MCP servers directly to `axle.Open` with automatic cleanup on `h.Close()`, or call `mcpclient.Connect` directly with `runtime.New`:

> **Protocol scope**: Axle's MCP client intentionally supports **MCP Tools only** (`tools/list`, `tools/call`, tool annotations such as `readOnlyHint`/`destructiveHint`, `allow_tools`/`deny_tools` filtering, multimodal tool results including embedded resources/links returned by tool calls, progress notifications, and `tools/list_changed` refresh). Standalone **MCP Resources** (`resources/*`), **MCP Prompts** (`prompts/*`), and **MCP Sampling/Roots** are intentionally **not supported** — use Agent Skills (`SKILL.md`) for reusable prompt workflows and tools for data access.

```go
// With axle.Open (recommended):
h, err := axle.Open(ctx, axle.Config{Model: axle.ModelConfig{Router: routerCfg}},
    mcpclient.WithServers([]mcpclient.ServerConfig{
        {
            Name:    "docs",
            URL:     "http://127.0.0.1:8080/mcp",
            Headers: map[string]string{"X-Run-ID": runID},
        },
    }, mcpclient.ConnectOptions{BestEffort: true}),
)
defer h.Close()

// Or standalone with runtime.New:
mgr, err := mcpclient.Connect(ctx, "0.1.0", servers, mcpclient.ConnectOptions{BestEffort: true})
defer mgr.Close()

ag, _ := runtime.New(
    runtime.WithProvider(router),
    runtime.WithToolSources(mgr),
)
```

---

## 5. Interceptors, Permissions & Truncation

- **Interceptors**: `runtime.WithToolInterceptors(mw)` wraps execution like HTTP middleware for audit logging, timing, argument rewriting, or error wrapping.
- **Permissions & Approvals**: `runtime.WithPermissionPolicy(...)` returns `Allow`, `Deny`, or `Ask`; `Ask` delegates to `runtime.WithApprover(...)` (and fails closed if unset). See [Permissions, Approvals & Security Boundaries](./permissions.md).
- **Output Truncation**: `runtime.WithOutputTruncator(...)` caps oversized outputs before they hit the context window; `runtime.DefaultOutputTruncator` trims UTF-8 safely at 32KB while preserving head and tail.
