# Axle CLI + TUI 架构与 UI 设计文档

> 状态：M1 已实现（v0.3 — Inline 非全屏模式）  
> 核心依赖：`charm.land/bubbletea/v2`、`charm.land/bubbles/v2`、`charm.land/lipgloss/v2`（仅存在于 `axle/tui` 包，核心 SDK 零依赖）

本文档定义 `axle` 基于 **Bubble Tea（Elm Architecture: Model–Update–View）** 的终端交互架构与界面设计，目标是在保持 `axle` 轻量单二进制与核心 SDK 零 UI 耦合的前提下，提供媲美现代顶级终端 Agent 的交互体验。

---

## 1. 设计目标与原则

1. **核心与 UI 彻底解耦**：`axle/agent`、`axle/provider`、`axle/tool`、`axle/acp` 严禁依赖任何 TUI 包；只有 `axle/tui` 与 `axle/cli` 入口引用 Bubble Tea。
2. **Inline 非全屏优先**：不接管 Alt-Screen！已完成的消息、工具记录与回答通过 `tea.Println` 落入终端原生历史区，保留终端原生的滚轮浏览与鼠标选中复制；底部仅动态渲染当前运行态、内联审批条、临时选单、多行输入框与 1 行状态栏。
3. **克制与高信息密度**：拒绝满屏方框与花哨装饰——消息靠**留白 + 细竖线 + 语义灰阶**建立层次，仅在输入框、审批条与内联选单使用轻量边框。
4. **不打断的流式体验**：
   - 思考过程（Thinking）与工具调用默认紧凑折叠，不刷屏淹没正文；
   - 已完成内容落入终端原生历史区，用户可直接用终端滚轮回看；
   - `Ctrl+C` 在运行中只中断当前 Run，不杀进程、不丢会话。
5. **键盘优先（Keyboard-First）**：常用高频操作（选模型、恢复会话、折叠思考、展开工具输出、审批）全部有一键快捷键与模糊搜索弹层。

---

## 2. CLI + TUI 整体架构

### 2.1 模式分发与包结构

```text
axle/
├── cli/                        # CLI 命令分发与运行时装配
│   ├── root.go                 # 入口分发：交互终端 → TUI；-p/管道 → Headless；acp → ACP Server
│   ├── config.go               # 配置加载、Provider Router、Agent 装配
│   └── headless.go             # 非交互单次执行（text / jsonl 事件流）
└── tui/                        # 独立 Bubble Tea 交互层
    ├── app.go                  # 顶层 tea.Model：布局编排、焦点状态机、历史回放
    ├── bridge.go               # Agent (EventSink + Approver) ↔ Bubble Tea (tea.Msg) 双向桥接
    ├── theme.go                # Lip Gloss 语义化 Token（自适应明暗终端）
    ├── runview.go              # 运行态、工具行、Thinking 折叠、内联审批条
    ├── composer.go             # 多行输入框 + `/` 斜杠命令浮层补全
    ├── picker.go               # 通用模糊搜索弹层（Model / Session / Reasoning）
    ├── format.go               # 工具摘要与轻量 Markdown 渲染
    └── app_test.go             # 纯 Update 消息驱动的状态机测试
```

### 2.2 数据流与异步桥接（`bridge.go`）

`Agent.Run` 是同步阻塞循环，而 Bubble Tea 是单线程事件驱动循环。两者通过 `bridge.go` 解耦，避免任何 UI 卡顿或并发竞态：

```mermaid
flowchart LR
    subgraph AgentLoop["Agent Goroutine (axle/agent)"]
        Loop["Agent.Run(ctx)"]
        Sink["EventSink"]
        Appr["Approver"]
    end

    subgraph Bridge["tui/bridge.go"]
        Coal["Delta Coalescer<br/>(30fps 合并高频 token)"]
        Ch["chan approvalReply<br/>(带 ctx.Done 防死锁)"]
    end

    subgraph BubbleTea["Bubble Tea 主循环 (axle/tui)"]
        Update["App.Update(tea.Msg)"]
        View["App.View()"]
    end

    Loop --> Sink --> Coal -- "program.Send(msg)" --> Update
    Loop --> Appr -- "approvalReqMsg" --> Update
    Update -- "y / a / n / Esc" --> Ch --> Appr
    Update --> View
```

