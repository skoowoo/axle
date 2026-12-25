# 多模型路由与自定义协议

Axle 不依赖重型第三方 LLM SDK，而是通过**零外部依赖的统一 HTTP / SSE 传输层 + 可插拔协议编解码器（`WireCodec`）**同时驱动多家模型供应商，并支持在 Go SDK 中以极少代码接入任意 OpenAI 兼容网关、动态凭据源或全新私有协议。

---

## 1. 架构概览

```text
Agent (runtime.ModelRequest)
  └── provider.Router            # 解析 "provider/model" 或别名，分发到目标 Provider
        └── provider.HTTPProvider # 共享连接池、超时/代理、鉴权、HTTP 错误归类、模型目录发现
              ├── AuthProvider    # 凭据注入（Bearer / Header / 动态 OAuth / KMS）
              └── WireCodec       # 协议编解码（OpenAI 方言 / Anthropic / Gemini / OpenCode Go / 自定义）
```

核心设计边界：

- **共享传输层与连接池**：`BuildRouter` 为全部内置供应商共享同一个 `*http.Client`（也可通过 `RouterConfig.HTTPClient` 注入自定义客户端）。默认连接参数：`ResponseHeaderTimeout: 180s`（适配长推理首字节等待）、`TLSHandshakeTimeout: 15s`、`IdleConnTimeout: 90s`，并自动遵循 `HTTP_PROXY` / `HTTPS_PROXY` 系统代理。
- **配置与协议解耦**：官方供应商在 CLI 配置与环境变量中仅暴露 `api_key`（内置官方端点地址），仅 `[compat]` 与 Go SDK 编程接口支持自定义 `BaseURL`。
- **冷启动零网络请求**：启动时上下文窗口等元数据来自内存中的静态预设，不会阻塞发请求拉模型列表。

---

## 2. 内置供应商一览

内置供应商按默认推导优先级排列（`provider.BuiltinProviders()`）：

| Provider ID | 协议族 | 默认模型 | 环境变量 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| `deepseek` | OpenAI 方言（`DialectDeepSeek`） | `deepseek-flash` | `DEEPSEEK_API_KEY` | 支持 `thinking` 开关、`reasoning_effort`、工具轮次 `reasoning_content` 回传与 `<think>` 标签拆离 |
| `anthropic` | Anthropic Messages API | `claude-sonnet-4-5` | `ANTHROPIC_API_KEY` | 原生 `cache_control` 断点、`thinking.budget_tokens`、`output_config.format`（`json_schema`） |
| `openai` | OpenAI Chat Completions | `gpt-5` | `OPENAI_API_KEY` | `max_completion_tokens`、`reasoning_effort`、原生 `json_schema` 结构化输出 |
| `google` | Gemini `streamGenerateContent` | `gemini-2.5-pro` | `GEMINI_API_KEY` | 原生 `thinkingConfig`、`responseSchema` 清洗、SSE 流式解码 |
| `opencode-go` | OpenCode Go 网关 | `kimi-k3` | `OPENCODE_API_KEY` | 订阅制统一网关（Kimi / GLM / MiniMax / Qwen 等），自动附加 `x-opencode-session` 与 `User-Agent`，通过 `/v1/models` 发现模型与上下文窗口 |
| `compat` | 任意 OpenAI 兼容接口 | `default`（可配置） | `AXLE_COMPAT_BASE_URL`、`AXLE_COMPAT_API_KEY` | 适配 Ollama、vLLM、LiteLLM、OneAPI 或企业内部网关；只要配置 `base_url` 即生效（`api_key` 可选） |

### 2.1 Go SDK 配置

```go
cfg := provider.RouterConfig{
	DefaultModel: "deepseek/deepseek-flash",
	DeepSeek:     provider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
	Anthropic:    provider.EndpointConfig{APIKey: os.Getenv("ANTHROPIC_API_KEY")},
	OpenCodeGo:   provider.EndpointConfig{APIKey: os.Getenv("OPENCODE_API_KEY")},
	Compat: provider.EndpointConfig{
		BaseURL: "http://localhost:11434/v1",
		Model:   "qwen2.5-coder:32b",
	},
}

// 可选：仅用进程环境变量补齐尚未显式设置的空字段（不读取 ~/.config/axle）
cfg = cfg.WithEnv()

router := provider.BuildRouter(cfg)
```

