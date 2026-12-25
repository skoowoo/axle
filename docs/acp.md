# ACP 协议集成

`axle acp` 以 **ACP v1**（JSON-RPC 2.0，newline-delimited JSON）对外提供 Agent 能力。非 Go 业务层通过拉起该进程即可驱动会话，无需嵌入 Go SDK。

标准 ACP 客户端（如 IDE）可以使用基础对话能力。Axle 特有控制面通过官方扩展机制暴露：`_meta` 字段，以及 `_local.axle/...` 方法。扩展能力会在 `initialize` 的 `agentCapabilities._meta` 中声明。

## 启动

```sh
axle acp
```

进程从 stdin 读请求，向 stdout 写协议消息。诊断信息只应出现在 stderr。

## 标准方法

| 方法 | 说明 |
| :--- | :--- |
| `initialize` | 协商协议版本与能力。当前返回 `protocolVersion: 1` |
| `session/new` | 创建会话。支持 `cwd`、`mcpServers`、`additionalDirectories`、`systemPrompt`、`configOptions` |
| `session/load` | 加载已有会话并回放历史。`_meta.replay: false` 可关闭回放 |
| `session/resume` | 恢复会话但不回放历史 |
| `session/list` / `session/close` / `session/delete` | 列出、关闭、删除会话 |
| `session/options` | 查询会话可配置项 |
| `session/prompt` | 发送本轮输入。支持 `text`、`image`、`resource`、`resource_link` |
| `session/cancel` | 取消当前轮 |
| `session/set_mode` | 切换 `safe` / `readonly` / `bypass` |
| `session/set_config_option` | 切换 `model`、`reasoning`、`mode` |
| `session/set_model` | 兼容旧客户端的模型切换 |

`session/new` 默认权限模式为 `safe`。需要同步审批时，Agent 会回调 `session/request_permission`。

### 会话参数

标准字段优先。下列 Axle 字段放在 `_meta` 中，标准客户端可以忽略：

- `sessionId`：宿主预分配会话 ID
- `model` / `reasoning` / `permissionMode`
- `instructions`：静态指令
- `skillsDirs` / `extraAllowedDirs`
- `approvalMode`：`callback`（默认，阻塞审批）或 `suspend`（挂起后由宿主稍后恢复）
- `replay`：仅 `session/load` 使用

`session/prompt` 的 `_meta` 还可携带：

- `instructions`：本轮临时要求
- `model` / `reasoning`
- `noPersist`
- `responseFormat`：JSON Schema，或 `{ "name", "schema", "strict" }`

### 事件

`session/update` 会发送文本、思考、工具调用（含 `kind` 与可读 `title`，如 `load_skill` 显示为 `Load skill: <name>`，MCP 工具显示为 `server / tool` 或其 `Title` 注解）。若会话存在可用 Agent Skills 或 MCP Servers，`session/new` / `session/load` / `session/resume` 会在结果 `_meta` 中返回 `skills` / `mcp` 状态清单，并为 skills 推送标准 `available_commands_update`。客户端声明 `session.compaction` 或 `session.notices` 后，还会收到压缩与通知更新。用量通过 `usage_update` 发送。

完整生命周期事件同时以 `_local.axle/session/event` 通知发出，便于业务宿主消费 `step_*`、`steer`、`suspended` 等 Axle 事件。

## Axle 扩展方法

| 方法 | 说明 |
| :--- | :--- |
| `_local.axle/session/steer` | 运行中改道。参数：`sessionId`，以及 `prompt` 或 `message` |
| `_local.axle/session/follow_up` | 当前轮结束后继续追问 |
| `_local.axle/session/pending` | 查询挂起中的审批或异步工具 |
| `_local.axle/session/resume` | 恢复挂起会话。审批传 `token` + `approved`；异步工具传 `token` + `toolResult` |
| `_local.axle/session/cancel_pending` | 取消挂起动作 |
| `_local.axle/session/compact` | 手动压缩当前会话（保留近期完整尾窗，机制详见 [会话架构与长程压缩](./sessions.md)） |
| `_local.axle/session/fork` | 从当前会话（或指定 `atRecordId`）分叉出独立新会话 |
| `_local.axle/session/rewind` | 追加回滚游标将当前会话退回至 `targetRecordId` |
| `_local.axle/session/skills` | 查询当前会话发现的 Agent Skills 清单 |
| `_local.axle/session/mcp` | 查询当前会话的 MCP Server 连接状态与工具清单 |

挂起时，`session/prompt` 仍返回标准 `stopReason: "end_turn"`，并在 `_meta` 中提供：

- `local.axle/stopReason`: `suspended`
- `local.axle/suspended`: `{ token, kind, toolCall, reason, payload }`

业务自定义工具通过 `session/new.mcpServers` 注入。HTTP MCP 的 `headers` 同时接受 ACP 的 `[{name,value}]` 和对象写法。