关键工程细节：

1. **高频 Delta 合并（Frame Coalescing）**：模型流式输出时可能每秒产生 100+ `text_delta` / `thought_delta`。Bridge 在内存缓冲增量，按 **30ms（~33fps）** 批量投递给 `Update`，消除终端闪烁并大幅降低 CPU 占用。
2. **零死锁审批握手**：`Approver.Approve(ctx, call, reason)` 创建一次性 `replyCh := make(chan approvalDecision, 1)`，发送 `approvalReqMsg` 给 TUI，随后 `select` 等待 `replyCh` 或 `ctx.Done()`。用户按 `Ctrl+C` 取消 Run 时，`ctx` 取消会立刻唤醒 `Approve` 返回 `false`，绝不挂死。
3. **异步模型拉取不阻塞启动**：启动 TUI 瞬间直接渲染界面，后台异步调用 `router.ListModels(ctx)` 缓存模型清单；打开 `/model`（或 `Ctrl+K`）时若已缓存则秒开，未完成则显示微小型加载态。
4. **恢复历史自动回放**：`/resume` 切换或 `--session-id` 恢复会话时，从 `SessionStore.Load` 读取历史 `Record` 渲染回 Transcript 视图。

---

## 3. 焦点状态机与快捷键设计

### 3.1 焦点模式（Focus State）

顶层 `App` 维护清晰的互斥焦点状态，杜绝按键串扰：

| 状态 | 触发条件 | 键盘行为 |
| :--- | :--- | :--- |
| `FocusComposer`（默认） | 正常空闲或流式生成中 | 字符输入进入多行框；`Enter` 发送；`Shift+Enter` / `Alt+Enter` 换行；历史回看交给终端原生滚轮 |
| `FocusSlashMenu` | 输入框以 `/` 开头 | `↑`/`↓` 选命令，`Tab`/`Enter` 补全或执行，`Esc` 关闭浮层 |
| `FocusApproval` | 收到 `approvalReqMsg` | 锁定焦点到内联审批条：`y` 单次放行、`a` 本会话放行同类命令/工具（高危或含重定向/命令替换的 `bash` 仅支持单次）、`n`/`Esc` 拒绝 |
| `FocusPicker` | 触发 `/model`、`Ctrl+K`、`/resume`、`Ctrl+R`、`/reasoning` | 焦点进入居中模糊搜索弹层：输入关键字过滤、`↑`/`↓` 选择、`Enter` 确认、`Esc` 取消 |

### 3.2 全局快捷键

| 快捷键 | 行为 |
| :--- | :--- |
| `Ctrl+C` | **生成中**：立即取消当前 Run（保留已输出与会话）；**空闲且输入框非空**：清空输入；**空闲且输入为空**：再按一次退出 |
| `Ctrl+K` | 打开 **Model Picker**（实时过滤切换供应商与模型） |
| `Ctrl+R` | 打开 **Session Picker**（搜索与恢复历史会话） |
| `Ctrl+T` | 展开 / 折叠最近一条 **Thinking 思考块** |
| `Ctrl+O` | 展开 / 折叠最近一条 **Tool 工具详细输出** |
| `Ctrl+L` | 清屏（仅清当前视图，不删 Session 历史） |
| `Ctrl+D` | 空闲时退出 |

---

## 4. UI 布局与视觉规范

### 4.1 整体线框图（三段式布局）

启动时先打印一行 banner，随后进入 inline 交互。已完成内容落入终端原生历史区；底部只保留当前运行态、审批条、选单、输入框和状态栏。

