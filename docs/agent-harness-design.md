# Axle Agent Harness 设计文档

> 状态：M1 MVP 已搭建（v1.0）  
> 正式命名：`axle`（独立子模块 `axle/`，`github.com/skoowoo/axle`）  
> 技术栈：Go（零反向依赖 Hylo）  
> 通信协议：ACP（Agent Client Protocol，JSON-RPC 2.0）

本文档定义一款新的 **Agent Harness** 的产品能力、系统架构、ACP 协议映射及在 Hylo 中的独立集成方案。目标是在 Hylo 中替代 `pi` 作为默认/推荐的本地 Agent 执行底座，同时以 **独立 CLI + Go SDK** 的形态对外提供给开发者集成与扩展。

---

## 1. 背景与目标

### 1.1 为什么替代 Pi

Hylo 现有 `internal/agent` 适配层支持 Claude Code、Codex、OpenCode、Cursor Agent、Copilot CLI、Pi、Agy 等多个外部 CLI。其中 Pi 是目前最贴合 Hylo 的轻量多模型 Harness（原生 `--mode rpc`、宿主预分配 `--session-id`、多模态图片、多 Provider、思考强度档位），但在 Hylo 深度集成中暴露出结构性摩擦：

| 痛点 | Hylo 现状 | 新 Harness 目标 |
| :--- | :--- | :--- |
| **分发与跨平台** | `internal/agent/installer/pi.go` 仅支持 macOS；依赖外部脚本/运行时，与 Hylo 单二进制 Go Server（macOS / Linux / Docker）割裂 | Go 单二进制，原生交叉编译全平台，毫秒级冷启动，零运行时依赖 |
| **MCP 注入污染磁盘** | `internal/agent/mcp_inject.go` 必须写 `<cwd>/.pi/mcp.json` 并加 `-a`，并发 Run 靠 `${HYLO_RUN_ID}` 绕过 | 通过 ACP `session/new` 的 `mcpServers` 或 CLI 参数纯内存注入，零磁盘污染 |
| **System Prompt 割裂** | `internal/agent/instructions.go` 传 `--system-prompt` 会覆盖内置工具纪律，需硬编码补回 `piToolGuidelines`；且只能重启进程刷新 | 区分 `append` 与 `replace`，保留工具/Skills 声明；ACP 会话内支持动态刷新 |
| **Headless 阻塞与噪音** | `internal/agent/pi_session.go` 需拦截 `extension_ui_request` 回复取消；`exec_chat.go` 需过滤新会话 stderr 噪音 | Headless/ACP 下无弹窗挂死，遵循显式权限策略；stdout 严格纯协议流，无预期噪音 |
| **无法复用与嵌入** | 每轮对话冷启动子进程（重扫 skills + 重连 MCP）；外部开发者难以嵌入 Go 应用 | 同时提供 **独立 CLI / ACP Server / Go SDK**；未来支持常驻进程复用 |

### 1.2 核心原则

遵循 **`Agent = Model + Minimal Harness + Open Protocols`**：

1. **轻量（Lightweight）**：极简内核、克制的内置工具集、低 Token 占用的基础 System Prompt（< 1K tokens）、零重型运行时依赖、快速冷启动。
2. **可集成（Integrable）**：通过标准 **ACP（JSON-RPC 2.0）** 与宿主（Hylo、IDE、其他 App）解耦通信；通过独立 Go Module 提供无 UI 依赖的 **SDK**。
3. **代码级可定制（Code-over-Config & IoC）**：内核只做极薄的状态机编排，所有策略、IO、存储、压缩、路由、权限等决策点均抽象为小而正交的 Go 接口；**开箱即用有默认实现，任意环节可由开发者通过代码直接替换或包裹（Decorate）**，不靠堆砌庞大配置文件解决问题。
4. **协议化扩展（Open Protocols）**：对外生态通过 **MCP + Agent Skills + ACP** 解耦，不绑定特定语言或厂商。

### 1.3 明确的非目标（Non-Goals）

为防止内核膨胀，以下能力**不属于**本 Harness：

- 多 Agent 编排 / Swarm 调度（由上层框架或宿主负责）
- 知识库、长期记忆、定时触发器、聊天渠道接入（属于 Hylo Server）
- 绑定特定前端/桌面框架的专有 UI 卡片协议
- 绑定单一 LLM 厂商的私有工作流

---

## 2. 模块定位与仓库布局

为了兼顾**在 Hylo 中联动开发便捷**与**独立安装/独立作为 SDK 分发**，采用 **Hylo 仓库内的独立 Go Submodule** 形态：

```text
hylo/
├── go.mod                          # Hylo 主模块 (github.com/hardhacker/hylo)
├── go.work                         # 本地多模块开发工作区（可选，不强绑 CI）
├── cmd/hylo/                       # Hylo 主二进制
├── internal/agent/                 # Hylo 侧的 Agent 适配层与 Installer
└── axle/                           # 独立子模块
    ├── go.mod                      # 独立模块 (github.com/skoowoo/axle)
    ├── cmd/axle/main.go            # CLI / TUI / ACP Server 入口
    ├── runtime/                    # 公开 Go SDK：Agent、Loop、Options、Events
    ├── harness/                    # 宿主装配：Open、Config、默认工具与 MCP
    ├── provider/                   # Provider 接口 + 内置实现（Anthropic/OpenAI/Gemini/Compat）
    ├── tool/                       # Tool 接口 + 内置工具
    ├── session/                    # Append-Only JSONL SessionStore
    ├── compact/                    # 默认 CompactTrigger / Compactor
    ├── permission/                 # 默认 PermissionPolicy
    ├── env/                        # FS / Exec (agsh)
    ├── mcpclient/                  # MCP Client（复用 modelcontextprotocol/go-sdk）
    ├── skills/                     # Agent Skills 懒加载发现器
    ├── acp/                        # ACP (JSON-RPC 2.0) 协议层
    ├── cli/                        # CLI 装配与 Headless
    └── tui/                        # 终端交互界面（与核心完全解耦）
```

### 独立性约束

- **零反向依赖**：`axle/` 严禁 `import` Hylo 主模块的任何包（包括 `internal/*`），确保随时可以独立打包或拆分为独立仓库。
- **独立安装与版本**：通过独立的 Release 构建产物分发二进制，Hylo 主程序通过 `internal/agent/installer` 按需下载、安装和升级，不强制打包进 `hylo` 主二进制。
- **外部开发者消费方式**：
  - CLI：`brew install ...` / `curl | sh` / `go install github.com/skoowoo/axle/cmd/axle@latest`
  - SDK：`go get github.com/skoowoo/axle`

---

## 3. 产品能力全景

### 3.1 多形态运行模式（Surfaces）

