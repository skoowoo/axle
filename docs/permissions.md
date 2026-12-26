# 权限、审批与安全边界

Axle 的权限体系围绕一个极简的心智模型设计，只需区分两件事：

1. **权限判定（`PermissionPolicy` / `agsh`）**：判断本次工具调用是 **`Allow`（直接放行）**、**`Deny`（直接拒绝）**，还是 **`Ask`（需要审批）**。
2. **审批执行（`Approver`）**：**只有判定为 `Ask` 时才会触发 `Approver`**；如果未配置 `Approver`，所有 `Ask` 默认按**拒绝**处理（fail-closed，安全兜底）。

在职责边界上：
- **本地文件与 Shell 命令**：由 `agsh` 策略引擎（PathGuard + 命令 AST + 环境变量过滤 + OS 沙箱）作为单一真源，统一约束 `read`/`glob`/`grep`/`edit`/`write` 和 `bash`。
- **通用工具与自定义业务权限**：由 `permission.Mode` 或 `runtime.PermissionPolicyFunc` 控制。
- **审批交互方式**：由 `runtime.Approver` 决定（同步弹窗、跨进程异步挂起，或无人值守自动拒绝）。

优先级从高到低：

```text
Config.PermissionPolicy  >  Config.Workspace.Shell.FileConfig  >  Config.PermissionMode  >  默认 8/10 安全基线
```

---

## 1. 场景速查表

| 你想实现的效果 | 只配这一个地方 |
| :--- | :--- |
| 开箱安全干活，高危操作自动拒 | 什么都不配（默认 8/10 基线） |
| 只要只读 / 每次写都要问 / 全放行 | `Config.PermissionMode`（`ModeReadOnly` / `ModeAsk` / `ModeBypass`） |
| 终端弹窗确认 / 飞书审批卡片 | `Config.Approver`（`ApproverFunc` / `SuspendApprover()`） |
| 给自定义 Go 工具 / MCP 写业务权限 | `Config.PermissionPolicy`（`PermissionPolicyFunc`） |
| 精细管文件目录、Shell 命令、断网 | `Config.Workspace.Shell`（`agsh.FileConfig`） |
| 无人值守后台任务 / 子代理零审批 | 不传 `Approver`，或用 `permission.DenyOnAsk(pol)` |

---

## 2. `harness.Open` 的五种用法

### 2.1 默认零配置（覆盖 80% 场景）

不填 `PermissionMode`、`PermissionPolicy`、`Approver` 时，`harness.Open` 自动启用内置 8/10 自治安全基线（`workspace.DefaultAgshFileConfig()`）：

```go
h, err := harness.Open(ctx, harness.Config{
	Router: routerCfg,
	Cwd:    "/path/to/repo",
})
```

默认行为：
- **自动放行（`Allow`）**：工作区内的文件读写与编辑、常规构建/测试/脚本命令（`go test`、`python`、`node`、`curl` 等）与单文件 `rm`。
- **系统硬底线（`Deny`）**：工作区外写入、OS 沙箱越界、敏感凭证路径（`~/.ssh`、`~/.aws` 等）与敏感环境变量、`sudo`/`dd`/灾难性 `rm`、修改 `.git/hooks`/`.git/config`/`.axle/agsh.json`。
- **高风险确认（`Ask`）**：破坏性操作（`rm -rf`、`git reset --hard`、`git restore .`、`git clean -f`）与外部发布（`git push`、`npm publish`、`docker push`、`cargo publish`）。未配置 `Approver` 时自动拒绝。

### 2.2 粗粒度模式（`PermissionMode`）

只想按三态“一刀切”控制权限时，设置 `Config.PermissionMode`：

```go
h, err := harness.Open(ctx, harness.Config{
	Router:         routerCfg,
	Cwd:            "/path/to/repo",
	PermissionMode: permission.ModeReadOnly, // 或 ModeAsk / ModeBypass
})
```