```text
axle  ~/hardhacker/hylo/axle  SAFE

▎ 读取 provider/presets.go 并简述如何新增一个厂商

  ▸ Thinking (0.8s · 184 chars)

  ✓ glob  *.go                                          (1ms)
  ✓ read  provider/presets.go                           (1ms)
  ✓ read  provider/openai_codec.go                      (1ms)

  provider/presets.go 通过 NewHTTPProvider 组装厂商预设：

  1. OpenAI 兼容厂商：直接复用 OpenAICodec
  2. 私有协议厂商：实现对应 codec 的 EncodeRequest / DecodeStream

╭──────────────────────────────────────────────────────────────────────────╮
│ Allow bash?                                                              │
│   $ git status && go test ./...                                          │
│   go test requires approval                                              │
│                                                                          │
│ [y] once   [a] allow "go test" (session)   [n/Esc] deny                  │
╰──────────────────────────────────────────────────────────────────────────╯
╭──────────────────────────────────────────────────────────────────────────╮
│ › Message axle…                                                          │
╰──────────────────────────────────────────────────────────────────────────╯
● deepseek/deepseek-flash · ctx 4.8k/1.0M · cache 76%
```

### 4.2 居中弹层：Model Picker（`Ctrl+K` / `/model`）

```text
        ╭─ Select Model (6 available) ─────────────────────────────────╮
        │ / fl█                                                        │  ← 实时模糊搜索
        ├──────────────────────────────────────────────────────────────┤
        │ ▸ deepseek/deepseek-flash      1.0M  [vision] [reasoning] *  │  ← 高亮选中行 + 当前标记 *
        │   google/gemini-2.5-flash      1.0M  [vision] [reasoning]    │
        │                                                              │
        │   ↑/↓ navigate   Enter select   Esc cancel                   │
        ╰──────────────────────────────────────────────────────────────╯
```

### 4.3 视觉 Token 与色彩体系（`theme.go`）

采用 Lip Gloss 自适应色板（自动适配深色与浅色终端），保持克制：

| 语义 Token | 用途 | 色彩方向 |
| :--- | :--- | :--- |
| `Accent` | 用户消息竖线、选中项高亮、输入框聚焦边框 | 青蓝 / 靛蓝（高辨识但柔和） |
| `Muted` | 顶部次要元信息、折叠思考摘要、快捷键提示、边框默认态 | 中性灰 |
| `Success` | 工具 `✓`、活跃状态点 `●`、高缓存命中率 | 柔和绿 |
| `Warning` | 审批条边框、Context 占用 > 70%、Compact 提示 | 琥珀黄 |
| `Danger` | 工具 `✗`、API 错误、Context 占用 > 85% | 珊瑚红 |
| `CodeBg` | 代码块底色与行内代码底色 | 微弱对比灰底 |

### 4.4 工具与思考块的动态状态表现

| 组件 | 运行中状态 | 完成状态 | 展开态（`Ctrl+T` / `Ctrl+O`） |
| :--- | :--- | :--- | :--- |
| **Thinking** | `Thinking…` + 底部实时预览 | 收拢为单行 `▸ Thinking (1.2s · 410 chars)` | `Ctrl+T` 展开完整思考文本 |
| **Tool Call** | spinner + 工具名与摘要 | `✓ read  provider/presets.go  (2ms)` | `Ctrl+O` 展开最近一条工具输出 |
| **Tool Error** | — | `✗ edit  provider/presets.go  (1ms)` + 1 行错误摘要 | 展示截取后的错误信息 |
| **Compact** | `Compacting context…` | `· context compacted` | 历史回放时展示 compact 摘要 |

---

## 5. 依赖选型与实施拆分

### 5.1 依赖清单（均限定在 `axle/tui`）

- `charm.land/bubbletea/v2`（或 `github.com/charmbracelet/bubbletea` 视当前 Go 模块镜像/缓存可用性而定）
- `charm.land/bubbles/v2`（复用 `textarea`、`spinner`）
- `charm.land/lipgloss/v2`（布局与自适应样式）
- *Markdown 渲染*：优先采用轻量自研流式渲染器（避免引入 `glamour` + `chroma` 带来 ~10MB 二进制膨胀与流式重绘卡顿），后续有需要再评估按需增强。

### 5.2 当前实现

M1 已落地 inline TUI：`app.go` / `bridge.go` / `runview.go` / `composer.go` / `picker.go` / `theme.go` / `format.go`。交互命令为 `/model`、`/reasoning`、`/resume`、`/compact`、`/new`、`/clear`、`/help`、`/exit`。`-p` 与管道仍走 Headless。状态机测试在 `tui/app_test.go`。