| 模式 | 命令形态（示例） | 定位与场景 |
| :--- | :--- | :--- |
| **Interactive CLI (TUI)** | `axle` | 开发者终端交互使用：流式文本/思考折叠、工具执行视图、`/model`、`/reasoning`、`/resume`、`/new`、`/compact` |
| **Headless One-shot** | `axle -p "..." [--format json\|text]` | 脚本、CI/CD、管道单次执行；支持 stdin 传入 prompt |
| **ACP Server** | `axle acp` | 面向 Hylo、Zed 等支持 ACP 的客户端，通过 `stdio` 进行 JSON-RPC 2.0 双向通信 |
| **Embedded Go SDK** | `runtime.New(opts...)` | 开发者在 Go 程序内直接嵌入核心循环，自定义 Provider/Tool/SessionStore/Hooks |

### 3.2 模型与多模态层（Model & Provider）

- **统一寻址**：采用 `provider/model` 标识（如 `anthropic/claude-sonnet-4-5`、`openai/gpt-5`、`google/gemini-2.5-pro`、`openai-compat/<model>`）。
- **内置 Provider**：
  - Anthropic Messages API（原生支持 Prompt Caching、Extended Thinking）
  - OpenAI Responses / Chat Completions API（含 Reasoning Effort、OpenAI-Compatible 本地/中转端点如 Ollama / OpenRouter）
  - Google Gemini API（含 Thinking Budget / Level）
- **统一推理强度抽象**：提供 `default / off / minimal / low / medium / high / xhigh / max` 档位，由各 Provider Adapter 映射并安全降级。
- **原生多模态输入**：统一通过内容块（`text`、`image`）传入，支持本地文件路径或 Base64（内置大小、MIME 与路径安全校验）。
- **机器可读的模型发现**：`axle models --json` 输出结构化模型与能力清单（是否支持 vision、reasoning、context window 大小），替代脆弱的表格文本解析。
- **精细用量统计**：每轮上报 `inputTokens`、`outputTokens`、`cacheReadTokens`、`cacheWriteTokens`、`ttftMs`、`durationMs`。

### 3.3 极简内置工具与安全边界（Tools & Policy）

- **内置工具**：
  - `read`：按行范围读取文件（支持文本与图片嗅探），避免一次性撑爆上下文。
  - `glob` / `grep`：只读检索，避免为找文件频繁起 bash。
  - `edit`：基于精确片段替换的局部编辑，支持单次调用批量 edits。
  - `write`：新建文件或整文件覆写。
  - `bash`：受控 Shell 执行（支持超时、输出截断、可取消、进程组清理）。
- **工作区边界**：
  - 严格绑定会话 `cwd`，支持 `--add-dir`（及 ACP 参数）显式授权额外目录。
- **结构化工具元数据**：
  - 工具执行事件附带标准化的 `locations` / 文件路径与动作类型（`read` / `write`），让 Hylo 的 `NoteAccessTracker` 等宿主审计机制无需靠正则猜 Shell 命令。
- **权限策略（PermissionPolicy）**：
  - 规则分级：`allow` / `ask` / `deny`（按工具名、路径前缀、Shell AST 命令分类与规则匹配）；`safe` 与 `readonly` 均自动放行经 Shell AST 判定为纯只读的命令（如 `git log`/`git status`）。
  - 审批路由：Interactive（TUI）、Headless 与 ACP 统一由 `axle` 专属 `agsh` 声明式防护配置（`--shell-config` → `<cwd>/.axle/agsh.json` → `~/.config/axle/agsh.json`，未配置时使用内置统一通用 Agent 安全基线）管辖文件工具与 `bash`；工作区内常规读写与工具自动放行，系统级红线（越界写、提权、敏感密钥、`.git/hooks`/`.git/config`/`.axle/agsh.json`）硬拦截，高影响黄线（`rm -rf`、`git push`、`git reset --hard` 等）在 TUI 弹确认卡、ACP 发 `session/request_permission`、Headless 自动 fail-closed，**永不挂死**。

### 3.4 会话与上下文引擎（Session & Context）

- **宿主友好的会话标识**：
  - 支持宿主预分配 UUID（存在则加载，不存在则创建，无警告噪音），也支持由 Harness 生成返回。
  - 支持 `--no-session` 无状态执行。
- **线性 Append-Only JSONL + Blob 外置 + 自愈索引**：
  - 每条记录带唯一 `id` 与单调 `seq`，保持纯线性不可变日志；大体积工具输出（>16 KiB）与图片自动外置到内容寻址 `blobs/<sha256>`，读取时仅水合活跃窗口，`index.json` 损坏时自动重建。
  - **无损回滚与独立分叉**：`Rewind` 通过追加 `RecordRewind` 游标回退有效时间线（不删改原日志）；`Fork` 拷贝有效历史前缀派生独立新会话（含 `ForkedFrom` 血缘并零拷贝共享 Blob）。
- **三层上下文压缩（L1 + L2 + L3）**：
  - **L1 零成本折叠（60%）**：估算用量达 60% 窗口时追加 `RecordPrune`，将保护尾窗外的大体积旧工具输出折叠为带 `record_id` 的占位提示，不调 LLM。
  - **L2 滚动 Checkpoint + 尾窗保留（80% / 手动 `/compact` / 溢出兜底）**：按 `RoleUser` 边界保留约 1/6 窗口的近期完整尾窗，用通用 6 维度结构增量更新滚动 Checkpoint。
  - **L3 按需历史回溯（`recall_history`）**：仅在发生过 L1/L2 压缩后动态注入只读工具 `recall_history`，支持时间线索引、关键词检索与按 `record_id` 读取完整记录（透明水合外置 Blob）。
  - **代码可替换**：`CompactTrigger` 决定何时压缩，`Compactor` 决定如何压缩；详见 [会话架构与长程压缩](./sessions.md)。
- **一等公民 System Prompt 管理**：
  - 清晰分层：`Base Prompt（极简工具纪律）` + `Skills 索引` + `Project Context（可选 AGENTS.md）` + `Host Instructions（append 或 replace）`。
  - ACP 会话内支持在**不重启进程**的前提下按轮更新 Host Instructions（满足 Hylo 每轮动态拼装 sections 的需求）。

### 3.5 开放扩展体系（Extensibility）

1. **MCP（Model Context Protocol）**：
   - 支持 Streamable HTTP / SSE 与 Stdio MCP Server，复用官方 `github.com/modelcontextprotocol/go-sdk`。
   - 支持通过 **ACP `session/new` 参数**、**CLI `--mcp-config`** 或 **配置文件**注入，支持自定义 HTTP Headers（如 `X-Hylo-Run`）。
   - 支持按需工具发现/过滤，避免大量 MCP 工具定义耗尽上下文。