| 模式 | 行为 |
| :--- | :--- |
| `permission.ModeReadOnly` | 只放行只读工具与经 Shell AST 判定为纯只读的 `bash` 命令；所有写入与有副作用的命令一律 `Deny` |
| `permission.ModeAsk` | 只读工具与纯只读 `bash` 自动放行；所有写入、非只读 `bash` 与非只读自定义工具均触发 `Ask` |
| `permission.ModeBypass` | 放行全部工具调用（开启 `agsh` 时仍保留其 PathGuard / `.git/hooks` 与 OS 沙箱边界） |

运行中需要动态切换模式（如 IDE / ACP 切换模式），直接调用：

```go
err := h.SetPermissionMode(permission.ModeReadOnly)
```

`SetPermissionMode` 会同步更新 Agent 的 `PermissionPolicy`、系统提示词模式说明与底层 `agsh` 引擎，保留所有 PathGuard 与硬拒绝规则。

### 2.3 配置审批回调（`Approver`）

只有策略判定为 `Ask` 时才会调用 `Approver`。三种常见形态：

#### A. 同步交互审批（终端 / 桌面客户端）

```go
Approver: runtime.ApproverFunc(func(ctx context.Context, call runtime.ToolCall, reason string) (bool, error) {
	fmt.Printf("允许执行 %s 吗？原因：%s [y/N]: ", call.Name, reason)
	if !askYesNo() {
		// 可选：返回 *runtime.UserRejectionError，把拒绝原因作为非致命错误反馈给模型，让其调整方案
		return false, &runtime.UserRejectionError{Reason: "不要修改生产配置"}
	}
	return true, nil
}),
```

#### B. 异步跨进程审批（Web 后台 / 飞书卡片 / Serverless）

不能在服务端卡住 goroutine 等用户几小时后点确认时，使用内置 `runtime.SuspendApprover()` + 持久化 `SessionDir`（或自定义 `SessionStore`）：

```go
// 进程 A：遇到 Ask 立刻存档返回，零协程占用
hA, _ := harness.Open(ctx, harness.Config{
	Router:         routerCfg,
	Cwd:            "/path/to/repo",
	SessionDir:     "/data/sessions",
	PermissionMode: permission.ModeAsk,
	Approver:       runtime.SuspendApprover(),
})
res, err := hA.RunText(ctx, sessionID, "发布 v1.4.0 到生产环境")
_ = hA.Close()

if res != nil && res.StopReason == "suspended" && res.PendingAction != nil {
	// 把 res.PendingAction.Token 发给审批卡片回调
}

// 进程 B（数小时后审批通过）：用同一份 SessionDir 恢复执行
approved := true
res, err = hB.Agent.Resume(ctx, runtime.ResumeInput{
	SessionID: sessionID,
	Token:     token,
	Approved:  &approved,
})
```

若审批超时或用户取消，调用 `hB.Agent.CancelPending(ctx, sessionID, "approval timed out")` 即可解锁会话。完整离线可运行示例见 [`examples/suspend_resume/main.go`](../examples/suspend_resume/main.go)（含 `SuspendKindApproval` 与异步 Webhook 工具 `SuspendKindTool` 两个场景）。

#### C. 无人值守后台任务（零审批）

不传 `Approver`（默认 fail-closed），或用 `permission.DenyOnAsk(pol)` 直接把所有 `Ask` 转为 `Deny`。

### 2.4 自定义工具与 MCP 的业务权限（`PermissionPolicy`）

需要对自定义 Go 工具或 MCP 工具按工具名、参数、MCP 注解（如 `destructiveHint`）或用户角色做细粒度控制时，用 `runtime.PermissionPolicyFunc` 包装基础策略并赋给 `Config.PermissionPolicy`：

```go
base := permission.NewModePolicy(permission.ModeAsk)

h, err := harness.Open(ctx, harness.Config{
	Router: routerCfg,
	Tools:  myTools,
	PermissionPolicy: runtime.PermissionPolicyFunc(func(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
		if strings.HasPrefix(call.Name, "github__list_") {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
		}
		if dest, _ := spec.Meta["destructiveHint"].(bool); dest {
			return runtime.PermissionDecision{
				Action: runtime.PermissionDeny,
				Reason: "禁止破坏性 MCP 操作",
			}, nil
		}
		return base.Evaluate(ctx, call, spec)
	}),
	Approver: myApprover,
})
```

