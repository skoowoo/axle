# 会话架构与长程压缩

Axle 的会话系统面向**单会话长程连续对话**（兼顾个人助理、研究规划与代码工程），核心设计遵循四条原则：

1. **线性追加日志（Append-Only Linear Log）**：每条会话是一条带单调序号 `seq` 的不可变 JSONL 时间线，不维护复杂的树形分支图。
2. **回滚不删改、分叉即独立**：`Rewind` 通过追加回滚游标实现无损撤回；`Fork` 拷贝有效历史前缀生成独立新会话并记录血缘。
3. **存储与大对象分离**：超长工具输出与图片自动外置到内容寻址 `blobs/<sha256>`，读取时只水合最近活跃窗口，长会话依然轻量。
4. **三层上下文压缩（L1 + L2 + L3）**：先零成本折叠旧工具输出，再做通用 6 维度滚动 Checkpoint（保留近期完整尾窗），压缩后按需暴露只读工具 `recall_history` 精确回溯原文。

> **与跨会话 Memory 的边界**：`session` 专注单个会话内的历史持久化、分支回滚与长程上下文连续性；跨会话长期记忆由宿主通过 `runtime.WithContextProvider`（见 [Prompt 管理](./prompts.md)）解耦注入，不在会话存储层耦合。

---

## 1. 存储架构：`JSONL + blobs/ + index.json`

默认本地实现 `session.JSONLStore`（CLI 默认目录 `~/.local/share/axle/sessions`，可通过 `AXLE_DATA_DIR` 或 SDK 的 `harness.Config.SessionDir` 指定）无需数据库或 CGO，目录结构如下：

```text
<sessions-dir>/
├── <session-id>.jsonl        # 不可变追加日志（每行一条 runtime.Record）
├── blobs/
│   └── <sha256>              # 内容寻址大对象（>16 KiB 工具输出、内联图片）
└── index.json                # 自愈元数据索引（标题、预览、轮数、cwd、model、mtime、体积）
```

### 1.1 不可变记录类型（`runtime.Record`）

每条记录包含唯一 `id`、单调递增的 `seq`、`kind` 与 `createdAt`，共 7 种类型：

| `RecordKind` | 作用 | 关键字段 |
| :--- | :--- | :--- |
| `meta` | 会话头信息（`sessionId`、`cwd`、`model`）、标题更新（`Rename`）、分叉血缘 | `Meta`、`ForkedFrom` |
| `message` | 一条对话消息（`user` / `assistant` / `tool`） | `Message` |
| `prune` | **L1 零成本折叠水位线**：标记此前旧工具输出在投影时折叠 | `PruneUpTo` |
| `compact` | **L2 滚动 Checkpoint**：压缩摘要与保留尾窗起点 | `Summary`、`KeepFrom` |
| `rewind` | **无损回滚游标**：将有效时间线回退到指定记录 | `RewindTo` |
| `suspend` | 跨进程挂起断点（人工审批或异步工具） | `Suspend` |
| `resume` | 恢复挂起的确认记录 | `ResumeToken` |

### 1.2 大对象外置与活跃窗口水合

长程对话中，截图和大段命令/文件输出最容易把 JSONL 撑爆并拖慢加载。`JSONLStore.Append` 会自动做内容寻址外置：

- **外置规则**：内联 base64 图片（`BlockImage`）一律外置；超过 **16 KiB** 的 `ToolResult.Content` 外置到 `blobs/<sha256>`，原 JSONL 行仅保留头 2 KiB + 尾 1 KiB 的 UTF-8 对齐预览以及 `BlobRef` / `ByteCount`。
- **按需水合（Active-Window Hydration）**：`JSONLStore.Load` 只恢复最近一次 `RecordCompact` 及其 `KeepFrom` 之后的活跃窗口内的 Blob；已被压缩的远古截图和日志保持留在磁盘，不占内存。
- **按需取回**：当 `recall_history` 命中或精确读取某条历史记录时，会通过可选接口 `runtime.BlobReader` 透明读取 `blobs/<sha256>` 原文。
- **跨会话去重**：Fork 出的新会话与原会话天然共享同一份 SHA-256 Blob，零拷贝复制大附件。

### 1.3 自愈索引、文件锁与崩溃修复

