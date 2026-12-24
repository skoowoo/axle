# CLI 使用指南

`axle` 提供一套统一的单二进制命令：同一份配置（`~/.config/axle/config.toml`）、同一组 MCP Server、同一套 Agent Skills 扫描规则与同一份本地会话存储，同时服务于 **交互式 TUI**、**Headless 单次执行（`-p`）** 与 **ACP Server**。

---

## 1. 运行模式

### 交互式 TUI（默认）

```sh
axle                    # 启动新会话
axle -c                 # 继续最近一次保存的会话
axle --session-id <id>  # 打开或恢复指定会话
axle -m deepseek/deepseek-flash
```

常用快捷键与斜杠命令：

| 快捷键 / 命令 | 作用 |
| --- | --- |
| `Ctrl+K` / `/model` | 切换模型（自动持久化为 `default_model`） |
| `Ctrl+R` / `/resume` | 选择并恢复历史会话 |
| `Ctrl+T` | 展开 / 折叠思考过程 |
| `Ctrl+O` | 展开 / 折叠最近一次工具输出 |
| `Ctrl+C` | 中止当前运行 / 清空输入 / 连按两次退出 |
| `/new` | 开启新会话 |
| `/compact` | 手动压缩当前会话上下文 |
| `/reasoning` | 切换思考深度（`default` / `off` / `low` / `medium` / `high` 等） |
| `/help` / `/exit` | 查看帮助 / 退出 |

### Headless 单次执行

通过 `-p`、位置参数或管道输入触发，适合脚本与 CI：

```sh
# 文本输出（默认 readonly 权限，只打印最终回答）
axle -p "简述当前仓库的目录结构"
echo "检查 README 是否有错别字" | axle

# 结合 -c 连续多轮执行（与 TUI 共享同一份会话存储）
axle -p "先看 runtime/loop.go 的整体流程"
axle -c -p "再解释其中只读工具并发的部分"

# JSONL 事件流输出（供程序消费）
axle -p "列出所有 Go 包" --format json

# 允许编辑或执行命令
axle -p "修复单元测试并验证通过" --permission-mode bypass

# 显示推理、工具调用和 usage（输出到 stderr，不污染 stdout）
axle -p "分析并发锁竞争风险" -v

# 附带图片或不落盘
axle -p "解释这张报错截图" -i ./error.png --no-session
```

> **权限默认值差异**：交互式 TUI 默认 `safe`（只读工具及经 Shell AST 判定为纯只读的命令如 `git log` 直接放行，写入和有副作用的命令需审批）；Headless 模式默认 `readonly`（只允许只读工具与纯只读命令，拒绝任何写操作与副作用命令），需要写入时显式传 `--permission-mode bypass`。

---

## 2. 子命令一览

### `axle models`

查询所有已配置供应商的实时可用模型（支持 `--json`）：

```sh
axle models
axle models --json
```

### `axle sessions`

管理 `~/.local/share/axle/sessions` 中保存的 JSONL 会话（别名 `session`）：

```sh
axle sessions list              # 按最近更新时间倒序，展示首条消息摘要（支持 --json）
axle sessions show <id>         # 回放会话记录（支持唯一前缀匹配与 --json）
axle sessions delete <id>       # 删除会话（支持唯一前缀匹配）
```

### `axle skills`

检查当前工作区会被自动注入的 Agent Skills（别名 `skill`）。默认扫描以下目录：`<cwd>/.agents/skills`、`<cwd>/.claude/skills`、`~/.agents/skills`、`~/.claude/skills`，并可通过 `--skills-dir` 追加。

```sh
axle skills list                # 列出已发现的 skills（支持 --cwd / --skills-dir / --json）
axle skills show <name>         # 打印对应 SKILL.md 全文
```

### `axle mcp`

管理持久化在 `config.toml` 的 `[mcp_servers.*]` 配置。此处添加的 MCP Server 会在 **TUI、Headless 和 ACP** 中自动生效；单次运行也可用 `--mcp-config '{...}'` 临时追加或覆盖同名服务。

```sh
# 添加 HTTP/SSE MCP Server
axle mcp add docs --url https://mcp.example.com --header "Authorization=Bearer xxx"

# 添加 Stdio MCP Server（-- 之后为启动命令与参数）
axle mcp add fs --env "ROOT=/tmp" -- npx -y @modelcontextprotocol/server-filesystem .

# 查看已配置的 MCP Server
axle mcp list                   # 支持 --json

# 实际连接并检查暴露的工具列表
axle mcp tools                  # 检查全部服务（支持 --json）
axle mcp tools docs             # 只检查指定服务

# 移除 MCP Server
axle mcp remove docs
```

### `axle config`

查看与更新配置（API Key 会自动脱敏并标明来源 `env` 或 `config`）：

```sh
axle config path                        # 打印 config.toml 路径
axle config show                        # 查看生效配置、供应商状态与 MCP 列表
axle config set-model deepseek/deepseek-flash
```

### `axle acp`

以标准 ACP v1（Agent Client Protocol，JSON-RPC 2.0 over stdio）Server 模式运行，供 IDE 或其他 ACP 客户端拉起。会话管理、steer、挂起恢复等扩展见 [ACP 协议集成](./acp.md)。

```sh
axle acp
```

---

## 3. 配置文件示例

`~/.config/axle/config.toml`（环境变量优先级高于文件）：

```toml
default_model = "deepseek/deepseek-flash"

[deepseek]
api_key = "sk-..."

[anthropic]
api_key = "sk-ant-..."

[openai]
api_key = "sk-..."

[google]
api_key = "AIza..."

[mcp_servers.docs]
type = "http"
url = "https://mcp.example.com"

[mcp_servers.fs]
type = "stdio"
command = "npx"
args = ["-y", "@modelcontextprotocol/server-filesystem", "."]
```

常用环境变量：`DEEPSEEK_API_KEY`、`ANTHROPIC_API_KEY`、`OPENAI_API_KEY`、`GEMINI_API_KEY`、`AXLE_MODEL`、`AXLE_DATA_DIR`、`AXLE_COMPAT_BASE_URL`、`AXLE_COMPAT_API_KEY`。
