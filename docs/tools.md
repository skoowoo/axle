# 工具注入与扩展

在 Axle 中，**内置工具、自定义 Go 工具、MCP 远端工具**均统一实现 `agent.Tool` 接口，共享同一套并发调度、权限评估、拦截器与输出截断管线。

---

## 1. 内置工作区工具

通过 `tool.DefaultBuiltins(fs, exec)` 一键注入 6 个内置原语工具：

| 工具 | 分类 | 说明 |
| :--- | :--- | :--- |
| `read` | 只读（可并发） | 按行范围读取文件，产出结构化 `Locations` |
| `glob` | 只读（可并发） | 按模式查找/列出工作区文件（替代 `ls` / `find`） |
| `grep` | 只读（可并发） | 正则搜索工作区内容（替代 `grep` / `rg`） |
| `edit` | 写入（串行） | 精确唯一片段替换，支持单次调用批量 `edits` |
| `write` | 写入（串行） | 新建文件或整文件覆写 |
| `bash` | 执行（串行） | 运行构建、测试、git 等命令（可传 `nil` 禁用） |

> 同一轮内若所有工具调用均标记为 `ReadOnly: true`，核心循环会自动**并发执行**并按原顺序汇总结果；包含任一非只读工具时自动串行执行。

---

## 2. 注册自定义工具（推荐 `NewFuncTool`）

使用泛型助手 `agent.NewFuncTool` 只需几行代码即可注册强类型工具，JSON Schema 与参数反序列化自动完成：

```go
type WeatherIn struct {
    City string `json:"city" jsonschema:"City name, e.g. Tokyo"`
    Unit string `json:"unit,omitempty" jsonschema:"celsius or fahrenheit"`
}

weatherTool := agent.NewFuncTool(
    "get_weather",
    "Get current weather for a city",
    func(ctx context.Context, in WeatherIn) (string, error) {
        return fmt.Sprintf("%s: 22°C, sunny", in.City), nil
    },
    agent.FuncToolReadOnly(), // 标记为只读（允许并发 & safe 模式免审批）
)

ag, _ := agent.New(
    agent.WithProvider(router),
    agent.WithTools(weatherTool),
)
```

需要返回结构化 `Locations` 或自定义 `Meta` 时，直接实现 `agent.Tool` 接口（`Spec()` + `Execute()`）即可。

---

## 3. 覆盖内置工具（按名去重）

`WithTools` 与 `WithToolProvider` 解析出的工具会自动**按 `Name` 去重，后者覆盖前者**。你可以轻松用同名工具替换任意内置工具（例如把 `read` 接到宿主的内存缓冲区或编辑器）：

```go
ag, _ := agent.New(
    agent.WithProvider(router),
    agent.WithTools(tool.DefaultBuiltins(fs, exec)...),
    agent.WithTools(myEditorAwareReadTool), // 同名 "read" 自动覆盖内置 read
)
```

---

## 4. 动态工具（`ToolProvider`）与 MCP

### 按步动态控制工具可见性

实现 `agent.ToolProvider` 可根据当前 `step` 或 `meta` 动态返回本轮可用工具：

```go
type StageTools struct{}

func (StageTools) Tools(ctx context.Context, step int, meta map[string]any) ([]agent.Tool, error) {
    if step == 1 {
        return []agent.Tool{searchTool}, nil
    }
    return []agent.Tool{searchTool, writeReportTool}, nil
}
```

### 注入 MCP 工具（零磁盘污染）

`mcpclient.Connect` 支持 Streamable HTTP/SSE（含自定义 Headers）与 Stdio 两种传输，直接作为 `ToolProvider` 注入，不向工作区写入任何配置文件：

```go
mgr, err := mcpclient.Connect(ctx, "0.1.0", []mcpclient.ServerConfig{
    {
        Name:    "hylo",
        URL:     "http://127.0.0.1:8080/mcp",
        Headers: map[string]string{"X-Run-ID": runID},
    },
})
defer mgr.Close()

ag, _ := agent.New(
    agent.WithProvider(router),
    agent.WithToolProvider(mgr),
)
```

---

## 5. 拦截器、权限与截断

- **洋葱拦截器**：`agent.WithToolInterceptor(mw)` 可在任意工具执行前后做审计日志、耗时统计、参数改写或错误包装。
- **权限判定与审批**：`agent.WithPermissionPolicy(...)` 返回 `Allow` / `Deny` / `Ask`；返回 `Ask` 时交由 `agent.WithApprover(...)` 裁决（默认策略 `agent.DefaultPermissionPolicy` 自动放行 `ReadOnly` 工具）。
- **输出截断**：`agent.WithOutputTruncator(...)` 控制超长工具输出，默认 `agent.DefaultOutputTruncator`（32KB 首尾保留截断）也可直接包裹复用。