2. **Agent Skills（开放规范）**：
   - 启动/建会话时扫描目录（兼容 `.agents/skills`、`.claude/skills` 及显式传入的 `skillsDirs`）。
   - 懒加载：仅将每个 Skill 的 `name` 与 `description` 注入上下文；命中任务时由模型按需用 `read` 读取 `SKILL.md` 及配套资源。
3. **Lifecycle Interceptor**：
   - 核心拦截点：`ModelInterceptor`、`ToolInterceptor`；后续可扩展 `BeforeCompact`、`OnRunEnd`。
   - SDK 层直接注册 Go 函数；CLI/配置文件层的声明式外部命令 Hook 放到后续版本。

---

## 4. 系统架构与核心抽象

### 4.1 分层架构

```mermaid
flowchart TB
    subgraph Surface["Surface 层（多形态入口）"]
        TUI["Interactive TUI"]
        CLI["Headless CLI"]
        ACPServer["ACP Server (stdio JSON-RPC 2.0)"]
        SDK["Go SDK API"]
    end

    subgraph Protocol["Protocol 层（统一事件契约）"]
        EventBus["Typed Event Stream<br/>(status / text / thought / tool / usage / error)"]
        ACPCodec["ACP Mapper & JSON-RPC Codec"]
    end

    subgraph Core["Core Runtime 层（零 UI / CLI 依赖）"]
        Loop["Agent Loop<br/>(Run / Step / Tool Dispatch / Retry / Cancel)"]
        CtxMgr["PromptComposer & Compactor"]
        SessMgr["SessionStore"]
        Pipeline["Policy & Hooks Pipeline"]
    end

    subgraph Adapters["Adapters 层（可插拔能力）"]
        LLM["Provider Registry<br/>(Anthropic / OpenAI / Gemini / Compat)"]
        BuiltinTools["Built-in Tools<br/>(read / edit / write / bash)"]
        MCPMgr["MCP Client Manager"]
        SkillLoader["Agent Skills Loader"]
        Store["Session Store (JSONL / Custom)"]
    end

    TUI & CLI --> EventBus
    ACPServer --> ACPCodec --> EventBus
    SDK --> Core
    EventBus <--> Core
    Loop --> CtxMgr & SessMgr & Pipeline
    Core --> LLM & BuiltinTools & MCPMgr & SkillLoader & Store
```

### 4.2 执行循环与扩展点挂接视图

Core Runtime 本身是一个极薄、不可变的编排内核，**不包含任何具体策略逻辑**；它在一次 Run 的生命周期中按确定顺序调用各可替换接口：

```mermaid
flowchart LR
    In["用户输入"] --> Sess["SessionStore<br/>(读取会话历史)"]
    Sess --> Trig{"CompactTrigger<br/>(何时压缩?)"}
    Trig -- "需要" --> Comp["Compactor<br/>(如何压缩)"]
    Comp --> Proj
    Trig -- "跳过" --> Proj["PromptComposer +<br/>HistoryView"]
    Proj --> MM["ModelInterceptor →<br/>Provider + RetryPolicy"]
    MM --> Stop{"StopCondition"}
    Stop -- "结束" --> Out["EventSink / ACP"]
    Stop -- "有 ToolCall" --> Perm["PermissionPolicy →<br/>Approver"]
    Perm --> TExec["ToolInterceptor →<br/>Tool (FS/Exec/MCP)"]
    TExec --> Sess
```

---

## 5. 全链路可定制与扩展点设计（Code-over-Config）

本节梳理整个 Harness 中**所有可由开发者通过 Go 代码注入替换的扩展点**。

### 5.1 防止“接口地狱”的 5 条铁律

高可定制性最大的风险是过度抽象。所有扩展点设计严格遵守以下约束：

1. **小接口 + 函数适配器优先**：尽量采用 1~2 个方法的接口，并提供 `Func` 适配器（如 `CompactTriggerFunc`），支持一行闭包注入。
2. **组合与装饰（Decorator / Interceptor）**：开发者既可以**完全替换**某个组件，也可以**包裹默认实现**在其前后插入自定义逻辑（例如在默认 `Compactor` 前过滤掉某些敏感消息）。
3. **零配置开箱即用（Batteries Included）**：`runtime.New(runtime.WithProvider(p))` 即可运行，其余所有扩展点自动装配轻量默认实现。
4. **策略与机制分离**：例如把“什么时候压缩（CompactTrigger）”和“怎么压缩（Compactor）”拆开，把“权限判定（PermissionPolicy）”和“人工审批交互（Approver）”拆开，避免改一个小逻辑被迫重写整块代码。
5. **强类型上下文 + `Meta` 透传**：所有接口均接收 `context.Context` 与不可变状态快照，同时提供 `Meta map[string]any` 让宿主在不同扩展点之间传递私有状态（例如把 Hylo 的 `RunID` 透传给 MCP、Tool 和 Observer）。

---

### 5.2 9 大域、22 个正交扩展点全景

#### 域 1：模型与推理（Model & Inference）

| # | 扩展点接口 | 职责 | 默认实现 | 代码级定制示例 |
| :--- | :--- | :--- | :--- | :--- |
| 1 | `Provider` / `ModelRouter` | 底层模型流式调用与模型解析/路由 | 内置 Anthropic / OpenAI / Gemini / Compat | 按上下文长度或任务类型动态路由模型；主备 Fallback；确定性 Mock Provider 做单测 |
| 2 | `RetryPolicy` | 错误分类与重试/降级决策 | 针对 429/5xx/网络抖动的指数退避 | 遇到上下文超限时触发一次强制压缩再重试；遇到配额耗尽自动切备用 Provider |
| 3 | `ModelInterceptor` | `Provider.Stream` 洋葱拦截器 | 空链（直通） | 注入厂商特定 Prompt Cache 断点；请求前脱敏；流式响应内容审查或自定义限流 |

#### 域 2：上下文与提示词组装（Context & Prompt Assembly）

| # | 扩展点接口 | 职责 | 默认实现 | 代码级定制示例 |
| :--- | :--- | :--- | :--- | :--- |
| 4 | `PromptComposer` | 组装每轮的 System Prompt 块 | `Base + Skills 索引 + Project Context + Host Instructions` | 完全接管多段动态拼装（如 Hylo 的 sections 体系）；按角色/时间动态注入状态 |
| 5 | `HistoryView` | 将不可变 Session 历史投影为发给 LLM 的 `[]Message` | 解析 `RecordRewind`、应用最近 `RecordCompact` + `KeepFrom` 尾窗与 L1 `RecordPrune` 折叠 | 隐藏 N 轮以前的 `thinking` 块；自定义工具输出折叠策略；兼容特定厂商的消息格式要求 |
| 6 | `TokenEstimator` | 估算当前上下文 Token 占用 | 上轮实际 `usage` + 新增字符快速估算 | 接入 `tiktoken` 或调用厂商 `count_tokens` API 做精确预算控制 |