> 若同时启用了 `agsh` 且只想覆写自定义工具的策略、保留工作区文件的 `agsh` 边界，可以先编译 `agsh.FileConfig` 并以 `permission.NewAgshPolicy(eng, cwd)` 作为 `base`。

### 2.5 精细控制文件目录、Shell 命令与网络（`Workspace.Shell`）

需要细粒度管理允许/禁止的目录、Shell 命令白名单/黑名单、环境变量脱敏或断网隔离时，在默认基线上微调 `agsh.FileConfig` 并通过 `Workspace.Shell` 注入：

```go
fc := workspace.DefaultAgshFileConfig()
fc.Sandbox.Network = "none"                            // 禁止外网访问（可选 "none" / "localhost" / "all"）
fc.Path.DenyRead = append(fc.Path.DenyRead, "secrets/") // 禁止读取 secrets 目录
fc.Command.Allow = append(fc.Command.Allow, "git push") // 允许 git push 免审批

h, err := harness.Open(ctx, harness.Config{
	Router: routerCfg,
	Cwd:    "/path/to/repo",
	Workspace: &harness.WorkspaceConfig{
		Shell: &workspace.AgshConfig{FileConfig: &fc},
	},
})
```

这份 `FileConfig` 会同时生效于内置文件工具（`read`/`glob`/`grep`/`edit`/`write`）与 `bash`，避免文件工具和 Shell 出现两套不一致的边界。

---

## 3. 同步审批 vs 跨进程挂起（Suspend / Resume）

两者底层共享同一套 `PermissionPolicy` 决策和 `runtime.Approver` 接口，区别只在等待方式：

| 维度 | 同步审批（如 TUI `tui.Bridge`） | 跨进程挂起（`runtime.SuspendApprover()`） |
| :--- | :--- | :--- |
| **等待方式** | `Run()` 阻塞在 `Approve()` 里等用户按键 | `Run()` 立刻落盘检查点并返回 `StopReason == "suspended"` |
| **进程重启** | 运行现场丢失 | 状态在 `SessionStore` 中，任意新进程凭 `Token` 可 `Resume` |
| **适用场景** | 本地 CLI / TUI、桌面交互客户端 | Web 后台、IM 审批卡片、Serverless、Webhook 回调 |
| **`bash` 审批时机** | 委托给 `agsh` 在变量展开后审批真实命令 | 在 `runtime` 层先预检挂起，批准后再交由 `agsh` 执行 |

---

## 4. 子代理的零审批安全模型

子代理（`harness.NewSubAgentTool`）定位为**全自动、低害、隔离的辅助执行器**，与主代理权限刻意区分：

- **结构性零审批**：所有 `Ask` 自动转为 `Deny`（`permission.DenyOnAsk` + `runtime` 内核拦截），自动剥离 `ask_user` 并禁止 `Suspend`。
- **结构性禁止嵌套**：子代理永远无法再启动子代理。
- **独立临时工作区**：默认使用 `workspace.SubAgentAgshFileConfig()`——写入仅限当次调用的临时目录（`DenyTempWrite: true`）、读取限制在临时目录与显式挂载的 `ReadOnlyPaths`（`RestrictReads: true`）、默认断网（`Network: "none"`），调用结束自动清理临时目录。

---

## 5. CLI 与 ACP 中的配置文件

使用 `axle` CLI / TUI / ACP 时，无需写代码即可通过 JSON 文件配置 `agsh` 安全策略，加载优先级为：

1. `--shell-config <path>`
2. `<cwd>/.axle/agsh.json`（项目级配置）
3. `~/.config/axle/agsh.json`（用户级配置）
4. 内置默认 8/10 安全基线（`workspace.DefaultAgshFileConfig()`）

详情见 [CLI 使用指南](./cli.md) 与 [`agsh` 文档](../agsh/README.md)。
