# 嵌入 Axle

Axle 的公开装配面是 `runtime.Open`。宿主提供模型、工作目录、技能、工具和会话，拿到一个可运行的 `*agent.Agent`。CLI / TUI / ACP 只是参考宿主，会额外读取 `~/.config/axle` 并扫描默认技能目录。

需要完全自己装配时，仍可直接调用低层 `agent.New`。

## 宿主需要提供什么

| 字段 | 作用 |
| --- | --- |
| `Provider` 或 `ModelConfig` | 模型路由。测试可直接注入 `Provider` |
| `Cwd` | 工作区根目录 |
| `SkillSource` | 本轮可用技能。`SKILL.md` 路径会自动加入沙箱可读范围 |
| `ExtraTools` | 宿主自己的进程内工具 |
| `SessionDir` 或 `SessionStore` | 会话持久化。都不给则本轮不落盘 |
| `Permission` | `bypass` / `safe` / `readonly` |
| `HostInstructions` | 每轮宿主指令 |
| `Sink` | 事件回调 |
| `MCPServers` | 可选 MCP |
| `HTTPClient` / `Env` | 出站 HTTP 与子进程环境 |
| `WrapFS` | 在默认本地文件系统外包一层，例如挡住宿主私有目录 |

默认行为：

- 不读取 `~/.config/axle`
- 不扫描 `~/.claude/skills` 或 `~/.agents/skills`
- 挂上内置 `read` / `glob` / `grep` / `edit` / `write` / `bash`
- 上下文达到 80% 时压缩
- 给了 `SessionDir` 就用 JSONL 会话

用完后调用 `Runtime.Close`，释放 `Open` 建立的 MCP 连接。

## 最小例子

```go
rt, err := runtime.Open(ctx, runtime.Config{
	ModelConfig: cfg, // 由宿主自己填 API Key，不要依赖 axle 独立配置
	Cwd:         cwd,
	SkillSource: hostSkills,
	ExtraTools:  hostTools,
	SessionDir:  sessionDir,
	Permission:  permission.ModeBypass,
	HostInstructions: instructions,
	Sink: agent.EventSinkFunc(func(ev agent.Event) {
		// 把事件转到宿主自己的协议
	}),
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

## 技能与工具

技能由宿主的 `SkillSource.List` 给出，每条包含 `Name`、`Description` 和 `SKILL.md` 的绝对路径。Axle 只把索引放进 prompt，真正读文件时走沙箱；`runtime.Open` 会根据这些路径放行对应目录，宿主不必再单独计算技能可读路径。

工具通过 `ExtraTools` 注入，与内置工具走同一套调度。MCP 服务器放在 `MCPServers`。

如果工作区里有宿主私有目录，用 `WrapFS` 包住默认 `FS`，在 `Resolve` / `ReadFile` / `WriteFile` / `Walk` 里拒绝这些路径。
