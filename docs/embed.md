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

1. **选模型。** 生产环境填 `Router`（`provider.RouterConfig`），`Model` 留空会自动推导；测试或自定义协议注入 `Provider`。
2. **定工作区。** 填 `Cwd` 挂载指定目录；留空会自动创建一个隔离的临时工作区并在 `Close()` 时清理；设 `DisableWorkspace: true` 关闭全部内置工作区工具。
3. **挂能力。** 按需加入业务工具 `Tools`、技能 `Skills`、MCP `MCPServers`。
4. **定权限和会话。** 默认采用 `agsh` 沙箱 8/10 安全基线（工作区内读写自治，越界、敏感凭证与高危破坏命令拦截或审批）；也可显式指定 `PermissionMode` 或 `PermissionPolicy`。需要落盘时设置 `SessionDir` 或 `SessionStore`。
5. **打开运行时。** `harness.Open` 返回 `*Harness`。
6. **跑一轮对话。** 调用 `h.RunText` 或 `h.Run` 传入 `SessionID` 与内容。
7. **收尾。** `defer h.Close()`（释放 MCP、shell 及自动创建的临时工作区）。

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
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
)

func main() {
	ctx := context.Background()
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
		panic(err)
	}
	defer h.Close()

	_, err = h.RunText(ctx, "demo", "用一句话介绍你自己")
	if err != nil {
		panic(err)
	}
}
```

未设置 `Cwd` 时，`Open` 会自动创建一个隔离的临时工作区（`h.Cwd()` 可获取路径，`h.Close()` 自动清理），并启用默认 `agsh` 沙箱基线（工作区内读写自治，越界写、敏感凭证和破坏性命令受控）。需要显式控制全部写操作审批时，可设置 `PermissionMode: permission.ModeAsk`。

需要用标准环境变量补齐空字段时，调用 `RouterConfig.WithEnv()`。它只读取进程环境变量。

---

## 4. 常见集成

### 4.1 业务 Agent：工具、技能、MCP、会话

业务宿主通常会同时接入自定义工具、内嵌技能、MCP 和本地会话：

```go
h, err := harness.Open(ctx, harness.Config{
	Router: provider.RouterConfig{
		DefaultModel: "deepseek/deepseek-flash",
		DeepSeek:     provider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
	},
	Cwd:            cwd,
	Skills:         []runtime.SkillSource{skill.NewFSSource(embeddedSkills, "skills")},
	Tools:          hostTools,
	MCPServers:     mcpServers,
	MCPOptions:     mcpclient.ConnectOptions{BestEffort: true},
	SessionDir:     sessionDir,
	PermissionMode: permission.ModeAsk,
	Approver:       hostApprover,
	Instructions:   instructions,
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
defer h.Close()

_, err = h.RunText(ctx, sessionID, prompt)
```

说明：

- `DisableWorkspace: true` 可关闭工作区与 6 个内置工具；`Workspace: &harness.WorkspaceConfig{DisableBash: true}` 只关闭 `bash`。
- 技能来源可以是磁盘目录 `skill.NewDirSource`、嵌入文件系统 `skill.NewFSSource`、内存 `skill.NewStaticSource`，或宿主已筛选好的 `skill.NewPathSource`。
- `BestEffort: true` 时，单个 MCP 服务连不上仍会继续启动。之后可用 `h.MCP.Statuses()` 查看状态。
- 当已连接的 MCP Server 声明了 Resources 或 Prompts 能力时，`h.MCP` 会自动向模型暴露只读辅助工具（`mcp_list_resources` / `mcp_read_resource` / `mcp_list_prompts` / `mcp_get_prompt`）；如需关闭自动暴露，在 `MCPOptions` 中设置 `DisableAutoResourceTools` / `DisableAutoPromptTools`。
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

### 4.3 权限与审批

Axle 将权限拆成两步：**策略判定（`Allow` / `Deny` / `Ask`）**与**审批执行（`Approver`，仅 `Ask` 时触发，未配置则自动拒绝）**。

- 默认（`PermissionMode` 留空）：启用 8/10 `agsh` 自治安全基线（工作区内读写与常规命令放行，越界写与敏感凭证硬拒，破坏性与发布命令需审批）。
- 粗粒度模式：可显式设 `PermissionMode` 为 `permission.ModeReadOnly` / `permission.ModeAsk` / `permission.ModeBypass`（支持运行中 `h.SetPermissionMode(...)` 切换）。
- 自定义工具规则与审批：`Config.PermissionPolicy`（`runtime.PermissionPolicyFunc`）、`Config.Approver`（同步 `ApproverFunc` 或跨进程 `runtime.SuspendApprover()`）、`Config.Workspace.Shell`（`agsh.FileConfig`）。

完整用法、五种接入模式与速查表见 [权限、审批与安全边界](./permissions.md)。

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

子代理定位为**全自动、无审批、低害、隔离**的委派任务执行器，具备以下机制保障：
- **零审批 & 禁止交互**：不弹出审批、不暴露 `ask_user`、不触发 `Suspend`，`Ask` 策略一律 fail-closed 拒绝。
- **结构性禁止嵌套**：子代理永远无法再启动子代理（工具解析与执行双重限制）。
- **独立临时工作区**：每次调用自动创建独立临时目录并在结束后清理，可通过 `ReadOnlyPaths` 挂载只读目录/文件、通过 `CopyPaths` 复制目录/文件、通过 `Files` 注入内存文件（也可在运行期通过 `AddReadOnlyPaths` / `AddCopyPaths` / `AddFile` 追加）。
- **自动用量汇总与事件透传**：子代理 Token 用量自动计入父 Agent 的 `TotalUsage` 和 `MaxTotalTokens` 预算；子事件以 `runtime.EventSubAgent` 透传到父 Agent 的 `EventSink`。

推荐使用 `harness.NewSubAgentTool` 开箱构建：

```go
researcher, err := harness.NewSubAgentTool(harness.SubAgentConfig{
	Name:          "researcher",
	Description:   "在隔离临时工作区中调研代码与文档，仅返回精炼结论",
	Provider:      prov,
	Model:         "deepseek/deepseek-flash",
	ReadOnlyPaths: []string{"./docs", "./README.md"}, // 挂载只读目录或文件
	CopyPaths:     []string{"./testdata/sample.json"}, // 复制到临时工作区
	Files: map[string][]byte{
		"checklist.md": []byte("- 检查错误处理与边界条件\n"),
	},
	MaxSteps: 12,
})
// 也可动态追加目录或文件：
_ = researcher.AddReadOnlyPaths("./pkg/api")
_ = researcher.AddFile("notes.txt", []byte("仅关注公开接口"))
```

把 `researcher` 放进主 Agent 的 `harness.Config.Tools` 即可。如果需要手动组装底层 `*runtime.Agent`，也可以直接使用 `tool.NewSubAgentTool`（同样享受用量汇总、事件透传、禁止嵌套和零审批的内核级约束）。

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

在 Web 后台、IM 审批卡片（飞书/企微/Slack）、Serverless 或 Webhook 回调场景中，不能像 TUI 那样把 goroutine 原地阻塞等待数小时。Suspend/Resume 把当前工具批次的执行现场序列化写入持久化 `SessionStore`（如 `SessionDir` 或数据库）并立刻返回，进程随后可以退出或重启；之后任意新进程带上一次性 `Token` 调用 `Resume` 即可继续。

挂起有两种来源：

1. **异步人工审批（`SuspendKindApproval`）**：把 `Approver` 设为 `runtime.SuspendApprover()`，遇到 `PermissionAsk` 时立即挂起，用户点审批卡片后传 `Approved` 恢复；
2. **异步外部工具（`SuspendKindTool`）**：在 `Tool.Execute` 中返回 `runtime.Suspend("waiting webhook", map[string]any{"job_id": id})`，外部任务回调后传 `ToolResult` 恢复。

```go
// 进程 A：发起任务，遇到审批或异步工具时立刻挂起返回
hA, _ := harness.Open(ctx, harness.Config{
	SessionDir:     "/data/sessions",          // 必须使用持久化 SessionStore
	PermissionMode: permission.ModeAsk,
	Approver:       runtime.SuspendApprover(), // 审批场景：挂起而非阻塞
	Tools:          myTools,
})
res, err := hA.RunText(ctx, sid, "发布 v1.4.0 到生产环境")
_ = hA.Close() // 进程 A 可立即退出

if res != nil && res.StopReason == "suspended" && res.PendingAction != nil {
	token := res.PendingAction.Token // 发给审批卡片或存入 Webhook 关联表
}

// 进程 B（新实例/回调处理器）：用同一份 SessionDir 恢复执行
approved := true
res, err = hB.Agent.Resume(ctx, runtime.ResumeInput{
	SessionID: sid,
	Token:     token,
	Approved:  &approved, // 若是 SuspendKindTool 异步工具挂起，则改填 ToolResult
})
```

若外部审批超时或用户放弃，可调用 `hB.Agent.CancelPending(ctx, sid, "approval timed out")` 写入取消结果并解锁会话。

完整可离线运行的双场景示例见 [`examples/suspend_resume/main.go`](../examples/suspend_resume/main.go)（直接运行 `go run ./examples/suspend_resume`）。

---

## 6. 配置一览

### 模型与工作区

| 字段 | 说明 |
| :--- | :--- |
| `Provider` / `Router` | 二选一。前者用于测试或自定义协议，后者用于配置各家 API Key |
| `Model` / `Reasoning` | 默认模型 ID（留空时从 `Router` 自动推导），以及思考强度 |
| `Cwd` | 工作区根目录。留空且未禁用工作区时，自动创建隔离的临时工作区并在 `Close()` 清理 |
| `DisableWorkspace` | 关闭工作区目录、6 个内置工作区工具与 `agsh` 沙箱 |
| `Workspace` | 可选高级工作区配置（`ExtraWritableDirs` / `ReadOnlyDirs` / `DisableBash` / `FS` / `WrapFS` / `Exec` / `Shell` / `ProjectContext` / `DisableProjectContext`） |

隐藏某个目录树时，在 `Workspace.WrapFS` 里用 `workspace.DenyDirs(fs, dirs...)` 包一层文件系统。

### 指令、技能与工具

| 字段 | 说明 |
| :--- | :--- |
| `Instructions` | 静态角色与业务指令，进入 System Prompt 前缀。详见 [Prompt 管理](./prompts.md) |
| `Skills` | 按需加载的 Agent Skills（支持多个源）。磁盘技能目录会自动设为只读 |
| `Tools` | 自定义 Go 工具（同名覆盖内置工具）。推荐 `tool.NewFuncTool`，详见 [工具扩展](./tools.md) |
| `MCPServers` / `MCPOptions` | 通过代码接入 HTTP / SSE / Stdio / OAuth2 MCP |

### 会话、权限与扩展

| 字段 | 说明 |
| :--- | :--- |
| `SessionDir` / `SessionStore` | 本地 JSONL 目录，或自定义存储 |
| `PermissionMode` / `PermissionPolicy` / `Approver` | 权限模式、自定义策略、审批回调。详见 [权限、审批与安全边界](./permissions.md) |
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
