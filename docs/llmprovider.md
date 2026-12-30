# Multi-Model Routing and Custom Protocols

Axle talks to multiple LLM providers through a **zero-dependency HTTP/SSE transport paired with pluggable `WireCodec` implementations**—no third-party LLM SDKs required. Connect built-in providers, OpenAI-compatible gateways, dynamic auth sources, or custom protocols in a few lines of Go.

---

## 1. Architecture Overview

```text
Agent (runtime.ModelRequest)
  └── llmprovider.Router      # Resolves "llm/model" & aliases
        └── HTTPProvider      # Pool, proxy, auth, errors, models
              ├── Auth         # Bearer / custom header / OAuth / KMS
              └── WireCodec    # OpenAI / Anthropic / Gemini / custom
```

- **Shared transport**: `BuildRouter` shares one `*http.Client` across all built-in providers (or uses `RouterConfig.HTTPClient`). Defaults: `ResponseHeaderTimeout: 180s` (for long reasoning TTFB), `TLSHandshakeTimeout: 15s`, `IdleConnTimeout: 90s`, honoring `HTTP_PROXY` / `HTTPS_PROXY`.
- **Clean endpoint boundaries**: Official providers expose only `api_key` in CLI config and environment variables (official endpoints are built in). Custom `BaseURL` overrides belong to `[compat]` or programmatic Go SDK calls.
- **Zero-network cold start**: Startup metadata such as context windows comes from static in-memory presets with no blocking network calls.

---

## 2. Built-In LLM Providers

Listed in default precedence order (`llmprovider.BuiltinProviders()`):

| LLM ID | Protocol Family | Default Model | Environment Variable(s) | Notes |
| :--- | :--- | :--- | :--- | :--- |
| `deepseek` | OpenAI dialect (`DialectDeepSeek`) | `deepseek-flash` | `DEEPSEEK_API_KEY` | `thinking` toggle, `reasoning_effort`, tool-turn `reasoning_content` echo, `<think>` splitting |
| `anthropic` | Anthropic Messages API | `claude-sonnet-4-5` | `ANTHROPIC_API_KEY` | Native `cache_control` breakpoints, `thinking.budget_tokens`, `output_config.format` (`json_schema`) |
| `openai` | OpenAI Chat Completions | `gpt-5` | `OPENAI_API_KEY` | `max_completion_tokens`, `reasoning_effort`, native `json_schema` structured outputs |
| `gemini` | Gemini `streamGenerateContent` | `gemini-2.5-pro` | `GEMINI_API_KEY` | Native `thinkingConfig`, sanitized `responseSchema`, SSE stream decoding |
| `opencode-go` | OpenCode Go gateway | `kimi-k3` | `OPENCODE_API_KEY` | Subscription gateway (Kimi / GLM / MiniMax / Qwen, etc.); attaches `x-opencode-session` and `User-Agent`, discovers models and context windows via `/v1/models` |
| `compat` | Any OpenAI-compatible API | `default` *(configurable)* | `AXLE_COMPAT_BASE_URL`, `AXLE_COMPAT_API_KEY`, `AXLE_COMPAT_MODEL` | Ollama, vLLM, LiteLLM, OneAPI, or internal gateways; enabled when `base_url` is set (`api_key` optional) |

### 2.1 Go SDK Configuration

```go
cfg := llmprovider.RouterConfig{
	DefaultModel: "deepseek/deepseek-flash",
	DeepSeek:     llmprovider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
	Anthropic:    llmprovider.EndpointConfig{APIKey: os.Getenv("ANTHROPIC_API_KEY")},
	OpenCodeGo:   llmprovider.EndpointConfig{APIKey: os.Getenv("OPENCODE_API_KEY")},
	Compat: llmprovider.EndpointConfig{
		BaseURL: "http://localhost:11434/v1",
		Model:   "qwen2.5-coder:32b",
	},
}

// Optional: backfill unset fields from process env vars only (never reads ~/.config/axle)
cfg = cfg.WithEnv()

router := llmprovider.BuildRouter(cfg)
```

Pass `cfg` directly via `axle.Config.Model.Router`. When `DefaultModel` is empty, `InferDefaultModel()` selects the default model of the first configured provider in the priority order above.

