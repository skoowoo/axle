# 嵌入 Axle

Axle 作为 Go SDK 嵌入业务应用。宿主通过 `harness.Open` 显式传入模型、工作区、工具、技能和会话存储，得到一个可运行的 `*runtime.Agent`。

CLI / TUI / ACP 是参考宿主：它们会读取 `~/.config/axle`，并扫描默认技能目录。嵌入 SDK 时，`harness.Open` 只使用 `Config` 里传入的值。需要完全从零装配时，可以直接调用底层 `runtime.New`。

相关专题见：[Prompt 管理](./prompts.md)、[工具扩展](./tools.md)、[会话与压缩](./sessions.md)、[多模型与协议](./providers.md)、[ACP 协议](./acp.md)。

---

## 1. 核心概念

| 概念 | 作用 |
| :--- | :--- |
| `harness.Config` | 宿主装配入口。模型、目录、工具、技能、权限、会话都从这里传入 |
| `harness.Harness` | `Open` 的返回值。持有 `Agent`、可选的 `Router` / `Store` / `MCP` |
| `*runtime.Agent` | 真正执行对话的对象。宿主调用 `Run`、`Steer`、`Resume` |
| `SessionID` | 一次连续对话的标识。同一 ID 会加载历史；留空则由运行时生成 |
| `EventSink` | 运行过程中的流式事件出口，用来对接前端、IM 或日志 |
| `runtime.New` | 底层装配 API。适合自定义压缩、拦截器，或完全不用 `harness.Open` |

嵌入时有三条边界：

1. **配置由宿主提供。** API Key、技能目录、MCP 地址都写在代码或宿主自己的配置里。
2. **`Open` 启动时不请求模型列表。** 上下文窗口来自内存中的预设元数据。
3. **用完调用 `rt.Close()`。** 它会释放 `Open` 打开的 MCP 连接。

---

## 2. 集成流程

一次完整嵌入按下面顺序进行：

```text
准备 Config
  → harness.Open
  → Agent.Run / RunTyped
  → 通过 Sink 消费事件
  → 需要时 Steer / Resume
  → rt.Close
```

具体步骤：

1. **选模型。** 生产环境填 `provider.RouterConfig`；测试或自定义协议注入 `Provider`。
2. **定工作区。** 设置 `Cwd`。需要额外可写或只读目录时，再填 `ExtraWritableDirs` / `ReadOnlyDirs`。
3. **挂能力。** 按需加入业务工具 `ExtraTools`、技能 `SkillSource`、MCP `MCPServers`。
4. **定权限和会话。** 选择 `PermissionMode`，需要落盘时设置 `SessionDir` 或 `SessionStore`。
5. **打开运行时。** `harness.Open` 返回 `*Harness`。
6. **跑一轮对话。** `rt.Agent.Run` 传入 `SessionID` 和用户内容块。
7. **收尾。** `defer rt.Close()`。

同一 `SessionID` 的后续 `Run` 会接着历史继续。会话若处于挂起状态，先 `Resume` 或 `CancelPending`，再开新一轮。

---

## 3. 最小示例

下面这段代码会创建 Agent、打印流式文本，并完成一轮对话：

```go
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/skoowoo/axle/harness"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
)

func main() {
	ctx := context.Background()
	rt, err := harness.Open(ctx, harness.Config{
		RouterConfig: provider.RouterConfig{
			DefaultModel: "deepseek/deepseek-flash",
			DeepSeek:     provider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
		},
		Cwd:            ".",
		PermissionMode: permission.ModeBypass,
		Sink: runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventTextDelta {
				fmt.Print(ev.Delta)
			}
		}),
	})
	if err != nil {
		panic(err)
	}
	defer rt.Close()

	_, err = rt.Agent.Run(ctx, runtime.RunInput{
		SessionID: "demo",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("用一句话介绍你自己")},
	})
	if err != nil {
		panic(err)
	}
}
```

