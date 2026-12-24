# 嵌入 Axle

大多数场景下，用 `runtime.Open` 一步创建可运行的 Agent 即可。你的应用显式传入模型、工作目录、工具、技能和会话存储，拿到一个开箱即用的 `*agent.Agent`。

CLI / TUI / ACP 只是参考宿主（会读取 `~/.config/axle` 并扫描默认技能目录），通过 `runtime.Open` 嵌入时不会做这些隐式读取。需要完全从零装配时，也可以直接调用底层 `agent.New`。

---

## `runtime.Config` 常用配置

### 模型与工作区
- `Provider` / `RouterConfig`：二选一。生产环境填 `provider.RouterConfig` 配置各家 API Key；测试或自定义协议直接注入 `Provider`。启动只查内存预设元数据，不发额外网络请求。需要用标准环境变量补齐空字段时，调用 `RouterConfig.WithEnv()`；它不会读取 `~/.config/axle`。
- `Model` / `Reasoning`：默认模型 ID（如 `"deepseek/deepseek-flash"`）和思考强度。
- `Cwd` / `ExtraAllowedDirs` / `ReadOnlyDirs`：工作区根目录，以及额外允许读写或只读的目录。
- `DisableBuiltins` / `DisableBash`：默认开启 6 个内置工作区工具（`read`/`glob`/`grep`/`edit`/`write`/`bash`）；纯业务 Agent 可按需关闭 `bash` 或关闭全部内置工具。
- `Env` / `WrapFS`：子进程环境变量与自定义文件系统包装（如路径拦截、审计）。隐藏某个目录树时用 `sandbox.DenyDirs(fs, dirs...)`。

### 指令、上下文与技能
- `Instructions`：静态角色与业务指令，直接放进 System Prompt 最前面并享受缓存（详见 [Prompt 管理](./prompts.md)）。
- `ProjectContext` / `DisableProjectContext`：默认自动加载 `Cwd` 下的 `AGENTS.md` 或 `CLAUDE.md`；可关闭或换成从数据库/内存加载。
- `SkillSource`：提供按需加载的 Agent Skills（支持磁盘目录 `skills.NewDirSource`、Go 嵌入文件系统 `skills.NewFSSource`、内存 `skills.NewStaticSource`，或宿主已筛选好的磁盘技能 `skills.NewPathSource`）。磁盘技能目录会自动设为只读；无需启用 `read` 工具也能通过内置的 `load_skill` 按需读取技能内容。

### 工具、MCP 与事件
- `ExtraTools`：自定义 Go 工具（推荐用泛型 `agent.NewFuncTool` 注册，详见 [工具扩展](./tools.md)）。
- `MCPServers` / `MCPOptions`：直接通过 Go 代码接入 MCP 服务（支持 HTTP / SSE / Stdio / OAuth2，不读写工作区配置文件）。设置 `BestEffort: true` 可在单个 MCP 服务连不上时继续启动。装配后可通过 `rt.MCP` 调用 `Statuses()` / `ListResources()` / `ListPrompts()`，如需让模型直接浏览资源或提示词模板，可把 `rt.MCP.ResourceTools()` / `rt.MCP.PromptTools()` 加入工具列表。
- `SessionDir` / `SessionStore`：会话持久化目录（本地 JSONL，支持跨进程文件锁和 `Repair()`）或自定义存储。都不填则仅在内存中运行、不落盘。
- `Permission` / `PermissionPolicy` / `Approver`：权限模式（`bypass` / `safe` / `readonly`）、自定义规则策略 `permission.NewRulePolicy(...)` 与审批回调（支持 `agent.SuspendApprover()` 转为异步审批）。
- `Sink`：接收运行全过程的流式输出与生命周期事件（`EventRunStart` / `EventStepStart` / `EventStepEnd` / `EventTextDelta` / `EventToolStart` / `EventToolEnd` / `EventCompactStart` / `EventSteer` / `EventSuspended` / `EventRunEnd` 等）。
- `AgentOptions`：透传任意底层 `agent.Option`（如 `WithContextProvider`、`WithMaxSteps`、`WithMaxTotalTokens`、`WithDoomLoopLimit`、`WithToolTimeout`、`WithCompactor`、`WithToolInterceptor` 等），不用放弃 `runtime.Open`。

> 用完记得调用 `defer rt.Close()`，释放打开的 MCP 连接。

---

## 最小示例

