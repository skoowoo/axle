# Axle

**Axle** 是一个轻量、可嵌入、代码级可扩展的 Go AI Agent 运行时（Agent Harness）。  
它的核心定位是作为 **Go SDK** 嵌入你的业务应用；同时自带 CLI / TUI / ACP 作为参考实现，方便本地试用和协议对接。

## 核心特性

- **为嵌入而生**：通过 `harness.Open` 显式传入模型、工具、技能和会话；默认不读取 `~/.config/axle`，也不扫描用户主目录下的技能。
- **轻量快速**：单二进制、不依赖重型第三方 LLM SDK、启动无多余网络请求。
- **代码级可定制**：Prompt 组装、工具、权限规则、上下文压缩、会话存储、模型路由都可以直接用 Go 代码替换或扩展。
- **原生开放协议**：支持 MCP（HTTP / SSE / Stdio，直接通过代码接入）与 Agent Skills 按需加载。
- **长程会话与分层压缩**：线性追加 JSONL + 内容寻址 `blobs/` + 自愈索引，支持无损回滚（Rewind）、独立分叉（Fork）与 L1/L2/L3 渐进压缩及历史回溯。
- **自带参考宿主**：交互式终端（TUI）、脚本单次执行模式（`-p`）、标准 ACP（JSON-RPC 2.0）Server。

## 架构概览

```text
┌─────────────────────────────────────────────────────────────────┐
│ Surfaces                                                        │
│   CLI · TUI · ACP · Go SDK                                      │
└────────────────────────────────┬────────────────────────────────┘
                                 │
                                 ▼
┌─────────────────────────────────────────────────────────────────┐
│ Harness                                                         │
└────────────────────────────────┬────────────────────────────────┘
                                 │
                                 ▼
┌─────────────────────────────────────────────────────────────────┐
│ Core Runtime                                                    │
│   Agent Loop · Events · Interceptors                            │
└─────────┬──────────────────────┬──────────────────────┬─────────┘
          │                      │                      │
          ▼                      ▼                      ▼
┌───────────────────┐  ┌───────────────────┐  ┌───────────────────┐
│ Capabilities      │  │ Safety            │  │ Context           │
│   LLM Providers   │  │   Permission      │  │   Prompt          │
│   Tools           │  │   FS / Exec       │  │   Session         │
│   MCP             │  │   agsh            │  │                   │
│   Skills          │  │                   │  │                   │
└───────────────────┘  └───────────────────┘  └───────────────────┘
```

- `runtime/` 是零 UI/CLI 依赖的纯编排内核，`harness/` 将其与默认实现装配为可嵌入 SDK，`cli/`、`tui/`、`acp/` 仅作为参考宿主隔离本地配置与目录扫描。
- 文件类内置工具（`read`/`glob`/`grep`/`edit`/`write`）基于 `workspace.FS` 原生执行，`bash` 工具运行在 `agsh/` 沙箱解释器中，两者通过 `agsh.PathGuard` 与 `permission/` 共享同一套安全边界。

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
	h, err := harness.Open(context.Background(), harness.Config{
		RouterConfig: provider.RouterConfig{
			DefaultModel: "deepseek/deepseek-flash",
			DeepSeek:     provider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
		},
		Cwd:            ".",
		PermissionMode: permission.ModeBypass,
		Sink: runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventTextDelta {
				fmt.Print(ev.Delta)
			}
		}),
	})
	if err != nil {
		panic(err)
	}
	defer h.Close()

	_, err = h.Agent.Run(context.Background(), runtime.RunInput{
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
- [会话架构与长程压缩](./docs/sessions.md) — JSONL + Blob 存储、无损回滚与分叉、L1/L2/L3 分层压缩与自定义扩展
- [多模型路由与自定义协议](./docs/providers.md) — 内置供应商、模型路由与别名、跨协议能力归一化、动态凭据与自定义 `WireCodec`
- [ACP 协议集成](./docs/acp.md) — ACP v1 Server、会话生命周期与 Axle 扩展方法