- **`index.json` 自愈**：每次 `ListSessions` 会比对 `.jsonl` 文件的实际字节数与 `mtime`；若索引缺失、损坏或与磁盘不一致，自动重扫对应 `.jsonl` 重建索引并原子落盘（临时文件 + `rename`）。
- **并发与崩溃容错**：单会话读写受进程内互斥锁与跨进程文件锁保护；若进程异常崩溃导致最后一行写入截断，可调用 `JSONLStore.Repair`（或 `axle sessions repair <id>`）原子移除损坏行并重建索引。

---

## 2. 线性拓扑：Rewind、Fork 与 Rename

相比在单个文件里维护多分支树，Axle 将“**撤回重来**”与“**并行探索**”明确解耦为两个简单原语：

### 2.1 无损回滚（Rewind）

回滚不会删除或改写 JSONL 中的任何历史行，而是在文件末尾追加一条 `RecordRewind{RewindTo: targetRecordID}`（留空则回滚到首条消息之前）：

```text
物理日志：[meta] → [u1] → [a1] → [u2] → [a2] → [rewind → a1] → [u2'] → [a2']
逻辑视图（EffectiveRecords）：[meta] → [u1] → [a1] → [u2'] → [a2']
```

- `runtime.EffectiveRecords(records)` 负责还原当前有效时间线，统一被历史投影、TUI/ACP 回放、CLI `sessions show` 与 `recall_history` 使用。
- 原日志保持完整可审计；CLI 中可用 `axle sessions show <id> --all` 查看包含回滚游标的原始日志。

### 2.2 独立分叉（Fork）

需要基于某个历史节点尝试不同方案时，`Fork` 会截取源会话有效时间线至 `atRecordID`（默认最新有效记录）的前缀，创建一个全新的独立会话：

- 新会话头部写入 `ForkedFrom: {SessionID, RecordID}` 记录血缘关系，标题自动附加 `(fork)`（如原会话有标题）。
- 自动跳过源会话中的 `suspend` / `resume` 瞬态记录，保证新会话可直接运行。
- 分叉后两条会话彻底解耦，互不干扰彼此的压缩、回滚与生命周期。

### 2.3 命名与前缀解析

- `Rename` 追加一条 `RecordMeta{Meta: {"title": title}}` 并同步更新 `index.json`，列表展示优先显示用户标题，否则回退到首条用户消息摘要。
- `ResolveID` 支持精确 ID 或唯一前缀匹配（例如 `axle sessions show a1b2`）。

---

## 3. 长程上下文三层压缩机制（L1 + L2 + L3）

Axle 在单会话变长时采用渐进式三层策略，尽量**推迟破坏性摘要、保护 Prompt Cache、压缩后仍可精确找回细节**：

```text
历史投影估算 Token
  ├── >= 60% 窗口 ──▶ [L1] 零成本折叠旧大体积 tool_result（追加 RecordPrune，不调 LLM）
  ├── >= 80% 窗口 ──▶ [L2] 滚动 Checkpoint + 保留近期完整尾窗（追加 RecordCompact）
  ├── 模型报溢出   ──▶ [L2 兜底] 触发被动 forceCompact 后自动重试本步
  └── 发生过 L1/L2 ──▶ [L3] 动态注入只读工具 recall_history，按需检索/读取完整原记录
```

### 3.1 L1：零成本工具输出折叠（Micro-Compaction）

- **触发条件**：当估算上下文用量达到窗口的 **60%**（`runtime.DefaultPruneSoftRatio`）时自动触发。
- **保护边界**：保护最近 **2 条** `RoleTool` 结果及当前轮（`keepFrom`），只扫描更早的 `RoleTool` 记录。
- **执行方式**：无需调用 LLM，仅在日志中追加一条 `RecordPrune{PruneUpTo: cutoffID}`。投影器 `projectRecords` 在构建模型请求时，将水位线及之前 `>= 480` 字符（`runtime.DefaultPruneMinChars`）或包含图片的 `tool_result` 替换为紧凑占位符：
  ```text
  [pruned tool output: read (18420 bytes); use recall_history with record_id="..."]
  ```
- **优势**：原记录与外置 Blob 完好无损，不消耗额外模型费用，可大幅延后触发 L2 摘要。

### 3.2 L2：滚动 Checkpoint + 尾窗保留（Rolling Compaction）

当 L1 折叠后估算用量仍达到阈值（默认 `compact.ThresholdTrigger(0.80)`），或用户主动执行 `/compact`（`Agent.Compact`），或模型返回上下文溢出错误（被动兜底）时，执行 L2 压缩：

