# Prompt 管理与定制

Axle 把发给模型的指令分成两类，分别放在不同位置，目的是**最大化 Prompt Cache 命中率**：

- **静态系统提示词（`SystemPrompt.StaticPrefix`）**：整个会话保持不变的内容，放进 System Prompt，跨轮次复用缓存。
- **动态上下文（`<system-reminder>`）**：每轮可能变化的内容（如本轮临时要求、记忆/RAG 召回），作为一条**不落盘的临时消息**附在请求末尾——既让模型看到，又不会把前面的 System Prompt 和历史对话缓存冲掉。

---

## 1. 静态 System Prompt 的 5 个段落

默认组装器 `prompt.DefaultComposer`（由 `harness.Open` 自动注入）会调用 `prompt.DefaultSections(state)`，按稳定度从高到低依次拼出 5 个**彼此独立**的段落，全部放入 `StaticPrefix`（哪一项有配置就生成哪一段，互不依赖）：

| 顺序 | 段落（`prompt.Sections` 字段） | 决定因素 | 说明 |
| :--- | :--- | :--- | :--- |
| 1 | `Instructions` | `WithInstructions` | 角色与静态业务指令（默认 `prompt.DefaultBaseInstructions`） |
| 2 | `Discipline` | 已注册的内置工作区工具 | 按已注册的 `read`/`glob`/`grep`/`edit`/`write`/`bash` 生成 `<workspace_discipline>`；未注册则为空 |
| 3 | `Environment` | `WithCwd` / `WithExtraWritableDirs` | 生成 `<environment>` 声明工作目录与额外目录；未配置目录则为空 |
| 4 | `Project` | `WithProjectContext` | 项目级上下文（默认在设置了 `Cwd` 时读取 `AGENTS.md` 或 `CLAUDE.md`）；传 `WithProjectContext(nil)` 可关闭 |
| 5 | `Skills` | `WithSkillSources` | 生成 `<available_skills>` 列出可用技能名称、简介与兼容性，按需通过 `load_skill`（或 `read`）加载完整 `SKILL.md`；未配置则为空 |

### 为什么动态上下文不写进 System Prompt？

大模型的前缀缓存按 `Tools → System → 历史消息` 的顺序匹配。如果每轮都在 System Prompt 里塞入不同的时间或记忆召回，排在后面的整段历史消息缓存都会全部失效。

因此 Axle 默认将 `RunInput.Reminder`（单轮临时要求）和 `WithContextSources`（动态记忆/RAG）合并为 `<system-reminder>`，只在发请求时临时挂在消息列表最后：
- **不写入会话存储**，下一轮不会残留过期提醒；
- **保护缓存前缀**：前面的 `Tools + System + 历史消息` 保持字节级一致（Anthropic 也会自动把消息缓存断点打在 `<system-reminder>` 之前）。

---

## 2. 常见使用方式

### 方式 A：设置静态角色与业务指令（最常用）

```go
// 替换默认的极简基础指令（DefaultBaseInstructions），放入 StaticPrefix 首位。
// 工具使用规范、工作目录、项目上下文和 Skills 会继续按需自动保留。
ag, _ := runtime.New(
    runtime.WithProvider(router),
    runtime.WithInstructions("你是一名 Go 代码审查助手，只指出实际 bug 与并发风险。"),
)
```

在 `harness.Config` 中对应 `Instructions`；CLI 中对应 `--system-prompt-file`。

### 方式 B：注入动态记忆与单轮临时要求

```go
// 动态记忆 / RAG / 实时状态（自动作为临时 <system-reminder> 挂在请求末尾）
ag, _ := runtime.New(
    runtime.WithProvider(router),
    runtime.WithContextSources(runtime.ContextSourceFunc(func(ctx context.Context, st runtime.ContextState) (string, error) {
        return "<memory>\n用户偏好简洁中文回答。\n</memory>", nil
    })),
)

// 单轮临时要求（仅本轮生效，不落盘，不改变 System Prompt）
_, err := ag.Run(ctx, runtime.RunInput{
    SessionID: sid,
    Blocks:    []runtime.ContentBlock{runtime.TextBlock("检查当前变更")},
    Reminder:  "本轮回答控制在 3 条以内。",
})
```

### 方式 C：关闭或自定义项目上下文（`AGENTS.md`）

```go
// 关闭自动读取磁盘上的 AGENTS.md / CLAUDE.md
runtime.WithProjectContext(nil)

// 改为从数据库或内存加载
runtime.WithProjectContext(runtime.ProjectContextFunc(func(ctx context.Context, cwd string) string {
    return "<project_context>\nRepo rules from DB...\n</project_context>"
}))
```

### 方式 D：单独修改或关闭某一段（`prompt.DefaultSections`）

不需要重写整套组装逻辑，拿到默认 5 个段落后直接改写或清空其中任意一段即可：

```go
runtime.WithPromptComposer(runtime.PromptComposerFunc(func(_ context.Context, s runtime.PromptState) (runtime.SystemPrompt, error) {
    sec := prompt.DefaultSections(s)
    sec.Discipline = "" // 仅关闭内置工具使用规范，其余段落保持不变
    return runtime.SystemPrompt{
        StaticPrefix: sec.Join(),
    }, nil
}))
```

### 方式 E：完全接管组装

如果默认分段不符合你的需求，直接传入自定义 `PromptComposer` 返回任意 `SystemPrompt` 即可。

---

## 3. Agent Skills（按需加载）

Skills 用来存放“只有特定任务才用得到”的操作指南和脚本，避免把所有说明一次性塞进 System Prompt：

```go
src := skill.NewDirSource(".agents/skills", "/path/to/shared/skills")
// 若使用 harness.Open，只需传入 SkillSource，会自动注册 load_skill 工具；
// 直接使用底层 runtime.New 时，同时注册 skill.NewToolSource(src) 即可按需暴露 load_skill：
runtime.WithSkillSources(src),
runtime.WithToolSources(skill.NewToolSource(src)),
```

启动时只把每个 `SKILL.md` 的 `name`、`description`（及可选 `compatibility`）写进 `<available_skills>` 目录；任务命中时，模型再通过 `load_skill`（或 `read`）按需读取剥离 frontmatter 后的完整正文和配套文件。也可以用 `skill.NewFSSource(embedFS, "skills")`、`skill.NewStaticSource(...)` 或宿主已筛选好的 `skill.NewPathSource(...)` 加载，无需让 Axle 自己扫描技能目录。