#### 域 3：上下文压缩（Compact — 触发与执行解耦）

| # | 扩展点接口 | 职责 | 默认实现 | 代码级定制示例 |
| :--- | :--- | :--- | :--- | :--- |
| 7 | `CompactTrigger` | **何时压缩**：返回是否触发及触发原因 | 超过模型上下文窗口 80% 时触发 | 按固定步数触发；仅在 Run 结束空闲时压缩；按工具输出总字节数触发；或在模型报 overflow 时被动触发 |
| 8 | `Compactor` | **如何压缩**：输入历史片段，产出新状态/摘要节点 | 调用当前模型按通用 6 维度结构生成滚动 Checkpoint（增量合并旧摘要与保留尾窗） | 使用更便宜的小模型做摘要；纯代码裁剪旧工具输出；按领域规则自定义 Checkpoint 模板 |

#### 域 4：工具系统与执行环境（Tools & Runtime Environment）

| # | 扩展点接口 | 职责 | 默认实现 | 代码级定制示例 |
| :--- | :--- | :--- | :--- | :--- |
| 9 | `Tool` / `ToolProvider` | 工具定义与按轮动态可见性 | 内置 `read` / `glob` / `grep` / `edit` / `write` / `bash` + MCP 工具 | 按当前任务阶段/Skill 动态隐藏或暴露工具；直接注入纯内存 Go 业务工具 |
| 10 | `ToolInterceptor` | 并发/串行调度、超时、Panic 恢复、执行前后钩子 | 只读工具并发、写工具串行 + 默认超时 | 强制全串行执行；接入分布式追踪；统一记录工具耗时与错误率 |
| 11 | `OutputTruncator` | 超长工具输出的处理策略 | 按字节/行数截断并保留首尾 | 将超长输出落盘到临时文件并仅向模型返回文件路径与行数预览；或用小模型即时总结 |
| 12 | `FS` / `Exec` | 内置工具依赖的底层 OS 抽象 | 本地 `os` + `os/exec`（含进程组清理） | 将同一个 Agent 无缝运行在：**内存虚拟 FS（单元测试）、Docker/微虚拟机沙箱、远程 SSH 主机、或纯只读模式** |

#### 域 5：安全、权限与人机协同（Safety & HITL）

| # | 扩展点接口 | 职责 | 默认实现 | 代码级定制示例 |
| :--- | :--- | :--- | :--- | :--- |
| 13 | `PermissionPolicy` | 判定某次工具调用是 `Allow` / `Deny` / `Ask` | 工作区 `cwd` + `addDir` 边界检查 | 解析 bash AST 拦截危险命令；按用户角色/环境动态鉴权；接入 OPA 或自定义白名单 |
| 14 | `Approver` | 当策略返回 `Ask` 时的交互裁决方式 | Interactive 走 TUI；ACP 走 `request_permission`；Headless 按模式直返 | 接入微信/Slack/Web UI 审批卡片；自动化测试中按规则自动放行或拒绝 |

#### 域 6：循环控制与中途干预（Loop Control & Steering）

| # | 扩展点接口 | 职责 | 默认实现 | 代码级定制示例 |
| :--- | :--- | :--- | :--- | :--- |
| 15 | `StopCondition` | 控制单次 Run 最大步数、费用、时长与异常中止 | 最大步数限制 + 上下文取消 | 单次任务硬性成本上限（如 $0.50）；检测连续 N 次相同工具报错后自动中止或注入纠偏提示 |
| 16 | `SteerPolicy` | 运行中收到用户新输入（Steer / Follow-up）的处理时机 | 当前工具执行完毕后立即注入上下文 | 排队等当前完整 Run 结束后再消费；或根据消息优先级决定是否中断正在跑的慢工具 |

#### 域 7：会话与状态持久化（Session & State）

| # | 扩展点接口 | 职责 | 默认实现 | 代码级定制示例 |
| :--- | :--- | :--- | :--- | :--- |
| 17 | `SessionStore` | 线性会话记录的读写、外置 Blob（`BlobReader`）与分叉（`SessionForker`） | 本地 Append-Only JSONL + `blobs/` + 自愈 `index.json` | 替换为 SQLite（如直接复用宿主库）、Postgres、Redis、S3 或纯内存 Store |
| 18 | `SessionCodec` | 会话记录的编码/解码与加密 | 明文 JSONL | 静态加密（AES-GCM）敏感会话；压缩存储；兼容外部系统日志格式 |

#### 域 8：外部能力、发现与凭据（Skills, MCP & Auth）

| # | 扩展点接口 | 职责 | 默认实现 | 代码级定制示例 |
| :--- | :--- | :--- | :--- | :--- |
| 19 | `SkillSource` | Agent Skills 的发现与内容读取 | 扫描本地目录（`.agents/skills` 等） | 从 Go `embed.FS`、数据库、Git 仓库或远程 Registry 动态加载 Skills |
| 20 | `MCPConnector` / `MCPToolFilter` | MCP 传输连接、鉴权 Header 与工具治理 | Streamable HTTP/SSE + Stdio 客户端 | **In-Process MCP 直连**（零网络开销）；按会话动态注入 Header；按命名空间过滤/重命名工具 |
| 21 | `CredentialProvider` | API Key / OAuth Token 获取与刷新 | 环境变量 + 本地配置文件 | 接入系统 Keychain、云 KMS、动态 OAuth 刷新，或由宿主按租户实时透传 |

#### 域 9：可观测性与协议传输（Observability & Transport）

| # | 扩展点接口 | 职责 | 默认实现 | 代码级定制示例 |
| :--- | :--- | :--- | :--- | :--- |
| 22 | `EventSink` / `Transport` | 结构化事件消费与跨进程传输协议 | Go Channel + ACP over stdio | 接入 OpenTelemetry / Prometheus / 成本记账；Hylo `NoteAccessTracker` 审计；切换为 ACP over WebSocket / Unix Socket |

---

### 5.3 代码级定制示例（以 Compact 为例）

开发者无需等待配置项支持，直接用 Go 代码注入“何时压”与“怎么压”：

```go
// 1. 定义“何时压缩”：每超过 20 步或上下文超过 70% 时触发
trigger := runtime.CompactTriggerFunc(func(ctx context.Context, s runtime.CompactState) (bool, string) {
    if s.EstimatedTokens > int(float64(s.ContextWindow)*0.70) {
        return true, "token_threshold"
    }
    if s.StepsSinceLastCompact >= 20 {
        return true, "step_count"
    }
    return false, ""
})

// 2. 定义“怎么压缩”：先纯代码裁剪旧 tool_result，仍超限再调用轻量小模型做摘要
compactor := &MyHybridCompactor{
    SummaryProvider: fastModelProvider,
    KeepRecentSteps: 6,
}

// 3. 组合装配进 Agent
ag, err := runtime.New(
    runtime.WithProvider(mainProvider),
    runtime.WithSessionStore(mySQLiteStore),
    runtime.WithCompactTrigger(trigger),
    runtime.WithCompactor(compactor),
    runtime.WithToolInterceptor(auditLogInterceptor),
)
```

