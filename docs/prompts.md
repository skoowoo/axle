# Prompt 管理与定制

Axle 将 System Prompt 划分为 **稳定前缀** 与 **动态后缀** 两个区域，在保证高可定制性的同时，最大化 Anthropic / DeepSeek / OpenAI / Gemini 的 Prompt Caching 命中率。

---

## 1. 双区结构（Prompt Cache 友好）

`agent.SystemPrompt` 包含两个字段：

```go
type SystemPrompt struct {
    StaticPrefix  string // 跨轮次稳定内容（自动标记缓存断点）
    DynamicSuffix string // 每轮可能变化的内容（放在缓存断点之后）
}
```

使用默认组装器 `agent.DefaultPromptComposer` 时，各段内容按固定顺序拼装：

| 区域 | 段落 | 来源 | 说明 |
| :--- | :--- | :--- | :--- |
| **`StaticPrefix`** | 1. 基础指令 | `WithBaseInstructions`（默认 `agent.DefaultBaseInstructions`） | `ReplaceBase=true` 时跳过 |
| | 2. 工作区工具纪律 | `agent.DefaultWorkspaceDiscipline` | **仅当注册了内置文件/shell 工具**且 `ReplaceBase=false` 时自动注入 |
| | 3. 项目上下文 | `WithProjectContext`（默认读取 `cwd` 下的 `AGENTS.md` 或 `CLAUDE.md`） | 传 `WithProjectContext(nil)` 可关闭 |
| | 4. Skills 索引 | `WithSkillSource` | 仅注入 `name`、`path`、`description`（懒加载，按需读取 `SKILL.md`） |
| **`DynamicSuffix`** | 5. 工作目录声明 | `WithCwd` / `WithExtraAllowedDirs` | 仅在设置了 `cwd` 时注入 |
| | 6. 宿主指令 | `WithHostInstructions` 或每轮 `RunInput.HostInstructions` | 适合每轮动态变化的业务指令 |

> 如果你构建的是纯业务 Agent（未注册 `read`/`edit`/`write`/`glob`/`grep`/`bash`），Axle **不会**注入无关的文件工具纪律。

---

## 2. 常见使用方式

### 方式 A：追加或替换指令（最常用）

```go
// 保留默认基础指令，追加宿主/业务说明（推荐）
ag, _ := agent.New(
    agent.WithProvider(router),
    agent.WithHostInstructions("你是一名 Go 代码审查助手，只指出实际 bug 与并发风险。", false),
)

// 完全替换默认基础指令与工具纪律
ag, _ := agent.New(
    agent.WithProvider(router),
    agent.WithHostInstructions("你只输出 JSON。", true),
)
```

CLI 对应参数：
- `--append-system-prompt-file <path>`：追加宿主指令（保留默认基础指令）。
- `--system-prompt-file <path>`：完全替换基础指令。

### 方式 B：按轮动态更新指令（无需重建 Agent）

在多轮对话或长连接宿主（如 ACP）中，可在每轮 `RunInput` 单独覆盖本轮的宿主指令：

```go
replace := false
_, err := ag.Run(ctx, agent.RunInput{
    SessionID:        sid,
    Blocks:           []agent.ContentBlock{agent.TextBlock("检查当前变更")},
    HostInstructions: "本轮任务仅输出 3 条以内要点。",
    ReplaceBase:      &replace,
})
```

ACP 协议中同样支持在 `session/new`、`session/load` 与 `session/prompt` 的 `_meta.instructions` / `_meta.replaceBase` 中传入。

### 方式 C：关闭或自定义项目上下文（`AGENTS.md`）

默认会自动读取 `cwd` 下的 `AGENTS.md` 或 `CLAUDE.md`。在无磁盘/纯内存/多租户服务端场景下，可以关闭或替换为自定义来源：

```go
// 彻底关闭磁盘读取
agent.WithProjectContext(nil)

// 从数据库或内存注入项目上下文
agent.WithProjectContext(agent.ProjectContextFunc(func(ctx context.Context, cwd string) string {
    return "<project_context>\nRepo rules from DB...\n</project_context>"
}))
```

### 方式 D：包裹默认组装器（Decorator 模式）

`agent.DefaultPromptComposer` 是公开的纯函数（无隐式磁盘 IO）。你可以直接包裹它来扩展，而无需重写整套逻辑：

```go
agent.WithPromptComposer(agent.PromptComposerFunc(func(ctx context.Context, s agent.PromptState) (agent.SystemPrompt, error) {
    sp, err := agent.DefaultPromptComposer(ctx, s)
    if err != nil {
        return sp, err
    }
    // 把动态时间放在 DynamicSuffix，不破坏 StaticPrefix 缓存
    sp.DynamicSuffix += "\n\nCurrent time: " + time.Now().Format(time.RFC3339)
    return sp, nil
}))
```

### 方式 E：完全接管组装

如果默认分层不适合你的场景，直接传入自定义 `PromptComposer` 即可完全掌控 `StaticPrefix` 和 `DynamicSuffix` 的生成逻辑；`PromptState` 中会提供 `Tools`、`Skills`、`ProjectContext`、`Cwd` 与 `Meta` 供任意组合。

---

## 3. Agent Skills（按需加载）

Skills 用于存放“做特定任务才需要”的指令与脚本，避免撑爆常驻 System Prompt：

```go
agent.WithSkillSource(
    skills.NewDirSource(".agents/skills", "/path/to/shared/skills"),
)
```

启动时只将每个 `SKILL.md` 的 frontmatter（`name` / `description`）注入 `StaticPrefix`；当任务匹配时，模型再按需读取完整 `SKILL.md`。你也可以实现 `agent.SkillSource` 接口，从 `embed.FS` 或数据库提供 Skills。