1. **尾窗保留（`KeepFrom`）**：
   `selectCompactTail` 从当前活跃窗口末尾沿 `RoleUser` 边界回溯，保留约 **1/6 上下文窗口**（无窗口配置时默认 16,000 tokens）的完整近期对话，避免刚讨论完的上下文被突然抹平。
2. **滚动增量合并（`ActiveWindowRecords`）**：
   因为 `RecordCompact` 追加在日志末尾，而 `KeepFrom` 指向它之前的某条 `RoleUser`，物理切片容易漏掉上一轮保留的尾窗。
   `runtime.ActiveWindowRecords` 统一还原逻辑顺序：
   ```text
   [上一版 Checkpoint] + [上一轮 KeepFrom 保留的尾窗] + [本轮新增并已老化的对话]
   ```
   `compact.SummaryCompactor` 只对这段逻辑前缀做增量合并，既**不重复摘要已经压缩过的远古记录**，也**不遗漏上一轮的保留尾窗**；若输入超过 `MaxInputChars`，优先保住开头的 `[Previous checkpoint]`，只按 UTF-8 rune 边界裁剪中间过旧对话。
3. **通用 6 维度 Checkpoint 结构与淘汰规则**：
   针对 Axle“通用个人助理 + 强编码能力”定位，默认提示词采用 6 个固定维度（空章节省略，目标控制在 ~1200 tokens 内，默认 `MaxOutputTokens: 2048`）：

   | 维度 | 保留内容 | 滚动更新与淘汰规则 |
   | :--- | :--- | :--- |
   | `## User Preferences & Standing Constraints` | 用户明确表达的偏好、风格、格式要求、红线与禁忌 | 跨话题长期保留，除非用户明确推翻 |
   | `## Active Goal & Current State` | 当前进行中的目标、最新进度、验证状态与下一步 | 只保留仍在推进的目标；已完成或搁置的降级为一行索引 |
   | `## Key Decisions & Conclusions` | 已敲定的方案选择、权衡取舍与已证实结论 | 保持精炼，避免重复讨论已定结论 |
   | `## Key Facts, Entities & Artifacts` | 不可改写的精确事实：文件路径/改动、URL、ID、日期时间、数值/预算、产物 | 严格保留原文标识符与数字，禁止模糊改写 |
   | `## Open Items & Pitfalls` | 待确认问题、等待外部输入/审批项、仍相关的阻塞与踩坑 | 已解决的坑点与问题直接移除，防止摘要无限膨胀 |
   | `## Earlier Topics (Recall Pointers)` | 已完成或搁置话题的一行索引与区分度关键词 | 作为 L3 `recall_history` 的热索引，方便后续精确召回 |

### 3.3 L3：按需历史回溯（`recall_history`）

- **零膨胀按需注入**：只有当 `runtime.HasCompactedOrPrunedHistory(records)` 为 `true`（即当前会话确实发生过 L1 折叠或 L2 压缩）时，运行时才把只读工具 `recall_history` 暴露给模型；短会话不会增加任何 Tool Schema 开销。
- **只读权限**：标记为只读工具，在 `safe` / `readonly` 权限模式下自动放行，不打断用户审批。
- **三种调用方式**：
  - **时间线总览**（无参）：返回本会话所有历史用户轮次与 Checkpoint 的 `record_id`、序号及一行摘要。
  - **关键词检索**（`query` + 可选 `limit`，默认 8，上限 20）：按空格拆分多词（AND、大小写不敏感）从近到远倒序检索全部有效记录，并自动穿透读取外置 Blob（单条扫描前 64 KiB），返回命中片段与 `record_id`。
  - **精确读取**（`record_id`）：返回指定记录的完整内容（若对应外置 Blob 则自动水合原文，单次返回上限 24 KiB）。

---

## 4. Go SDK 使用与扩展

### 4.1 启用持久化与会话操作

```go
store, err := session.NewJSONLStore("/path/to/sessions")
if err != nil {
	return err
}

rt, err := harness.Open(ctx, harness.Config{
	RouterConfig: routerCfg,
	Cwd:          cwd,
	SessionStore: store, // 或直接填 SessionDir: "/path/to/sessions"
	Permission:   permission.ModeSafe,
})
if err != nil {
	return err
}
defer rt.Close()

// 1. 连续多轮对话
res, err := rt.Agent.Run(ctx, runtime.RunInput{
	SessionID: "trip-plan-01",
	Blocks:    []runtime.ContentBlock{runtime.TextBlock("帮我规划 5 天京都行程")},
})

// 2. 手动触发 L2 滚动压缩（自动保留近期完整尾窗）
summary, err := rt.Agent.Compact(ctx, res.SessionID, "")

// 3. 从当前（或指定记录 ID）分叉出独立新会话
forkID, err := rt.Agent.Fork(ctx, res.SessionID, "", "")

// 4. 无损回滚到指定记录（追加 RecordRewind）
err = rt.Agent.Rewind(ctx, res.SessionID, targetRecordID)

// 5. 读取历史并还原当前有效时间线
raw, err := rt.Agent.LoadSession(ctx, res.SessionID)
effective := runtime.EffectiveRecords(raw)
```