> 同理，Hylo 或其他外部开发者如果只想“微调”默认行为，可以直接包裹默认实现（例如 `defaultCompactor := &compact.SummaryCompactor{Provider: router}`，在自定义 `Compactor` 里先做预处理再委托给 `defaultCompactor.Compact(...)`）。

---

## 6. 面向多场景的产品亮点特性候选池（Killer Features）

不同宿主场景对 Agent Harness 的诉求差异很大：桌面个人软件（如 Hylo）、7×24 无人值守 Bot（如 Hylo Pulse / 运维值班）、IM 异步通道（微信/Discord/Slack）、多租户 SaaS 以及开发者 CI/CD 评测。本节将结合 **Hylo 实战场景** 与 **业界前沿实践** 梳理出的 **16 个候选亮点**集中归档，便于后续评审取舍与排期。

> **架构自洽原则**：为守住“轻量内核”，以下绝大多数特性**不侵入 Core Loop**，而是作为官方可选扩展包（`axle/x/*`）或默认组件能力，直接组装在第 5 节的 22 个扩展点之上。

### 6.1 候选亮点总览表

| 分类 | # | 亮点特性 | 核心适用场景 | 依赖扩展点 | 建议优先级 |
| :--- | :-: | :--- | :--- | :--- | :-: |
| **一、交互与上下文体验** | 1 | **Prompt Cache-Aware 双区布局** | 高频多轮对话、降本降 TTFT | `PromptComposer` + `Provider` | **P0（内建）** |
| | 2 | **Progressive Disclosure（工具与技能双懒加载）** | 多 MCP App 集成（如 Hylo 多 App） | `ToolProvider` + `SkillSource` | **P0/P1** |
| | 3 | **Live Steering & 优先级抢占** | 聊天队列并发（如 Hylo `chat_lane`） | `SteerPolicy` + `Loop` | **P1** |
| | 4 | **Ephemeral Branch（临时沙盒分支探索）** | 重调研/多步检索防主对话污染 | `SessionStore`（树）+ `Compactor` | **P1** |
| | 5 | **Time-Travel & Workspace Checkpoints** | 桌面 App、IDE 长任务回滚/对比 | `SessionStore` + `ToolInterceptor` | **P1** |
| | 6 | **Live Editor Co-Editing Bridge** | 笔记软件（Hylo `editorbus`）、IDE | `FS` + ACP/MCP | **P1** |
| **二、安全、隐私与可靠执行** | 7 | **Cost Budget & Doom-Loop Guardrails** | 7×24 后台 Bot（Pulse）、多租户 SaaS | `StopCondition` + `EventSink` | **P0/P1** |
| | 8 | **Quiet / Read-Only Patrol Mode** | 主动巡视（Pulse Round）、CI/监控值班 | `PermissionPolicy` + `StopCondition` | **P1** |
| | 9 | **Dry-Run OverlayFS & Shadow Mode** | 高风险改动预览、Prompt/模型影子评测 | `FS`（OverlayFS） | **P1** |
| | 10 | **Local-First Privacy Air-Gap（端云脱敏网关）** | 个人隐私笔记（Hylo）+ 云端强模型 | `ModelInterceptor` + `ToolInterceptor` | **P1/P2** |
| | 11 | **Hybrid Local + Cloud 分级路由** | 7×24 低成本运行、离线降级 | `ModelRouter` | **P1/P2** |
| **三、开发者效率与集成** | 12 | **Record & Replay（录制回放测试套件）** | SDK 开发、`go test` 回归、线上排障 | `Provider` + `ToolInterceptor` | **P0/P1** |
| | 13 | **Pause / Resume Anywhere（跨进程挂起恢复）** | 微信/Slack 异步审批、Webhook/Serverless | `Approver` + `SessionStore` | **P1** |
| | 14 | **Type-Safe Structured Output + 自动纠偏** | 后台自动化、数据提取、工作流管道 | `ModelInterceptor` + `StopCondition` | **P1** |
| **四、生态与自演化** | 15 | **Dual-Role：`mcp-serve`（Agent 即 MCP Server）** | 被 Claude Code / Cursor 反向调用 | `MCP` + `Runtime` | **P2** |
| | 16 | **Skills 热重载与自演化安全治理** | 个人 AI 长期沉淀工作流（防指令投毒） | `SkillSource` + `PermissionPolicy` | **P2** |

---

### 6.2 候选亮点详解

#### 一、交互与上下文体验

1. **Prompt Cache-Aware 双区布局**
   - **痛点**：把时间戳、本轮状态混在 System Prompt 头部会导致各家 Prompt Cache 全面失效，多轮成本暴涨且 TTFT 变慢。
   - **方案**：默认 `PromptComposer` 强制分离 **Static Prefix**（基础纪律、工具 Schema、Skills 索引，自动标记 Cache Breakpoint）与 **Dynamic Suffix**（时间、本轮动态指令、临时上下文），开箱即享高缓存命中率。

2. **Progressive Disclosure（工具与技能双懒加载）**
   - **痛点**：当宿主挂载大量 MCP Apps（如 Hylo 同时接入多个外部 App + 自身 20+ 工具）时，全量 Tool Schema 会吃掉 20%~30% 上下文并显著降低工具选择准确率。
   - **方案**：不仅 Skills 懒加载，MCP 工具也支持渐进式披露——默认仅暴露核心原语 + 一个 `search_tools` 元工具，模型按需检索并激活本轮需要的工具 Schema。

3. **Live Steering & 优先级抢占**
   - **痛点**：在 Hylo `chat_lane` 等场景中，Bot 正在执行后台 Wake 或长工具链时用户发来新消息或纠偏，传统 CLI 只能粗暴 `kill` 丢失中间进度。
   - **方案**：支持运行中通过 ACP/SDK 注入高优先级 Steer 指令，在当前原子工具完成后无缝改道；或将低优先级后台任务优雅挂起让路给用户输入。

4. **Ephemeral Branch（临时沙盒分支探索）**
   - **痛点**：主对话中临时发起重型调研（连读 20 篇笔记/网页），大量中间工具输出会迅速造成主对话 Context Rot（上下文腐化）。
   - **方案**：不引入重型 Swarm，而是利用会话树从当前节点 Fork 一个临时探索分支，跑完后仅将精炼结论合并回主分支，探索过程的噪声自动隔离归档。