传入 `harness.Open` 时直接把 `cfg` 赋给 `harness.Config.RouterConfig` 即可；若未显式设置 `DefaultModel`，`InferDefaultModel()` 会按上表顺序选取第一个已配置供应商的默认模型。

### 2.2 CLI 配置（`~/.config/axle/config.toml`）

可从仓库根目录的 [config.toml.example](../config.toml.example) 复制使用；CLI 加载时会以 `OverlayEnv` 让同名环境变量覆盖配置文件中的值（`AXLE_MODEL` 覆盖 `default_model`）。

---

## 3. 路由、别名与模型发现

### 3.1 模型寻址与别名

所有模型标识符统一使用 `"<provider>/<model>"` 格式；省略前缀时路由到 `Router` 的默认供应商。宿主可以注册自定义供应商或声明语义别名：

```go
router := provider.BuildRouter(cfg)
router.Alias("fast", "deepseek/deepseek-flash")
router.Alias("smart", "anthropic/claude-opus-4-5")
router.Alias("local", "compat/qwen2.5-coder:32b")

// 后续 RunInput.Model 直接传 "fast" / "smart" / "local" 即可
```

### 3.2 静态预设 vs 实时发现

`HTTPProvider` 与 `Router` 将**静态元数据查询**和**实时网络探测**明确分开：

| 方法 | 是否发网络请求 | 失败行为 | 适用场景 |
| :--- | :--- | :--- | :--- |
| `Router.LookupPresetModel(spec)` | 否 | 未命中返回 `false` | `harness.Open` 启动时零延迟确定上下文窗口 |
| `Router.ListModels(ctx)` | 是（并发） | 单家失败自动回退该家静态预设 | TUI 模型选择器（`/model`、`Ctrl+K`），保证不中断 |
| `Router.ListModelsReport(ctx)` | 是（并发） | 返回合并模型列表 + 按供应商记录的错误表 | `axle models` 诊断、健康检查与运维提示 |
| `HTTPProvider.FetchModels(ctx)` | 是（5s 超时） | 直接返回 `*provider.APIError` | 精确探测单家 API Key 与连通性 |

实时发现返回的模型会自动与静态预设合并（补齐 `Label`、`ContextWindow`、`Vision`、`Reasoning`）。

---

## 4. 跨协议能力归一化

### 4.1 思考深度（`runtime.ReasoningEffort`）

运行时提供统一档位：`default`、`off`、`minimal`、`low`、`medium`、`high`、`xhigh`、`max`，由各家 Codec 自动翻译：

- **OpenAI**：映射为 `reasoning_effort`（`low` / `medium` / `high`）。
- **DeepSeek**：发送 `thinking: {"type": "enabled" | "disabled"}` 与 `reasoning_effort`，在工具调用轮次自动回传 `reasoning_content`，并支持将混在正文中的 `<think>...</think>` 流式拆离为 `EventThoughtDelta`。
- **Anthropic**：映射为 `thinking: {"type": "enabled", "budget_tokens": ...}`，并在 `max_tokens <= budget_tokens` 时自动抬升 `max_tokens`。
- **Gemini**：映射为 `generationConfig.thinkingConfig`（`thinkingBudget` + `includeThoughts`）。
- **OpenCode Go / Compat**：自动启用 `<think>` 标签流式拆离，兼容各类开源推理模型输出。

### 4.2 Prompt Cache 与 Token 统计

- **Anthropic**：自动在 `system` 静态前缀、最后一个工具定义，以及 `<system-reminder>` 之前的最近历史消息上打 `cache_control: {"type": "ephemeral"}` 断点。
- **OpenAI / DeepSeek / Gemini**：依靠 Axle 静态 System Prefix + 尾部临时 `<system-reminder>` 的请求结构（详见 [Prompt 管理](./prompts.md)）自然命中服务端前缀缓存。
- **用量归一化**：全部内置供应商都将 `Usage.InputTokens` 归一化为包含缓存读写的总输入 Token，`Usage.PromptTokens()` 避免重复累加 `CacheReadTokens` / `CacheWriteTokens`。

### 4.3 结构化输出（`runtime.ResponseFormat`）

配合 `runtime.RunTyped[T]` 或 `ModelRequest.ResponseFormat` 使用时：