未设置 `PermissionMode` 时，默认策略会放行只读工具，并对其余工具发起审批。未设置 `Approver` 时，审批默认拒绝。示例里使用 `bypass`，便于本地直接跑通。

需要用标准环境变量补齐空字段时，调用 `RouterConfig.WithEnv()`。它只读取进程环境变量。

---

## 4. 常见集成

### 4.1 业务 Agent：工具、技能、MCP、会话

业务宿主通常会同时接入自定义工具、内嵌技能、MCP 和本地会话：

```go
rt, err := harness.Open(ctx, harness.Config{
	RouterConfig: provider.RouterConfig{
		DefaultModel: "deepseek/deepseek-flash",
		DeepSeek:     provider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
	},
	Cwd:          cwd,
	SkillSource:    skill.NewFSSource(embeddedSkills, "skills"),
	ExtraTools:   hostTools,
	MCPServers:   mcpServers,
	MCPOptions:   mcpclient.ConnectOptions{BestEffort: true},
	SessionDir:   sessionDir,
	PermissionMode: permission.ModeSafe,
	Approver:     hostApprover,
	Instructions: instructions,
	Sink: runtime.EventSinkFunc(func(ev runtime.Event) {
		// 转发给前端、IM 或日志
	}),
	AgentOptions: []runtime.Option{
		runtime.WithMaxTotalTokens(100_000),
		runtime.WithDoomLoopLimit(3),
	},
})
if err != nil {
	return err
}
defer rt.Close()

_, err = rt.Agent.Run(ctx, runtime.RunInput{
	SessionID: sessionID,
	Blocks:    []runtime.ContentBlock{runtime.TextBlock(prompt)},
})
```

说明：

- `DisableBuiltins: true` 可关闭 6 个内置工作区工具；`DisableBash: true` 只关闭 `bash`。
- 技能来源可以是磁盘目录 `skill.NewDirSource`、嵌入文件系统 `skill.NewFSSource`、内存 `skill.NewStaticSource`，或宿主已筛选好的 `skill.NewPathSource`。
- `BestEffort: true` 时，单个 MCP 服务连不上仍会继续启动。之后可用 `rt.MCP.Statuses()` 查看状态。
- 需要让模型浏览 MCP 资源或提示词时，把 `rt.MCP.ResourceTools()` / `rt.MCP.PromptTools()` 放进 `ExtraTools`。
- `SessionDir` 使用本地 JSONL；`SessionStore` 可换成自定义存储。未设置这两项时，会话保存在内存中。

本地图片可用 `workspace.ImageFileBlocks` 转成内容块。宿主可设 `Root` 限制可读目录，并用 `SkipInvalid: true` 跳过无效文件。

### 4.2 接收运行事件

`Sink` 会收到整轮生命周期事件。宿主通常至少处理这几类：

| 事件 | 用途 |
| :--- | :--- |
| `EventTextDelta` / `EventThoughtDelta` | 流式文本与思考 |
| `EventToolStart` / `EventToolEnd` | 工具调用进度 |
| `EventCompactStart` / `EventCompactEnd` | 上下文压缩 |
| `EventSteer` | 运行中被改道或追加了追问 |
| `EventSuspended` | 审批或异步工具已挂起 |
| `EventRunEnd` | 本轮结束，含 `StopReason` 与用量 |

### 4.3 权限

| 模式 | 行为 |
| :--- | :--- |
| `permission.ModeSafe` | 只读工具与经 Shell AST 判定为纯只读的 `bash` 命令（如 `git log`/`git status`）直接放行，写入和有副作用的命令需要审批 |
| `permission.ModeReadOnly` | 只放行只读工具与纯只读 `bash` 命令，拒绝写入和有副作用的命令 |
| `permission.ModeBypass` | 全部放行 |

需要按工具名、命令、路径或 MCP 注解做细粒度控制时，使用 `permission.NewRulePolicy`。规则按顺序匹配，未命中时回退到传入的默认策略：