```go
rt, err := runtime.Open(ctx, runtime.Config{
	RouterConfig: provider.RouterConfig{
		DefaultModel: "deepseek/deepseek-flash",
		DeepSeek:     provider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
	},
	Cwd:          cwd,
	SkillSource:  skills.NewFSSource(embeddedSkills, "skills"),
	ExtraTools:   hostTools,
	MCPServers:   mcpServers,
	MCPOptions:   mcpclient.ConnectOptions{BestEffort: true},
	SessionDir:   sessionDir,
	Permission:   permission.ModeBypass,
	Instructions: instructions,
	Sink: agent.EventSinkFunc(func(ev agent.Event) {
		// 把流式事件转发给你的前端、IM 机器人或日志系统
	}),
	AgentOptions: []agent.Option{
		agent.WithMaxTotalTokens(100_000),
		agent.WithDoomLoopLimit(3),
	},
})
if err != nil {
	return err
}
defer rt.Close()

_, err = rt.Agent.Run(ctx, agent.RunInput{
	SessionID: sessionID,
	Blocks:    []agent.ContentBlock{agent.TextBlock(prompt)},
})
```

本地图片可用 `agent.ImageFileBlocks` 转成内容块：CLI 遇到坏图会报错，宿主也可以设 `SkipInvalid: true` 跳过无效文件，并用 `Root` 限制可读目录。

---

## 进阶能力

### 1. 结构化输出（`RunTyped[T]`）

根据 Go 结构体自动生成 JSON Schema，要求模型按结构返回；如果返回格式不对或自定义校验未通过，会自动把错误反馈给模型重试：

```go
type Decision struct {
	Action string `json:"action" jsonschema:"approve or reject"`
	Reason string `json:"reason"`
}

out, err := agent.RunTyped[Decision](ctx, rt.Agent, agent.RunInput{
	Blocks: []agent.ContentBlock{agent.TextBlock("审核以下工单...")},
})
// out.Value 即强类型的 Decision
```

### 2. 声明式权限规则（`permission.NewRulePolicy`）

按规则顺序匹配工具名、命令、路径或 MCP 注解，未命中时回退到默认策略：

```go
pol, _ := permission.NewRulePolicy(permission.New(permission.ModeSafe), cwd,
	permission.Rule{
		Decision:     agent.PermissionDeny,
		Reason:       "禁止强推",
		Tools:        []string{"bash"},
		CommandRegex: `git\s+push\s+.*(--force|-f)`,
	},
	permission.Rule{
		Decision:        agent.PermissionAllow,
		Tools:           []string{"bash"},
		CommandPrefixes: []string{"git status", "go test"},
	},
	permission.Rule{
		Decision:     agent.PermissionDeny,
		Reason:       "保护密钥目录",
		PathPrefixes: []string{filepath.Join(cwd, "secrets")},
	},
	permission.AllowTools("github__list_*"),
)
```

### 3. 子代理工具（`NewSubAgentTool`）

把一个独立的 `*agent.Agent` 包装成普通工具交给主 Agent 调用。每次调用都在隔离的临时会话里执行，只把最终结论返回给主 Agent，不污染主对话历史：

```go
sub, _ := agent.New(
	agent.WithProvider(cheapProvider),
	agent.WithTools(readOnlyTools...),
	agent.WithMaxSteps(12),
	agent.WithInstructions("仅返回简洁要点。"),
)
researcher, _ := agent.NewSubAgentTool(
	"researcher",
	"在独立子上下文中调研并仅返回精炼结论",
	sub,
	true, // readOnly: 允许与其他只读工具并发执行
)
```

### 4. 运行中实时干预（`Steer` / `FollowUp`）

```go
// 运行中插话改道：当前工具跑完后立刻注入新指令，并跳过同批次未启动的后续工具。
// 返回 false 表示该会话当前没有正在运行的任务，可直接开启新一轮 Run。
if !rt.Agent.Steer(sessionID, agent.TextBlock("先停下，改成只看 prod 日志")) {
	// 可直接调用 rt.Agent.Run(...)
}

// 排队追问：等当前这轮回复结束后自动接着执行
rt.Agent.FollowUp(sessionID, agent.TextBlock("顺便整理一份 Markdown 摘要"))
```

### 5. 跨进程异步挂起与恢复（`Suspend` / `Resume`）

适用于飞书/Slack 卡片审批、Webhook 异步任务或 Serverless 环境——挂起后进程可以直接退出，无需常驻 goroutine 死等：

```go
// 触发挂起的两种方式：
// 1. 人工审批挂起：配置 Approver: agent.SuspendApprover()
// 2. 异步工具挂起：在 Tool.Execute 中返回 agent.Suspend("waiting webhook", map[string]any{"jobId": id})
res, err := rt.Agent.Run(ctx, agent.RunInput{SessionID: sid, Blocks: blocks})
if res.StopReason == "suspended" && res.Suspended != nil {
	token := res.Suspended.Token // 发给前端 / 审批卡片 / Webhook 回调方
}

// 数小时后或另一进程收到回调时恢复（已完成工具不会重跑，Token 强校验防重放）：
approved := true
res, err = rt.Agent.Resume(ctx, agent.ResumeInput{
	SessionID: sid,
	Token:     token,
	Approved:  &approved, // 若为异步工具挂起，则改填 ToolResult: &agent.ToolResult{Content: "..."}
})
```