- **OpenAI**：原生 `response_format: { type: "json_schema", json_schema: { name, schema, strict } }`。
- **Anthropic**：原生 `output_config: { format: { type: "json_schema", schema } }`（自动补全 `additionalProperties: false`）。
- **Gemini**：`generationConfig.responseMimeType = "application/json"` + 自动清洗为 Gemini 子集的 `responseSchema`。
- **DeepSeek / OpenCode Go / Compat**：自动降级为 `response_format: { type: "json_object" }`，并由 `RunTyped` 做严格解码与错误回灌重试。

### 4.4 统一错误分类（`provider.APIError`）

HTTP 4xx/5xx、网络中断与鉴权缺失都会归一化为 `*provider.APIError`：

| `ErrorKind` | 触发条件 | 运行时行为 |
| :--- | :--- | :--- |
| `ErrAuth` | 缺少 API Key 或 HTTP 401/403 | 立即失败，不重试 |
| `ErrRateLimit` | HTTP 429 | `Retryable() == true`，指数退避重试 |
| `ErrServer` / `ErrNetwork` | HTTP 5xx 或连接/读取失败 | `Retryable() == true`，在尚未向调用方产出任何事件前自动重试 |
| `ErrContextOverflow` | HTTP 400/422 且响应体命中上下文超长特征 | `IsContextOverflow() == true`，触发被动 L2 `forceCompact` 后自动重试本步 |
| `ErrBadRequest` | 其余 HTTP 400/422 | 立即失败，返回原始错误信息 |

宿主可用 `provider.IsErrorKind(err, provider.ErrRateLimit)` 精确判断错误类型。

---

## 5. 接入自定义端点与自定义协议

### 5.1 方式 A：接入任意 OpenAI 兼容网关（`NewOpenAICompat`）

适合 Ollama、vLLM、LiteLLM、Azure/企业代理等，可按需微调 `OpenAIDialect` 并注册到 `Router`：

```go
local := provider.NewOpenAICompat(provider.OpenAICompatConfig{
	ProviderID:   "ollama",
	BaseURL:      "http://localhost:11434/v1",
	DefaultModel: "qwen2.5-coder:32b",
	Dialect: &provider.OpenAIDialect{
		Path:               "/chat/completions",
		MaxTokensField:     "max_tokens",
		IncludeStreamUsage: true,
		SplitThinkTags:     true,
		SupportsJSONSchema: true,
	},
})

router := provider.BuildRouter(cfg)
router.Register(local)
// 之后即可使用 "ollama/qwen2.5-coder:32b"
```

### 5.2 方式 B：动态凭据注入（OAuth2 / KMS / 租户 Token）

通过 `provider.AuthFunc` 在每次请求发出前动态签名或刷新短期 Token，无需重启 Agent：

```go
corpGateway := provider.NewHTTPProvider(provider.HTTPConfig{
	ID:           "corp",
	BaseURL:      "https://llm-gateway.internal/v1",
	DefaultModel: "corp-coder-v1",
	Auth: provider.AuthFunc(func(ctx context.Context, req *http.Request) error {
		tok, err := tokenManager.GetToken(ctx)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Tenant-ID", tenantID)
		return nil
	}),
	Codec: provider.OpenAICodec{Dialect: provider.DialectOpenAI},
})
```

### 5.3 方式 C：接入全新私有协议（`WireCodec` 或 `runtime.Provider`）

- **基于 HTTP/SSE 的新协议**：只需实现 2 个方法的 `provider.WireCodec`（`EncodeRequest` / `DecodeStream`）和可选的 `provider.ModelListCodec`（`EncodeListModels` / `DecodeListModels`），交给 `provider.NewHTTPProvider(spec)` 即可直接复用连接池、代理、超时、鉴权、模型合并与错误归类。
- **非 HTTP 协议（gRPC / 本地 CGo / 测试 Mock）**：直接实现 3 个方法的 `runtime.Provider`（`ID`、`Stream`、`ListModels`），通过 `harness.Config.Provider` 或 `runtime.WithProvider` 注入。
- **请求级拦截与观测**：无需改写 Provider，直接传入 `runtime.WithModelInterceptors` 即可在 `Provider.Stream` 外层实现日志审计、多供应商自动降级（Fallback）、限流或自定义缓存。
