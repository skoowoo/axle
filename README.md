# Axle

**Axle** 是一个轻量、可集成、代码级可扩展的 Go AI Agent Harness。  
核心用法是作为 **Go SDK** 嵌入宿主应用。CLI / TUI / ACP 作为参考宿主保留，方便本地试用和协议对接。

## 核心特性

- **面向集成**：`runtime.Open` 由宿主提供模型、技能、工具、会话和事件，不读取独立配置、不扫描家目录技能。
- **轻量**：单二进制、零重型 LLM SDK 依赖、毫秒级启动。
- **代码级可定制**：Prompt 组装、工具注入、上下文压缩、权限审批、会话存储、模型路由均可直接用 Go 代码替换或包裹默认实现。
- **开放协议**：原生支持 MCP（HTTP/SSE 与 Stdio，纯内存注入）与 Agent Skills 懒加载。
- **参考宿主**：交互式终端（Inline TUI）、Headless 单次模式（`-p`）、标准 ACP（JSON-RPC 2.0）Server。

## 作为 Go SDK 嵌入

```go
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/config"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

func main() {
	cfg := config.Config{DefaultModel: "deepseek/deepseek-flash"}
	cfg.DeepSeek.APIKey = os.Getenv("DEEPSEEK_API_KEY")

	rt, err := runtime.Open(context.Background(), runtime.Config{
		ModelConfig: cfg,
		Cwd:         ".",
		Permission:  permission.ModeBypass,
		Sink: agent.EventSinkFunc(func(ev agent.Event) {
			if ev.Type == agent.EventTextDelta {
				fmt.Print(ev.Delta)
			}
		}),
	})
	if err != nil {
		panic(err)
	}
	defer rt.Close()

	_, err = rt.Agent.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("你好，用一句话介绍你自己")},
	})
	if err != nil {
		panic(err)
	}
}
```

宿主自己提供 API Key、技能和工具。`runtime.Open` 默认不读 `~/.config/axle`，也不扫描 `~/.claude/skills`。完整字段见 [嵌入说明](./docs/embed.md)。需要完全自己装配时，仍可直接调用 `agent.New`。

## 参考宿主：CLI

```sh
go build -o axle ./cmd/axle

# 配置任意一家供应商 API Key（支持 DeepSeek / Anthropic / OpenAI / Gemini / OpenAI-Compat）
export DEEPSEEK_API_KEY="sk-..."

# 交互式终端（Ctrl+K 切换模型，/ 查看命令）
./axle

# Headless 单次执行（默认只读模式）
./axle -p "简述当前目录的模块结构"
./axle -p "简述当前目录的模块结构" --format json

# 查看已配置供应商的实时可用模型
./axle models

# 作为标准 ACP Server 运行（stdio JSON-RPC 2.0）
./axle acp
```

CLI 会读取 `~/.config/axle/config.toml`（环境变量优先级高于配置文件），并扫描默认技能目录。这些只属于参考宿主，嵌入时由宿主自己提供。

## 文档目录

- [嵌入说明](./docs/embed.md) — `runtime.Open` 需要宿主提供什么，技能和工具怎么注入
- [CLI 使用指南](./docs/cli.md) — 交互式 TUI、Headless `-p`、`sessions` / `skills` / `mcp` / `config` / `models` / `acp` 命令与配置
- [Prompt 管理与定制](./docs/prompts.md) — 双区缓存布局、默认组装规则、项目上下文、Skills 与自定义 `PromptComposer`
- [工具注入与扩展](./docs/tools.md) — 内置工具、`NewFuncTool` 泛型注册、同名覆盖、动态 `ToolProvider` 与 MCP
- *后续规划*：`providers.md`（多模型与自定义协议）、`sessions.md`（会话持久化与自定义压缩）、`acp.md`（ACP 协议集成）
