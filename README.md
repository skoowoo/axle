# Axle

**Axle** 是一个轻量、可集成、代码级可扩展的 Go AI Agent Harness。  
既可以作为单二进制 **CLI / ACP Server** 直接使用，也可以作为零 UI 依赖的 **Go SDK** 嵌入你的应用。

## 核心特性

- **轻量**：单二进制、零重型 LLM SDK 依赖、毫秒级启动。
- **多形态**：交互式终端（Inline TUI）、Headless 单次模式（`-p`）、标准 ACP（JSON-RPC 2.0）Server、嵌入式 Go SDK。
- **代码级可定制**：Prompt 组装、工具注入、上下文压缩、权限审批、会话存储、模型路由均可直接用 Go 代码替换或包裹默认实现。
- **开放协议**：原生支持 MCP（HTTP/SSE 与 Stdio，纯内存注入）与 Agent Skills 懒加载。

## 快速开始

### 1. 构建与运行 CLI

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

配置文件路径：`~/.config/axle/config.toml`（环境变量优先级高于配置文件）。

### 2. 作为 Go SDK 嵌入

```go
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/provider"
)

func main() {
	router := provider.NewRouter("deepseek",
		provider.NewDeepSeek(provider.DeepSeekConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")}),
	)

	ag, err := agent.New(
		agent.WithProvider(router),
		agent.WithModel("deepseek/deepseek-flash"),
		agent.WithEventSink(agent.EventSinkFunc(func(ev agent.Event) {
			if ev.Type == agent.EventTextDelta {
				fmt.Print(ev.Delta)
			}
		})),
	)
	if err != nil {
		panic(err)
	}

	_, err = ag.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("你好，用一句话介绍你自己")},
	})
	if err != nil {
		panic(err)
	}
}
```

## 文档目录

- [CLI 使用指南](./docs/cli.md) — 交互式 TUI、Headless `-p`、`sessions` / `skills` / `mcp` / `config` / `models` / `acp` 命令与配置
- [Prompt 管理与定制](./docs/prompts.md) — 双区缓存布局、默认组装规则、项目上下文、Skills 与自定义 `PromptComposer`
- [工具注入与扩展](./docs/tools.md) — 内置工具、`NewFuncTool` 泛型注册、同名覆盖、动态 `ToolProvider` 与 MCP
- *后续规划*：`providers.md`（多模型与自定义协议）、`sessions.md`（会话持久化与自定义压缩）、`acp.md`（ACP 协议集成）
