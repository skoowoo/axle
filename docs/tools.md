# 工具注入与扩展

在 Axle 中，**内置工作区工具、自定义 Go 工具、MCP 远端工具**都统一实现 `runtime.Tool` 接口，共享同一套并发调度、权限控制、拦截器与输出截断机制。

---

## 1. 内置工作区工具

`harness.Open` 默认启用 6 个内置工作区工具（也可通过 `tool.DefaultBuiltins(fs, exec)` 手动装配）：

| 工具 | 执行方式 | 说明 |
| :--- | :--- | :--- |
| `read` | 只读（可并发） | 按行范围读取文本文件，也支持读取图片 |
| `glob` | 只读（可并发） | 按路径模式查找/列出文件（替代 `ls` / `find`） |
| `grep` | 只读（可并发） | 正则搜索文件内容，支持 `context` 上下文行数（替代 `grep` / `rg`） |
| `edit` | 写入（串行） | 精确片段替换，支持单次调用对同一文件做多处修改 |
| `write` | 写入（串行） | 新建文件或整文件覆写 |
| `bash` | 执行（串行） | 运行构建、测试、git 等命令（传 `nil` 或设 `DisableBash: true` 可禁用） |
| `ask_user` | 只读（交互） | 当 `harness.Config.Prompter` 非空时自动注册（交互式 TUI 默认启用），用于澄清歧义或确认高风险方案 |

> 同一轮内如果模型发起的所有工具调用都是 `ReadOnly: true`，Axle 会自动**并发执行**（默认上限 8 并发）并按原顺序返回结果；只要包含任意非只读工具，则按顺序串行执行。

---

## 2. 注册自定义 Go 工具（推荐 `NewFuncTool`）

用泛型函数 `tool.NewFuncTool` 几行代码就能注册强类型工具，JSON Schema 生成与参数反序列化会自动完成：

```go
type WeatherIn struct {
    City string `json:"city" jsonschema:"City name, e.g. Tokyo"`
    Unit string `json:"unit,omitempty" jsonschema:"celsius or fahrenheit"`
}

weatherTool := tool.NewFuncTool(
    "get_weather",
    "Get current weather for a city",
    func(ctx context.Context, in WeatherIn) (string, error) {
        return fmt.Sprintf("%s: 22°C, sunny", in.City), nil
    },
    tool.FuncToolReadOnly(), // 标记为只读（允许并发，且在 safe 模式下免审批）
)

ag, _ := runtime.New(
    runtime.WithProvider(router),
    runtime.WithTools(weatherTool),
)
```

如果需要返回图片等多模态块或自定义 `Meta`，直接实现 `runtime.Tool` 接口（`Spec()` + `Execute()`）即可。

---

## 3. 覆盖内置工具（同名覆盖）

工具列表会**按 `Name` 自动去重，后注册的覆盖先注册的**。你可以轻松用同名工具替换任意内置工具（例如把 `read` 接到宿主的内存缓冲区或数据库）：

```go
ag, _ := runtime.New(
    runtime.WithProvider(router),
    runtime.WithTools(tool.DefaultBuiltins(fs, exec)...),
    runtime.WithTools(myCustomReadTool), // 同名 "read" 自动覆盖内置 read
)
```

---

## 4. 动态工具（`ToolSource`）与 MCP

### 按步动态决定可用工具

实现 `runtime.ToolSource` 可以根据当前步数 `step` 或业务元数据 `meta` 动态返回工具集：

```go
type StageTools struct{}

func (StageTools) Tools(ctx context.Context, step int, meta map[string]any) ([]runtime.Tool, error) {
    if step == 1 {
        return []runtime.Tool{searchTool}, nil
    }
    return []runtime.Tool{searchTool, writeReportTool}, nil
}
```

### 接入 MCP 工具

`mcpclient.Connect` 支持 Streamable HTTP、SSE（含自定义 Headers 与 OAuth2）及 Stdio 传输，直接通过 Go 代码接入，不读写工作区配置文件：

```go
mgr, err := mcpclient.Connect(ctx, "0.1.0", []mcpclient.ServerConfig{
    {
        Name:    "docs",
        URL:     "http://127.0.0.1:8080/mcp",
        Headers: map[string]string{"X-Run-ID": runID},
    },
}, mcpclient.ConnectOptions{BestEffort: true}) // 单点故障隔离，不阻断其余服务
defer mgr.Close()

ag, _ := runtime.New(
    runtime.WithProvider(router),
    runtime.WithToolSources(mgr),
    // 如需让模型直接读取 MCP Resources 或 Prompts，可按需追加：
    // runtime.WithTools(mgr.ResourceTools()...),
    // runtime.WithTools(mgr.PromptTools()...),
)
```

---

## 5. 拦截器、权限与输出截断

- **工具拦截器**：`runtime.WithToolInterceptors(mw)` 像 HTTP 中间件一样包裹工具执行，适合做审计日志、耗时统计、参数改写或错误包装。
- **权限与审批**：`runtime.WithPermissionPolicy(...)` 决定每次调用是放行（`Allow`）、拒绝（`Deny`）还是需要审批（`Ask`）；返回 `Ask` 时交由 `runtime.WithApprover(...)` 处理。默认策略 `runtime.DefaultPermissionPolicy` 会自动放行只读工具、对非只读工具要求审批；可通过 `permission.NewModePolicy(...)` 或声明式 `permission.NewRulePolicy(...)` 按需配置。
- **输出截断**：`runtime.WithOutputTruncator(...)` 限制超长工具输出，防止撑爆上下文；默认 `runtime.DefaultOutputTruncator` 按 32KB 保留首尾截断。