5. **Time-Travel & Workspace Checkpoints（会话 + 文件联动回滚）**
   - **痛点**：长任务中途走偏只能重来，或回滚对话后磁盘文件已被改脏。
   - **方案**：Append-Only JSONL 会话树联动可插拔 Checkpoint（文件增量快照 / Git Tree），支持任意节点 Fork 对比方案，或 Rewind 同步回滚对话与文件。

6. **Live Editor Co-Editing Bridge（宿主编辑器实时协同桥接）**
   - **痛点**：在 Hylo 桌面端或 IDE 中，用户正打开某篇笔记编辑，Agent 直接写磁盘会导致脏写覆盖。
   - **方案**：利用 `FS` 抽象 + ACP/MCP 路由，未打开的文件走磁盘，已打开的缓冲区自动路由到宿主编辑器（如 Hylo `editorbus`）实现无冲突实时协同写入。

#### 二、安全、隐私与可靠执行

7. **Cost Budget & Doom-Loop Guardrails（实时预算与死循环熔断）**
   - **痛点**：7×24 无人值守 Bot 一旦陷入“报错→乱改→再报错”死循环，极易烧穿 API 账单。
   - **方案**：按单次 Run / 会话 / 租户维度实时追踪美元与 Token 消耗，触顶即熔断或自动降级为便宜模型收尾；内置死循环检测，连续 N 次相似工具失败自动注入纠偏提示或优雅退出。

8. **Quiet / Read-Only Patrol Mode（只读巡视与静默退出原语）**
   - **痛点**：Hylo Pulse `Round`、CI 巡检、监控值班这类主动式任务需要高频“看一眼”，没发现值得说的新信息就静默退出，靠 Prompt 约定魔术词 `[silent]` 脆弱且难以强制只读。
   - **方案**：提供一等公民的只读能力 Profile 与结构化静默退出信号（Silent Exit），确保巡视任务绝不误写文件、不污染历史、低成本稳定运行。

9. **Dry-Run OverlayFS & Shadow Mode（零副作用演习与 Diff 预览）**
   - **痛点**：用户不敢让 Agent 直接改动重要笔记/代码；团队升级 Prompt 或模型前不敢直接全量上线。
   - **方案**：基于 `FS` 提供内存 Copy-on-Write Overlay 层，Agent 正常调用 `edit`/`write` 但不碰真实磁盘，结束后产出 Unified Diff 供一键 Apply/丢弃；同一机制支持线上流量 Shadow Mode 影子对比评测。

10. **Local-First Privacy Air-Gap（端云协同脱敏网关）**
    - **痛点**：个人知识库与本地工程包含大量隐私与密钥，但用户仍希望借助云端旗舰模型推理。
    - **方案**：基于 `ModelInterceptor` + `ToolInterceptor` 提供本地可逆脱敏层——发往云端前将密钥、PII、自定义隐私词表替换为占位符（如 `{{SECRET_1}}`），云端返回及本地执行工具前自动还原，敏感数据不出本机。

11. **Hybrid Local + Cloud 分级路由**
    - **痛点**：所有环节一律调用旗舰云端模型，7×24 运行成本过高；断网时完全不可用。
    - **方案**：基于 `ModelRouter` 按任务阶段分级路由——巡视初筛、工具输出摘要、Compact 走本地 Ollama / 廉价模型，复杂推理与创作升档至云端旗舰模型，并支持离线自动降级。

#### 三、开发者效率与集成

12. **Record & Replay（录制回放与确定性测试套件）**
    - **痛点**：Agent 高度非确定，线上故障难复现，写集成测试调用真实 LLM 昂贵且不稳定。
    - **方案**：将 LLM 流与工具入参/出参录成 JSONL Tape，`go test` 与本地排障直接回放，实现 **0 费用、毫秒级、100% 确定性复现**；并支持“回放工具输出 + 换新 Prompt/模型重跑”做轻量 Eval。

13. **Pause / Resume Anywhere（跨进程挂起与异步恢复）**
    - **痛点**：微信/Telegram/Slack 或 Webhook 场景中，等待用户审批或补充信息可能长达数小时，不能让进程和连接一直常驻内存。
    - **方案**：工具或 `Approver` 返回 `Suspend(token, payload)` 后，将执行断点持久化到 `SessionStore` 并安全退出；数小时后宿主调用 `Resume(sessionID, token, decision)` 即可从精确断点无缝续跑。

14. **Type-Safe Structured Output + 自动纠偏**
    - **痛点**：业务系统集成 Agent（分类、提取、审批决策、Pulse 简报结构化输出）最怕模型偶发 JSON 格式错误导致解析崩溃。
    - **方案**：Go SDK 提供泛型 `runtime.RunTyped[T](ctx, prompt)`（CLI 提供 `--output-schema`），自动由 Go struct 派生 JSON Schema 并开启厂商原生约束输出；本地反序列化失败时自动把错误回喂模型自修复。

#### 四、生态与自演化

15. **Dual-Role：`mcp-serve`（既是 ACP Agent，也可一键暴露为 MCP Server）**
    - **痛点**：开发者定制好带专属 Skills 与领域工具的 Agent 后，常常希望也能被 Claude Code、Cursor 或其他编排器反向调用。
    - **方案**：复用已有 `modelcontextprotocol/go-sdk`，提供 `axle mcp-serve` 子命令，将整个定制后的 Agent 作为标准 MCP Tool 对外暴露，形成双向生态闭环。

16. **Skills 热重载与自演化安全治理**
    - **痛点**：用户希望在对话中让 Agent 自己把重复工作流沉淀为新 Skill 并立即生效，但又担心 Agent 暗中篡改指令引发“指令投毒/行为漂移”。
    - **方案**：支持运行时 `skills/reload` 热加载，并对 Skill 目录的新增/修改接入 `PermissionPolicy` 审计与 Diff 审批，让“自我进化”处于可控护栏内。

---

## 7. ACP 协议设计

采用标准 **ACP（Agent Client Protocol，JSON-RPC 2.0 over stdio / newline-delimited JSON）**，保证两件事：
1. **标准互操作**：Zed 等任何标准 ACP Client 可以直接驱动本 Harness；Hylo 的 ACP Client 未来也可以无缝驱动其他支持 ACP 的外部 Agent。
2. **满足 Hylo 专属需求**：通过标准字段 + 规范的 `_meta` 扩展承载动态指令、思考强度、用量统计等能力，不破坏协议兼容性。

### 7.1 交互时序

