# CLI 使用指南

`axle` 提供一套统一的单二进制命令：同一份配置（`~/.config/axle/config.toml`）、同一组 MCP Server、同一套 Agent Skills 扫描规则与同一份本地会话存储，同时服务于 **交互式 TUI**、**Headless 单次执行（`-p`）** 与 **ACP Server**。

---

## 1. 运行模式

### 交互式 TUI（默认）

```sh
axle                    # 启动新会话
axle -c                 # 继续最近一次保存的会话
axle --fork <id>        # 从已有会话分叉出独立新会话
axle --session-id <id>  # 打开或恢复指定会话
axle -m deepseek/deepseek-flash
```

常用快捷键与斜杠命令：

| 快捷键 / 命令 | 作用 |
| --- | --- |
| `Ctrl+K` / `/model` | 切换模型（自动持久化为 `default_model`） |
| `/skills` | 浏览并选用当前工作区已发现的 Agent Skills（支持 `/skills <name>` 查看详情） |
| `/mcp` | 查看已配置的 MCP Server 状态、工具与能力（支持 `/mcp <server>` 查看详情） |
| `Ctrl+R` / `/resume` | 选择并恢复历史会话 |
| `/fork [title]` | 从当前会话分叉出独立新会话并切换过去 |
| `/rewind` | 交互选择历史轮次并无损回滚当前会话 |
| `/rename <title>` | 重命名当前会话标题 |
| `Ctrl+T` | 展开 / 折叠思考过程 |
| `Ctrl+O` | 展开 / 折叠最近一次工具输出 |
| `Ctrl+C` | 中止当前运行 / 清空输入 / 连按两次退出 |
| `/new` | 开启新会话 |
| `/permissions` | 查看当前生效的 `agsh` 安全策略与会话放行规则 |
| `/compact` | 手动压缩当前会话上下文 |
| `/reasoning` | 切换思考深度（`default` / `off` / `low` / `medium` / `high` 等） |
| `/help` / `/exit` | 查看帮助 / 退出 |

> **运行中交互**：Agent 执行期间输入框保持可用，输入文字并回车会通过 `Steer` 在下一个工具边界立即纠偏。审批卡片支持 `[y]` 单次放行、`[a]` 会话内直接注入 `agsh` 引擎放行、`[p]` 永久写入当前 `agsh.json`（`.axle/agsh.json` 或 `~/.config/axle/agsh.json`）、`[r]` 拒绝并附带反馈、`[n/Esc]` 直接拒绝（高危命令如 `git reset --hard`、`git restore .`、`rm -rf` 仅允许单次放行）。

### Headless 单次执行

通过 `-p`、位置参数或管道输入触发，适合脚本与 CI：

```sh
# 文本输出（只打印最终回答到 stdout）
axle -p "简述当前仓库的目录结构"
echo "检查 README 是否有错别字" | axle

# 结合 -c 连续多轮执行（与 TUI 共享同一份会话存储）
axle -p "先看 runtime/loop.go 的整体流程"
axle -c -p "再解释其中只读工具并发的部分"

# JSONL 事件流输出（供程序消费）
axle -p "列出所有 Go 包" --format json

# 默认在 agsh 防护边界内直接自治执行（允许工作区读写与非破坏性命令，硬拦截 destructive/越界/密钥泄露）
axle -p "修复单元测试并验证通过"

# 使用自定义 agsh 策略文件精确声明 path / command / env / sandbox 边界
axle -p "检查当前仓库并提交变更" --shell-config .axle/agsh.json

# 分级输出执行过程到 stderr（stdout 始终仅保留最终答案，方便管道/重定向）：
axle -p "分析并发锁竞争风险" -v     # 阶段旁白 + 只读探索折叠 + 变更工具 + 耗时与 usage
axle -p "分析并发锁竞争风险" -vv    # 展开全部工具明细（含字节数）+ 每步思考耗时摘要
axle -p "分析并发锁竞争风险" -vvv   # 完整原始 [thinking] 流 + 原始工具 JSON 参数

# 附带图片或不落盘
axle -p "解释这张报错截图" -i ./error.png --no-session
```

