# Axle

**Axle** 是一个轻量、可嵌入、代码级可扩展的 Go AI Agent 运行时（Agent Harness）。  
它的核心定位是作为 **Go SDK** 嵌入你的业务应用；同时自带 CLI / TUI / ACP 作为参考实现，方便本地试用和协议对接。

## 核心特性

- **为嵌入而生**：通过 `harness.Open` 显式传入模型、工具、技能和会话；默认不读取 `~/.config/axle`，也不扫描用户主目录下的技能。
- **轻量快速**：单二进制、不依赖重型第三方 LLM SDK、启动无多余网络请求。
- **代码级可定制**：Prompt 组装、工具、权限规则、上下文压缩、会话存储、模型路由都可以直接用 Go 代码替换或扩展。
- **原生开放协议**：支持 MCP（HTTP / SSE / Stdio，直接通过代码接入）与 Agent Skills 按需加载。
- **自带参考宿主**：交互式终端（TUI）、脚本单次执行模式（`-p`）、标准 ACP（JSON-RPC 2.0）Server。

## 作为 Go SDK 嵌入

```go
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/skoowoo/axle/harness"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
)

func main() {
	rt, err := harness.Open(context.Background(), harness.Config{
		RouterConfig: provider.RouterConfig{
			DefaultModel: "deepseek/deepseek-flash",
			DeepSeek:     provider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
		},
		Cwd:        ".",
		Permission: permission.ModeBypass,
		Sink: runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventTextDelta {
				fmt.Print(ev.Delta)
			}
		}),
	})
	if err != nil {
		panic(err)
	}
	defer rt.Close()

	_, err = rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("你好，用一句话介绍你自己")},
	})
	if err != nil {
		panic(err)
	}
}
```

嵌入时由你的应用自己提供 API Key、技能和工具。完整配置见 [嵌入说明](./docs/embed.md)；需要完全从零组装时，可以直接调用底层 `runtime.New`。

## 参考宿主：CLI

```sh
go build -o axle ./cmd/axle

# 配置任意一家供应商 API Key（支持 DeepSeek / Anthropic / OpenAI / Gemini / OpenCode Go / OpenAI 兼容接口）
export DEEPSEEK_API_KEY="sk-..."

# 交互式终端（Ctrl+K 切换模型，/ 查看命令）
./axle

# 单次执行模式（默认只读权限）
./axle -p "简述当前目录的模块结构"
./axle -p "简述当前目录的模块结构" --format json

# 查看已配置供应商的实时可用模型
./axle models

# 作为标准 ACP Server 运行（stdio JSON-RPC 2.0）
./axle acp
```

CLI 会读取 `~/.config/axle/config.toml`（环境变量优先级更高）并自动扫描默认技能目录。这些行为只属于 CLI，嵌入 SDK 时不会触发。

## 文档目录

- [嵌入说明](./docs/embed.md) — 嵌入概念、集成流程、最小示例、常见装配与进阶用法
- [CLI 使用指南](./docs/cli.md) — 交互式 TUI、单次执行 `-p`、子命令与配置文件说明
- [Prompt 管理与定制](./docs/prompts.md) — 静态系统提示词分段、动态上下文注入、Prompt Cache 机制与自定义组装
- [工具注入与扩展](./docs/tools.md) — 内置工作区工具、自定义 Go 工具、同名覆盖、动态工具与 MCP 接入
- [ACP 协议集成](./docs/acp.md) — ACP v1 Server、会话生命周期与 Axle 扩展方法
- *后续规划*：`providers.md`（多模型与自定义协议）、`sessions.md`（会话持久化与自定义压缩）