```mermaid
sequenceDiagram
    participant C as Client (Hylo / IDE)
    participant A as Harness (ACP Server)

    C->>A: initialize (protocolVersion, clientCapabilities)
    A-->>C: initialize result (agentCapabilities, authMethods)

    alt 新建会话
        C->>A: session/new (cwd, mcpServers, _meta: {sessionId, model, reasoning, instructions})
        A-->>C: { sessionId, modes, models }
    else 恢复会话
        C->>A: session/load (sessionId, cwd, mcpServers, _meta: {instructions})
        A-->>C: {} (+ 可选重放或静默恢复)
    end

    C->>A: session/prompt (sessionId, prompt: [text, image...], _meta: {instructions?})
    loop 执行轮次
        A--)C: session/update (agent_thought_chunk)
        A--)C: session/update (agent_message_chunk)
        A--)C: session/update (tool_call / tool_call_update)
        opt 需要人工审批且客户端支持
            A->>C: session/request_permission (toolCall, options)
            C-->>A: { outcome: selected | cancelled }
        end
    end
    A-->>C: session/prompt result (stopReason, _meta: {usage, durationMs, ttftMs})

    opt 宿主中断
        C--)A: session/cancel (sessionId)
    end
```

### 7.2 核心方法与字段映射

| ACP 方法 | 方向 | 职责与关键参数 |
| :--- | :--- | :--- |
| `initialize` | Client → Agent | 协商协议版本、能力声明（是否支持 `loadSession`、图片输入、HTTP MCP、权限回调、动态配置） |
| `session/new` | Client → Agent | 创建会话；传入 `cwd`、`mcpServers`（支持 `stdio` 和 `http`/`sse` + `headers`）；`_meta` 支持宿主预分配 `sessionId`、指定 `model` / `reasoning` / `instructions`（append 或 replace） / `extraAllowedDirs` / `skillsDirs` |
| `session/load` | Client → Agent | 按 `sessionId` 加载已有 JSONL 会话树；支持同时刷新 `mcpServers` 与 `_meta.instructions`；支持 `_meta.replay: false` 避免向已持久化历史的宿主重复回放全量历史 |
| `session/set_model` / `session/set_mode` | Client → Agent | 会话内热切换模型、推理强度或权限模式 |
| `session/prompt` | Client → Agent | 发送本轮多模态内容块（`text`、`image`、`resource`）；`_meta` 允许单轮覆盖/刷新 `instructions` |
| `session/cancel` | Client → Agent | 通知立即取消当前推理与子进程（含清理 bash 进程组） |
| `session/update` | Agent → Client | 实时通知流：`agent_message_chunk`、`agent_thought_chunk`、`tool_call`、`tool_call_update`（含结构化 `locations` 与状态）、`plan`、`usage_update` |
| `session/request_permission` | Agent → Client | 仅在策略为 `ask` 且客户端声明支持时发起；否则本地按策略裁决 |

> **关键设计细节**：`session/load` 支持 `_meta.replay: false`。标准 IDE 客户端通常需要 Agent 回放历史来渲染界面，但 Hylo 自身已经在 SQLite 中保存了聊天记录，关闭回放可避免恢复长会话时的冗余流量与去重逻辑（类似 `exec_chat.go` 中为 cursor-agent 写的 `EnableCursorResumeMode` hack）。

---

## 8. 在 Hylo 中的集成与迁移方案

### 8.1 集成方式（保持独立可安装）

1. **注册独立 Installer**：在 `internal/agent/installer/` 下新增安装器，支持 macOS / Linux / Windows 从 GitHub Releases 下载并校验单二进制至 `~/.local/bin`，支持版本检测与一键更新。
2. **新增通用 ACP Adapter**：在 `internal/agent/` 中新增 `StreamACP`（替代专有的 `StreamPiRPC`），通过统一 ACP Client 驱动新 Harness：
   - **MCP**：直接通过 `session/new` 的 `mcpServers` 传入 Hylo `/mcp` HTTP Endpoint 与 `X-Hylo-Run` Header，彻底不再写任何项目磁盘文件。
   - **Instructions**：直接通过 `session/new` / `session/load` / `session/prompt` 的 `_meta.instructions`（`mode: "append"`）传入，不再创建临时文件，也不再硬编码 `piToolGuidelines`。
   - **Models**：调用 `axle models --json` 直接反序列化为 `[]ModelOption`。
   - **NoteAccess**：直接读取 `tool_call` 中的结构化路径信息，精准记录读写。

### 8.2 两阶段演进

- **Phase 1：无痛替换 Pi（短生命周期子进程）**  
  复用 Hylo 现有 `ExecChat` 每轮启动模型，但切换为 ACP over stdio。解决 Pi 的全部适配痛点与跨平台问题，最小化 Hylo Server 改动风险。
- **Phase 2：常驻 Worker 池（长生命周期 ACP 连接）**  
  利用 ACP 的有状态多会话与动态 `instructions` 能力，在 Hylo Server 中按需保持常驻子进程池，消除每轮冷启动、Skills 重扫与 MCP 重连延迟，显著降低首字延迟（TTFT）。

---

## 9. 实施路线图（Roadmap）

### 9.1 M1 — MVP：独立可运行的 CLI + 核心 Go SDK + ACP Server

**M1 北极星目标**：
先**不耦合 Hylo 接入**，专注把 Harness 自身打磨成一个**独立、轻量、开箱即用的单二进制 CLI 与可定制 Go SDK**——开发者编译/安装后即可直接在终端里交互使用，也能通过标准 ACP 或 Go SDK 集成。

#### M1 交付清单（In Scope）

| 模块 | 具体交付内容 |
| :--- | :--- |
| **1. 子模块与核心骨架** | 建立独立 `go.mod` 子模块（零反向依赖 Hylo）；定义核心不可变数据结构（`Message` / `ContentBlock` / `Record` / `Event` / `ToolCall` / `ToolResult`）；实现极薄 Agent 循环（`Run` → `Step`、工具调度、`context.Context` 取消）及核心可替换接口与默认实现（`Provider`、`RetryPolicy`、`ModelInterceptor`、`PromptComposer`、`HistoryView`、`CompactTrigger`、`Compactor`、`Tool`、`FS`、`Exec`、`PermissionPolicy`、`Approver`、`SessionStore`、`SkillSource`、`EventSink`） |
| **2. 模型与推理层** | 内置 Anthropic（Prompt Caching + Extended Thinking）、OpenAI（Reasoning Effort）、Gemini（Thinking）及 OpenAI-Compatible（Ollama / OpenRouter / 本地或中转服务）；统一 `provider/model` 寻址、图片多模态输入、Token/Cache/TTFT 统计、`axle models --json` |
| **3. 内置工具、MCP 与 Skills** | 内置工具（`read` / `glob` / `grep` / `edit` / `write` / `bash`，底层走 `FS`/`Exec` 接口，输出结构化路径元数据）；`cwd` + `--add-dir` 边界与默认 `PermissionPolicy`；基于 `modelcontextprotocol/go-sdk` 的 MCP Client（HTTP/SSE + Stdio + 自定义 Headers，纯内存配置零磁盘污染）；Agent Skills 懒加载（支持自定义目录） |
| **4. 会话与上下文** | Append-Only JSONL `SessionStore`（支持预分配 ID、静默创建、`--no-session`）；**Prompt Cache-Aware 双区 `PromptComposer`**；基础 `OutputTruncator` 与默认自动 `Compactor`（触发时机与压缩方式均可由代码替换） |
| **5. 可直接运行的 CLI（交互式 + Headless）** | **交互式终端 TUI**（直接运行 `axle` 即可流式对话、展示思考与工具调用、内置权限确认提示，支持 `/model`、`/reasoning`、`/new`、`/resume`、`/compact`、`/exit`）；**Headless One-shot**（`-p "..."`、`--format json\|text`、`models --json`、`--version`）；环境变量与 `~/.config/axle/config.toml` 凭据读取 |
| **6. ACP Server 与测试套件** | 标准 ACP over stdio（`axle acp`：`initialize`、`session/new`、`session/load`、`session/prompt`、`session/cancel`、`session/update`、`session/request_permission`）；基于 Mock `Provider` + 内存 `FS` 的确定性单测套件 |

