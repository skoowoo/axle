# Tool Injection & Extensions

Built-in workspace tools, custom Go tools, and remote MCP tools all implement `runtime.Tool`, sharing one concurrency scheduler, permission pipeline, interceptor chain, and output truncator.

---

## 1. Built-In Workspace Tools

`harness.Open` registers 6 workspace tools by default (also composable directly via `tool.DefaultBuiltins(fs, exec)`):

| Tool | Execution | Purpose |
| :--- | :--- | :--- |
| `read` | Read-only (concurrent) | Read text files by line range or load images |
| `glob` | Read-only (concurrent) | Find files by glob pattern (replaces `ls` / `find`) |
| `grep` | Read-only (concurrent) | Regex search with `context` lines (replaces `grep` / `rg`) |
| `edit` | Write (serial) | Exact snippet replacement (supports multiple edits per call) |
| `write` | Write (serial) | Create or overwrite a file |
| `bash` | Execute (serial) | Run shell commands (disable by passing `nil` exec or setting `WorkspaceConfig.DisableBash: true`) |
| `ask_user` | Read-only (interactive) | Auto-registered when `harness.Config.QuestionPrompter` is non-nil (default in TUI) to clarify ambiguities or confirm plans |

> **Concurrency**: When every tool call in a turn has `ReadOnly: true`, Axle executes the batch concurrently (default limit: 8) and returns results in call order. If any call is non-read-only, the entire batch runs serially in order.

---

## 2. Custom Go Tools (`NewFuncTool`)

`tool.NewFuncTool` creates a strongly typed `runtime.Tool` with automatic JSON Schema generation and input unmarshaling:

```go
type WeatherIn struct {
    City string `json:"city" jsonschema:"City name, e.g. Tokyo"`
    Unit string `json:"unit,omitempty" jsonschema:"celsius or fahrenheit"`
}

weatherTool := tool.NewFuncTool(
    "get_weather",
    "Get current weather for a city",
    func(ctx context.Context, in WeatherIn) (string, error) {
        return fmt.Sprintf("%s: 22C, sunny", in.City), nil
    },
    tool.FuncToolReadOnly(), // Enables concurrency and skips approval in ask mode (ModeAsk)
)

ag, _ := runtime.New(
    runtime.WithProvider(router),
    runtime.WithTools(weatherTool),
)
```

Implement `runtime.Tool` (`Spec()` + `Execute()`) directly when you need multimodal outputs (such as images) or custom `Meta`.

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

`mcpclient.Connect` supports Streamable HTTP, SSE (with custom headers and OAuth2), and Stdio transports directly in Go:

```go
mgr, err := mcpclient.Connect(ctx, "0.1.0", []mcpclient.ServerConfig{
    {
        Name:    "docs",
        URL:     "http://127.0.0.1:8080/mcp",
        Headers: map[string]string{"X-Run-ID": runID},
    },
}, mcpclient.ConnectOptions{BestEffort: true}) // Isolate single-server failures
defer mgr.Close()

ag, _ := runtime.New(
    runtime.WithProvider(router),
    runtime.WithToolSources(mgr),
    // Optional: expose MCP resources or prompt templates as tools
    // runtime.WithTools(mgr.ResourceTools()...),
    // runtime.WithTools(mgr.PromptTools()...),
)
```

---

## 5. Interceptors, Permissions & Truncation

- **Interceptors**: `runtime.WithToolInterceptors(mw)` wraps execution like HTTP middleware for audit logging, timing, argument rewriting, or error wrapping.
- **Permissions & Approvals**: `runtime.WithPermissionPolicy(...)` returns `Allow`, `Deny`, or `Ask`; `Ask` delegates to `runtime.WithApprover(...)` (and fails closed if unset). See [Permissions, Approvals & Security Boundaries](./permissions.md).
- **Output Truncation**: `runtime.WithOutputTruncator(...)` caps oversized outputs before they hit the context window; `runtime.DefaultOutputTruncator` trims UTF-8 safely at 32KB while preserving head and tail.