> **统一 `agsh` 声明式安全边界**：CLI 按优先级自动加载专属策略文件：`--shell-config <path>` → `<cwd>/.axle/agsh.json`（项目级标准配置）→ `~/.config/axle/agsh.json`（用户级兜底），统一约束 `read`/`edit`/`write` 与 `bash` 的 path、command、env 与 OS sandbox 边界（且默认禁止 agent 修改 `.axle/agsh.json` 自身）。若均不存在，TUI、Headless 与 ACP 共享同一套内置通用 Agent 安全基线（开箱即用）：
> - **工作区内自由执行**：工作区读写、构建/测试、脚本解释器、网络请求与单文件 `rm` 默认放行；
> - **系统级硬底线（Deny）**：OS Sandbox 锁死工作区外写入（自动放行系统缓存目录）、禁止 `sudo`/`rm -rf /`/`.git/hooks`/`.git/config`/`.axle/agsh.json` 写入，自动拦截敏感文件读取与敏感环境变量泄露；
> - **高影响操作确认（Ask）**：`rm -rf`、`git reset --hard`、`git push`、`npm/cargo/docker publish` 等在 TUI 弹审批卡片、在 Headless 自动 fail-closed 绝不挂起。完整权限模型与 SDK 接入见 [权限、审批与安全边界](./permissions.md)。

---

## 2. 子命令一览

### `axle models`

查询所有已配置供应商的实时可用模型（支持 `--json`；内置供应商列表、默认模型与路由规则见 [多模型路由与自定义协议](./providers.md)）：

```sh
axle models
axle models --json
```

### `axle sessions`

管理 `~/.local/share/axle/sessions` 中保存的线性 JSONL 会话（含 `blobs/` 大对象外置与自愈 `index.json`，架构与三层压缩机制详见 [会话架构与长程压缩](./sessions.md)，别名 `session`）：

```sh
axle sessions list                   # 默认取最近 N 条并按时间正序输出（最新在最下方），展示标题/摘要、轮数、体积与 cwd（支持 --cwd / -n / --json）
axle sessions show <id>              # 回放有效会话记录（支持唯一前缀匹配、--all 查看含回滚原日志、--json）
axle sessions fork <id> [--at <rec>] # 从指定会话（或记录点）派生独立新会话
axle sessions rename <id> <title>    # 设置会话标题
axle sessions rewind <id> <rec-id>   # 追加回滚游标至指定记录
axle sessions repair <id>            # 清理损坏的 JSONL 行并重建索引
axle sessions delete <id>            # 删除会话（支持唯一前缀匹配）
```

### `axle skills`

检查当前工作区会被自动注入的 Agent Skills（别名 `skill`）。默认扫描顺序为：`--skills-dir` 显式传入目录 → `<cwd>/.agents/skills` → `<cwd>/.claude/skills` → `~/.agents/skills` → `~/.claude/skills`（同名按先找到者生效）。

```sh
axle skills list                     # 按来源分组列出 skills（支持 -v / --cwd / --skills-dir / --json）
axle skills show <name> [rel-path]   # 格式化查看 SKILL.md 或配套资源文件（--raw 输出原文）
axle skills validate                 # 按 Agent Skills 规范校验所有 SKILL.md（含损坏文件，支持 --json）
```

### `axle mcp`

管理持久化在 `config.toml` 的 `[mcp_servers.*]` 配置。此处添加的 MCP Server 会在 **TUI、Headless 和 ACP** 中自动生效；单次运行也可用 `--mcp-config '{...}'` 临时追加或覆盖同名服务。

```sh
# 添加 HTTP/SSE MCP Server（默认 type=auto，支持 --type auto/http/sse、--allow-tool、--deny-tool、--timeout）
axle mcp add docs --url https://mcp.example.com --header "Authorization=Bearer xxx"

# 添加 Stdio MCP Server（-- 之后为启动命令与参数）
axle mcp add fs --env "ROOT=/tmp" -- npx -y @modelcontextprotocol/server-filesystem .

# 查看已配置的 MCP Server（支持 -v / --json）
axle mcp list

# 并发探测全部 MCP Server 的连通性、延迟与能力（支持 --json）
axle mcp status

# 实际连接并按 server 分组检查暴露的工具、资源与提示模板（支持 -v / --json，单台离线不中断）
axle mcp tools [server]
axle mcp resources [server]
axle mcp prompts [server]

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

`~/.config/axle/config.toml`（可直接从仓库根目录的 [config.toml.example](../config.toml.example) 复制修改，环境变量优先级高于文件）：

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

[opencode-go]
api_key = "sk-..."

[mcp_servers.docs]
type = "http"
url = "https://mcp.example.com"

[mcp_servers.fs]
type = "stdio"
command = "npx"
args = ["-y", "@modelcontextprotocol/server-filesystem", "."]
```

常用环境变量：`DEEPSEEK_API_KEY`、`ANTHROPIC_API_KEY`、`OPENAI_API_KEY`、`GEMINI_API_KEY`、`OPENCODE_API_KEY`、`AXLE_MODEL`、`AXLE_DATA_DIR`、`AXLE_COMPAT_BASE_URL`、`AXLE_COMPAT_API_KEY`。