> 使用 `harness.Open` 时，默认自动启用 `compact.ThresholdTrigger(0.80)` 与 `compact.SummaryCompactor`（使用当前 Router/Provider）。未设置 `SessionDir` / `SessionStore` 时，会话仅保存在进程内存中。

### 4.2 可替换的扩展接口

| 接口 | 默认实现 | 典型定制场景 |
| :--- | :--- | :--- |
| `runtime.SessionStore` | `session.JSONLStore`（或内存 Store） | 接入业务自有的 Postgres / SQLite / Redis / S3 存储 |
| `runtime.BlobReader`（可选） | `session.JSONLStore.ReadBlob` | 自定义存储支持大对象外置与 `recall_history` 按需水合 |
| `runtime.SessionForker`（可选） | `session.JSONLStore.Fork` | 底层存储原生高效分叉（未实现时 `Agent.Fork` 自动降级为通用拷贝） |
| `runtime.HistoryView` | `runtime.DefaultHistoryView` | 自定义消息裁剪、过滤旧思考块或适配特定模型格式 |
| `runtime.TokenEstimator` | `runtime.DefaultTokenEstimator` | 接入精确 tokenizer 或厂商 `count_tokens` 接口 |
| `runtime.CompactTrigger` | `compact.ThresholdTrigger(0.80)` | 按步数、字节数或空闲时机自定义压缩触发条件 |
| `runtime.Compactor` | `compact.SummaryCompactor` | 指定更便宜的小模型做摘要、定制 Checkpoint 模板或纯代码规则压缩 |

### 4.3 自定义压缩器示例（用便宜模型做摘要）

```go
compactor := &compact.SummaryCompactor{
	Provider:        router,
	Model:           "deepseek/deepseek-flash", // 独立指定廉价高速模型做摘要
	MaxInputChars:   120_000,
	MaxOutputTokens: 2048,
	// Prompt 留空即使用内置 6 维度通用滚动 Checkpoint 模板，也可按业务覆盖
}

rt, err := harness.Open(ctx, harness.Config{
	RouterConfig: routerCfg,
	SessionDir:   sessionDir,
	AgentOptions: []runtime.Option{
		runtime.WithCompactTrigger(compact.ThresholdTrigger(0.75)),
		runtime.WithCompactor(compactor),
	},
})
```

更完整的自定义 `CompactTrigger` + `Compactor` 可运行示例见 [`examples/custom_compactor/main.go`](../examples/custom_compactor/main.go)。

---

## 5. 宿主交互一览（CLI / TUI / ACP）

所有宿主共享同一套 `JSONLStore` 存储格式、`EffectiveRecords` 回放语义与 L1/L2/L3 压缩能力：

| 能力 | CLI 子命令 / 参数 | TUI 交互 | ACP 方法 |
| :--- | :--- | :--- | :--- |
| 列表与恢复 | `axle sessions list` / `axle -c` / `--session-id <id>` | `Ctrl+R` / `/resume` | `session/list` / `session/load` / `session/resume` |
| 查看详情 | `axle sessions show <id> [--all] [--json]` | — | `session/load`（自动回放有效历史） |
| 独立分叉 | `axle sessions fork <id> [--at <rec>]` / `axle --fork <id>` | `/fork [title]` | `_local.axle/session/fork` |
| 无损回滚 | `axle sessions rewind <id> <rec-id>` | `/rewind` | `_local.axle/session/rewind` |
| 重命名 | `axle sessions rename <id> <title>` | `/rename <title>` | — |
| 手动压缩 | — | `/compact` | `_local.axle/session/compact` |
| 修复损坏日志 | `axle sessions repair <id>` | — | — |
| 删除会话 | `axle sessions delete <id>` | — | `session/delete` |

更多宿主细节见 [CLI 使用指南](./cli.md) 与 [ACP 协议集成](./acp.md)。