### 2.2 CLI Configuration (`~/.config/axle/config.toml`)

Start from [config.toml.example](../config.toml.example). When loading CLI config, `OverlayEnv` applies matching environment variables on top of file values (`AXLE_MODEL` overrides `default_model`).

---

## 3. Routing, Aliases & Model Discovery

### 3.1 Addressing and Aliases

Model specs use `"<llm>/<model>"` (omitting `<llm>/` targets the `Router`'s default LLM provider). Define semantic aliases once and pass them directly in `RunInput.Model`:

```go
router := llmprovider.BuildRouter(cfg)
router.Alias("fast", "deepseek/deepseek-flash")
router.Alias("smart", "anthropic/claude-opus-4-5")
router.Alias("local", "compat/qwen2.5-coder:32b")

// Inspect inferred default model or hot-swap credentials without tearing down active harnesses:
_ = router.DefaultModel()
router.Reload(updatedCfg) // preserves HTTP connection pool, aliases, and custom providers
```

### 3.2 Static Presets vs. Live Discovery

Live results are automatically merged with static presets to populate `Label`, `ContextWindow`, `Vision`, and `Reasoning`:

| Method | Network Call | Failure Behavior | Typical Use Case |
| :--- | :--- | :--- | :--- |
| `Router.LookupPresetModel(spec)` | No | Returns `false` on miss | Zero-latency context window lookup during `axle.Open` |
| `Router.ListModels(ctx)` | Yes (concurrent) | Falls back to static presets per failing provider | TUI model picker (`/model`) |
| `Router.ListModelsReport(ctx)` | Yes (concurrent) | Returns merged list + per-provider error map | `axle models` diagnostics and health checks |
| `HTTPProvider.FetchModels(ctx)` | Yes (5s timeout) | Returns `*llmprovider.APIError` directly | Probing a single provider's key and connectivity |

---

## 4. Cross-Protocol Capability Normalization

Axle normalizes reasoning depth, prompt caching, structured outputs, and errors across every built-in codec:

| Provider | Reasoning (`runtime.ReasoningEffort`) | Prompt Caching | Structured Outputs (`runtime.ResponseFormat`) |
| :--- | :--- | :--- | :--- |
| **OpenAI** | `reasoning_effort` (`none` / `low` / `medium` / `high`) | Automatic server-side prefix cache | Native `response_format` (`json_schema`, strict) |
| **DeepSeek** | `thinking` toggle + `reasoning_effort` + tool-turn `reasoning_content` echo + `<think>` stream splitting | Automatic server-side prefix cache | Degrades to `response_format: {type: "json_object"}` |
| **Anthropic** | `thinking.budget_tokens` (auto-raises `max_tokens` when `<= budget_tokens`) | Explicit `cache_control: {"type": "ephemeral"}` on static system prefix, last tool, and latest history message before `<system-reminder>` | Native `output_config.format` (`json_schema`, auto-injects `additionalProperties: false`) |
| **Gemini** | `generationConfig.thinkingConfig` (`thinkingBudget` + `includeThoughts`) | Automatic server-side prefix cache | `responseMimeType: "application/json"` + sanitized `responseSchema` |
| **OpenCode Go** | `reasoning_effort` + `<think>` stream splitting | Upstream prefix cache | Degrades to `response_format: {type: "json_object"}` |
| **Compat** | `<think>` stream splitting | Upstream prefix cache | Degrades to `response_format: {type: "json_object"}` |

Key normalization guarantees:

- **Reasoning scale**: Runtime normalizes reasoning effort to `none`, `low`, `medium` (default), `high`, and `max`; `<think>...</think>` spans emit `EventThoughtDelta`.
- **Cache-friendly prompt layout**: All prefix-cached providers benefit automatically from Axle's byte-stable static system prefix and ephemeral tail `<system-reminder>` messages (see [Prompt Management](./prompts.md)).
- **Unified stop reasons**: Provider-native finish reasons (`stop`, `stop_sequence`, `length`, `content_filter`, `safety`) normalize onto `runtime.Stop*` constants (`StopEndTurn`, `StopMaxTokens`, `StopRefusal`) so callers never branch on provider quirks.
- **Unified token accounting**: Every built-in provider normalizes `Usage.InputTokens` to total input tokens inclusive of cache reads and writes, so `Usage.PromptTokens()` never double-counts `CacheReadTokens` or `CacheWriteTokens`.
- **Structured output retries**: On codecs that degrade to `json_object`, `axle.RunTyped[T]` enforces strict decoding and feeds validation errors back for automatic retries.

### 4.1 Unified Error Classification (`llmprovider.APIError` & `runtime.ClassifyError`)

HTTP 4xx/5xx responses, stream errors, network failures, and missing credentials normalize into `*llmprovider.APIError` (inspectable via `llmprovider.IsErrorKind(err, llmprovider.ErrKindRateLimit)` or `runtime.ClassifyError(err)`):

| `ErrorKind` | Trigger Condition | Runtime Behavior |
| :--- | :--- | :--- |
| `ErrAuth` | Missing API key / unconfigured provider or HTTP 401/403 | Fails immediately without retry |
| `ErrRateLimit` | HTTP 429 | `Retryable() == true`; retried with exponential backoff |
| `ErrServer` / `ErrNetwork` | HTTP 5xx or connection/read failure | `Retryable() == true`; retried if no events have been emitted yet |
| `ErrContextOverflow` | HTTP 400/422 matching context-length overflow signatures | `IsContextOverflow() == true`; triggers reactive `forceCompact` (with rule-based fallback) + step retry |
| `ErrBadRequest` | All other HTTP 400/422 responses | Fails immediately with the raw error message |

---

## 5. Connecting Custom Endpoints & Protocols

### 5.1 Option A: OpenAI-Compatible Gateways (`NewOpenAICompat`)

Use for Ollama, vLLM, LiteLLM, Azure, or internal proxies by customizing `OpenAIDialect` and registering on the `Router`:

```go
local := llmprovider.NewOpenAICompat(llmprovider.OpenAICompatConfig{
	ProviderID:   "ollama",
	BaseURL:      "http://localhost:11434/v1",
	DefaultModel: "qwen2.5-coder:32b",
	Dialect: &llmprovider.OpenAIDialect{
		Path:               "/chat/completions",
		MaxTokensField:     "max_tokens",
		IncludeStreamUsage: true,
		SplitThinkTags:     true,
		SupportsJSONSchema: true,
	},
})

router := llmprovider.BuildRouter(cfg)
router.Register(local)
// Addressable as "ollama/qwen2.5-coder:32b"
```

### 5.2 Option B: Dynamic Credentials (`AuthFunc`)

Sign requests or refresh short-lived OAuth2 / KMS / per-tenant tokens on every call without restarting the agent:

```go
corpGateway := llmprovider.NewHTTPProvider(llmprovider.HTTPConfig{
	ID:           "corp",
	BaseURL:      "https://llm-gateway.internal/v1",
	DefaultModel: "corp-coder-v1",
	Auth: llmprovider.AuthFunc(func(ctx context.Context, req *http.Request) error {
		tok, err := tokenManager.GetToken(ctx)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Tenant-ID", tenantID)
		return nil
	}),
	Codec: llmprovider.OpenAICodec{Dialect: llmprovider.DialectOpenAI},
})
```

### 5.3 Option C: Custom Protocols & Interceptors

- **HTTP/SSE protocols**: Implement `llmprovider.WireCodec` (`EncodeRequest` / `DecodeStream`)—plus optional `llmprovider.ModelListCodec` (`EncodeListModels` / `DecodeListModels`)—and pass it to `llmprovider.NewHTTPProvider` to inherit pooling, proxies, timeouts, auth, preset merging, and error classification.
- **Non-HTTP transports (gRPC / CGO / test mocks)**: Implement `runtime.LLMProvider` (`ID`, `Stream`) and pass it via `axle.Config.Model.LLMProvider` or `runtime.WithLLMProvider`. Optionally implement `llmprovider.ModelLister` (`ListModels`) when the backend can enumerate models.
- **Cross-cutting interception**: Wrap `LLMProvider.Stream` with `runtime.WithModelInterceptors` for audit logging, cross-provider fallback, rate limiting, or custom caching without modifying any LLM provider.