#### M1 明确不做（Out of Scope）

为防止 MVP 失焦，以下能力明确推迟到 M2 / M3（但 M1 的接口设计为其留好口子）：
- **暂不接入 Hylo**（Hylo 侧 `StreamACP` 适配、Installer 接入与替换 Pi 放 M2，避免双线并行互相牵制）
- **不做重型全屏 TUI**（M1 提供 inline 流式终端界面即可）
- **不做高级可选扩展包**：OverlayFS Dry-Run/Shadow Mode、Privacy Air-Gap 脱敏网关、Hybrid 本地+云端路由、Time-Travel 文件快照联动、Live Steering 抢占、Pause/Resume 跨进程挂起、`mcp-serve`、Skills 热重载治理

#### M1 验收标准（Definition of Done）

1. **CLI 开箱即用**：编译单二进制后，在终端直接运行 `axle` 可完成多轮流式对话、调用内置工具与外部 MCP 工具、加载 Skills、切换模型与恢复历史会话；`axle -p "..." --format json` 可正常用于脚本管道。
2. **ACP 协议可用**：`axle acp` 可被标准 JSON-RPC 2.0 客户端驱动，完整跑通 `initialize → session/new → session/prompt → session/update → session/cancel` 及 `session/load`。
3. **SDK 代码级可定制验证**：独立 Go 示例程序通过 `WithCompactTrigger` + `WithCompactor` + 内存 `FS` 可零配置修改核心行为并跑通多轮任务。
4. **独立性与跨平台**：子模块 `go test ./...` 与 `go build` 完全独立通过（零依赖 Hylo 主模块），macOS / Linux / Windows 均可交叉编译为单二进制。

---

### 9.2 M2 — Hylo 端到端集成 + Go SDK 稳定 + 首批扩展包

- **Hylo 侧接入**：`internal/agent` 新增通用 `StreamACP` 适配层与全平台 `installer`，在 Hylo 中完成对 `pi` 的无痛替代（聊天、续聊、图片、Hylo MCP 零磁盘注入、动态 System Prompt、NoteAccess、Pulse 巡视与 Trigger）
- 冻结 v0.1 Go SDK 公共 API 与开发者文档/示例
- 推出首批官方可选扩展包（`x/*`）：
  - **Record & Replay** 完整测试套件
  - **Cost Budget & Doom-Loop Guardrails**（实时预算与死循环熔断）
  - **Type-Safe Structured Output**（`RunTyped[T]` + 自动纠偏）
  - **Progressive Disclosure**（多 MCP App 工具懒加载 `search_tools`）
  - **Quiet / Read-Only Patrol Mode**（面向 Hylo Pulse 与巡检场景）
- 补齐分支与回退（Branch / Rewind / Ephemeral Branch）与外部命令 Hook

---

### 9.3 M3 — 进阶交互体验、常驻复用与生态扩展

- 增强 Interactive TUI 体验（或保持极简 CLI）
- 验证与 Zed 等第三方标准 ACP Client 的互操作性
- Hylo 侧演进为常驻 ACP Worker 池（消除每轮冷启动与 MCP 重连开销）
- 按需补齐扩展包：Pause/Resume 跨进程挂起、Dry-Run OverlayFS、Live Editor Co-Editing Bridge、Local-First Privacy Air-Gap、`mcp-serve` 等

---

## 10. 命名

项目名可以独立；**包名、SDK 接口与用户可见概念跟主流 Agent 对齐**，避免再造一套同义术语。

### 10.1 项目与二进制

正式命名为 **`axle`**：子模块目录 `axle/`，模块路径 `github.com/skoowoo/axle`，二进制 `axle` / `axle acp`。

### 10.2 核心概念与组件词汇表

| 领域 | 概念 / 组件名 | 含义说明 |
| :--- | :--- | :--- |
| **Agent 运行时** | `Agent` / `Run` / `Step` | `Agent` 为顶层运行时；一次完整请求为一个 `Run`，单次“模型推理 + 工具执行”为一个 `Step` |
| **会话与历史** | `Session` / `SessionStore` / `Record` | `Session` 是一次可恢复的对话；`SessionStore` 是 Append-Only 不可变存储；`Record` 为单条不可变节点 |
| **上下文管线** | `PromptComposer` / `HistoryView` | `PromptComposer` 拼装双区 System Prompt；`HistoryView` 将 Session 投影为发给模型的消息视图 |
| **上下文压缩** | `CompactTrigger` / `Compactor` | 触发时机与压缩算法解耦，均由代码注入；用户命令为 `/compact` |
| **工具与环境** | `Tool` / `Sandbox`（`FS`, `Exec`） | 工具依赖的底层能力统一收口于 `Sandbox`（文件系统 `FS` 与命令执行 `Exec`） |
| **安全与审批** | `PermissionPolicy` / `Approver` | `PermissionPolicy` 做规则判定（Allow/Deny/Ask）；`Approver` 负责实际审批交互（TUI 确认 / ACP 回调 / Headless 策略） |
| **拦截与观测** | `Interceptor` / `Sink` | 洋葱拦截器统一叫 `Interceptor`（`ModelInterceptor` / `ToolInterceptor`）；事件消费端叫 `Sink` |

---

## 11. 已拍板事项

1. **命名**：项目、子模块、二进制均为 `axle`；公开 SDK 内核包为 `runtime`，宿主装配包为 `harness`；其余包名与用户概念跟主流 Agent 对齐（`session` / `compact` / `permission`）。
2. **Provider**：轻量自研 HTTP/SSE 客户端，不引入各厂商官方 Go SDK。
3. **ACP**：自研 JSON-RPC 2.0 over stdio。
4. **配置**：`~/.config/axle/config.toml` + 环境变量；会话落在 `~/.local/share/axle/sessions`。
5. **内置工具**：默认提供 `read` / `glob` / `grep` / `edit` / `write` / `bash`。