```go
pol, err := permission.NewRulePolicy(permission.NewModePolicy(permission.ModeSafe), cwd,
	permission.Rule{
		Action:       runtime.PermissionDeny,
		Reason:       "禁止强推",
		Tools:        []string{"bash"},
		CommandRegex: `git\s+push\s+.*(--force|-f)`,
	},
	permission.Rule{
		Action:          runtime.PermissionAllow,
		Tools:           []string{"bash"},
		CommandPrefixes: []string{"git status", "go test"},
	},
	permission.AllowTools("github__list_*"),
)
```

把 `pol` 赋给 `harness.Config.PermissionPolicy`。`CommandPrefixes` 基于 Shell AST 匹配：对 `Allow` 规则要求命令中每一段都命中允许前缀（或本身只读）且无写重定向、命令替换；对 `Deny`/`Ask` 规则只要 AST 中任意命令（含嵌套替换）命中即触发。同步审批实现 `Approver`；需要进程退出后稍后再批时，改用 `runtime.SuspendApprover()`。

---

## 5. 进阶用法

### 5.1 结构化输出

`runtime.RunTyped[T]` 会按 Go 结构体生成 JSON Schema，并把最终回复解码成 `T`。JSON 无法解析或自定义校验失败时，错误会回灌给模型重试，默认最多 2 次。

```go
type Decision struct {
	Action string `json:"action" jsonschema:"approve or reject"`
	Reason string `json:"reason"`
}

out, err := runtime.RunTyped[Decision](ctx, rt.Agent, runtime.RunInput{
	SessionID: sessionID,
	Blocks:    []runtime.ContentBlock{runtime.TextBlock("审核以下工单...")},
})
// out.Value 是 Decision
```

可用 `runtime.WithTypedValidator`、`runtime.WithTypedRetries`、`runtime.WithTypedName` 调整校验和重试。

### 5.2 子代理

`tool.NewSubAgentTool` 把一个独立 `*runtime.Agent` 包装成普通工具。每次调用都在隔离的临时会话中执行，主对话只收到最终结论。

```go
sub, err := runtime.New(
	runtime.WithProvider(cheapProvider),
	runtime.WithTools(readOnlyTools...),
	runtime.WithMaxSteps(12),
	runtime.WithInstructions("仅返回简洁要点。"),
)
researcher, err := tool.NewSubAgentTool(
	"researcher",
	"在独立子上下文中调研并仅返回精炼结论",
	sub,
	true, // readOnly：允许与其他只读工具并发
)
```

把 `researcher` 放进主 Agent 的 `ExtraTools` 即可。

### 5.3 运行中干预

当前会话正在 `Run` 时，宿主可以改道或排队追问：

```go
// 当前工具跑完后立刻注入新指令，并跳过同批次尚未启动的后续工具。
// 返回 false 表示该会话当前没有正在运行的任务。
if !rt.Agent.Steer(sessionID, runtime.TextBlock("先停下，改成只看 prod 日志")) {
	_, err = rt.Agent.Run(ctx, runtime.RunInput{
		SessionID: sessionID,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("先停下，改成只看 prod 日志")},
	})
}

// 等当前这轮结束后自动接着执行
rt.Agent.FollowUp(sessionID, runtime.TextBlock("顺便整理一份 Markdown 摘要"))
```

### 5.4 跨进程挂起与恢复

审批卡片、Webhook、Serverless 场景可以把一轮运行挂起，进程随后退出。恢复时带上原来的 `token`。

挂起有两种来源：

1. 人工审批：`Approver: runtime.SuspendApprover()`
2. 异步工具：在 `Tool.Execute` 中返回 `runtime.Suspend("waiting webhook", map[string]any{"jobId": id})`

```go
res, err := rt.Agent.Run(ctx, runtime.RunInput{SessionID: sid, Blocks: blocks})
if res != nil && res.StopReason == "suspended" && res.PendingAction != nil {
	token := res.PendingAction.Token // 发给审批卡片或回调方
}

approved := true
res, err = rt.Agent.Resume(ctx, runtime.ResumeInput{
	SessionID: sid,
	Token:     token,
	Approved:  &approved, // 异步工具挂起时改填 ToolResult
})
```

`Resume` 会校验 token，并从断点继续执行剩余步骤。挂起状态写在会话存储里，因此恢复方需要能读到同一份会话数据。

---

## 6. 配置一览

### 模型与工作区

| 字段 | 说明 |
| :--- | :--- |
| `Provider` / `RouterConfig` | 二选一。前者用于测试或自定义协议，后者用于配置各家 API Key |
| `Model` / `Reasoning` | 默认模型 ID，以及思考强度 |
| `Cwd` | 工作区根目录。启用内置工具且留空时，使用进程当前目录 |
| `ExtraWritableDirs` / `ReadOnlyDirs` | 额外可写目录、只读目录 |
| `FS` / `WrapFS` / `Exec` / `Env` | 自定义文件系统、包装层、命令执行器和子进程环境 |
| `DisableBuiltins` / `DisableBash` | 关闭全部内置工具，或只关闭 `bash` |

隐藏某个目录树时，用 `workspace.DenyDirs(fs, dirs...)` 包一层文件系统。

### 指令、技能与工具

| 字段 | 说明 |
| :--- | :--- |
| `Instructions` | 静态角色与业务指令，进入 System Prompt 前缀。详见 [Prompt 管理](./prompts.md) |
| `ProjectContext` / `DisableProjectContext` | 默认加载 `Cwd` 下的 `AGENTS.md` 或 `CLAUDE.md`；可关闭或改成从数据库、内存加载 |
| `SkillSource` | 按需加载的 Agent Skills。磁盘技能目录会自动设为只读 |
| `ExtraTools` | 自定义 Go 工具。推荐 `tool.NewFuncTool`，详见 [工具扩展](./tools.md) |
| `MCPServers` / `MCPOptions` | 通过代码接入 HTTP / SSE / Stdio / OAuth2 MCP |

### 会话、权限与扩展

| 字段 | 说明 |
| :--- | :--- |
| `SessionDir` / `SessionStore` | 本地 JSONL 目录，或自定义存储 |
| `PermissionMode` / `PermissionPolicy` / `Approver` | 权限模式、自定义策略、审批回调 |
| `Sink` | 流式事件出口 |
| `AgentOptions` | 透传底层 `runtime.Option`，例如 `WithContextSources`、`WithMaxSteps`、`WithCompactor`、`WithToolInterceptors` |

`Open` 默认启用三层长程压缩：上下文估算达 60% 时自动零成本折叠旧大体积工具输出（L1），达 80% 时用当前 Provider 生成通用 6 维度滚动 Checkpoint 并保留近期完整尾窗（L2），压缩后按需暴露只读工具 `recall_history`（L3）。需要自定义触发器、摘要模型或存储后端时，通过 `AgentOptions` 传入 `WithCompactTrigger` / `WithCompactor` 或自定义 `SessionStore`，详见 [会话架构与长程压缩](./sessions.md)。

---

## 7. 何时直接使用 `runtime.New`

`harness.Open` 覆盖大多数宿主装配。下面这些情况更适合直接调用 `runtime.New`：

- 不需要内置工作区工具、MCP 管理和默认压缩
- 要完全自定义 Prompt 组装、历史投影或 token 估算
- 在测试里注入假 Provider 和内存文件系统

一个最小底层装配如下：

```go
ag, err := runtime.New(
	runtime.WithProvider(provider),
	runtime.WithModel("deepseek/deepseek-flash"),
	runtime.WithCwd(cwd),
	runtime.WithTools(hostTools...),
	runtime.WithEventSinks(sink),
)
```

完整可运行示例见仓库中的 [`examples/custom_compactor`](../examples/custom_compactor/main.go)。
