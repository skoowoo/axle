# LLM Providers, Routing & Custom Protocols

Axle talks to multiple LLM providers through a **zero-dependency HTTP/SSE transport paired with pluggable `WireCodec` implementations**—no third-party LLM SDK bloat. Connect built-in providers, OpenAI-compatible gateways, dynamic auth sources, or custom protocols through one unified pipeline.

---

## 1. Architecture Overview

```text
runtime.Run (runtime.Model)
  └── llmprovider.NewModel / Chain   # Unified stream consumption, retry & middleware
        └── llmprovider.Router       # Resolves "llm/model", aliases & hot Reload
              └── HTTPProvider       # Connection pool, proxy, auth, errors, model list
                    ├── Auth         # Bearer / custom header / OAuth2 / KMS
                    └── WireCodec    # OpenAI / Anthropic / Gemini / custom
```

- **Unified model adapter**: `llmprovider.NewModel` (and `NewDynamicModel` for hot-swappable providers) translates raw `runtime.LLMProvider` streams into `runtime.Model` responses with retry handling, TTFT/duration tracking, and live event emission.
- **Shared HTTP transport**: `BuildRouter` shares one `*http.Client` across all built-in providers (overridable via `RouterConfig.HTTPClient`) with generous defaults for long-thinking models (`ResponseHeaderTimeout: 180s`, `TLSHandshakeTimeout: 15s`, `IdleConnTimeout: 90s`, honoring `HTTP_PROXY`/`HTTPS_PROXY`).
- **Zero-network cold start**: Startup metadata such as context windows comes from in-memory presets with zero blocking network calls.
- **Clean endpoint boundaries**: Official providers expose only `api_key` in CLI config and environment variables (official endpoints are built in). Custom `BaseURL` overrides belong to `compat` or programmatic Go SDK calls.

---

## 2. Built-In Providers

Listed in default precedence order (`llmprovider.BuiltinProviders()`). When `DefaultModel` is omitted, `InferDefaultModel()` selects the default model of the first configured provider in this order. Calling `RouterConfig.WithEnv()` backfills empty API keys from process environment variables only (never reading `~/.config/axle`).

| LLM ID | Protocol Family | Default Model | Environment Variable(s) | Notes |
| :--- | :--- | :--- | :--- | :--- |
| `deepseek` | OpenAI dialect (`DialectDeepSeek`) | `deepseek-flash` | `DEEPSEEK_API_KEY` | `thinking` toggle, `reasoning_effort`, tool-turn `reasoning_content` echo, `<think>` splitting |
| `anthropic` | Anthropic Messages API | `claude-sonnet-4-5` | `ANTHROPIC_API_KEY` | Native `cache_control` breakpoints, `thinking.budget_tokens`, `output_config.format` (`json_schema`) |
| `openai` | OpenAI Chat Completions | `gpt-5` | `OPENAI_API_KEY` | `max_completion_tokens`, `reasoning_effort`, native `json_schema` structured outputs |
| `gemini` | Gemini `streamGenerateContent` | `gemini-2.5-pro` | `GEMINI_API_KEY` | Native `thinkingConfig`, sanitized `responseSchema`, SSE decoding |
| `opencode-go` | OpenCode Go gateway | `kimi-k3` | `OPENCODE_API_KEY` | Subscription gateway (Kimi / GLM / MiniMax / Qwen, etc.); discovers models and context windows via `/v1/models` |
| `compat` | Any OpenAI-compatible API | `default` *(configurable)* | `AXLE_COMPAT_BASE_URL`, `AXLE_COMPAT_API_KEY`, `AXLE_COMPAT_MODEL` | Ollama, vLLM, LiteLLM, OneAPI, or internal gateways; enabled when `base_url` is set (`api_key` optional) |

CLI configuration lives in `~/.config/axle/config.toml` (template: [config.toml.example](../config.toml.example)), where environment variables always override file values (`AXLE_MODEL` overrides `default_model`).

---

## 3. Routing, Aliases, Hot Reload & Discovery

- **Addressing & aliases**: Model specs use `"<llm>/<model>"` (omitting `<llm>/` targets the router's default provider). Register semantic aliases with `router.Alias("fast", "deepseek/deepseek-flash")` and use them directly in `RunInput.Model`.
- **Hot credential reload**: Call `router.Reload(newCfg)` in long-lived services to rotate API keys or endpoints without dropping the shared HTTP pool, aliases, custom providers, or active harnesses.
- **Static presets vs. live discovery**: Live `/v1/models` results merge automatically with static presets to populate `Label`, `ContextWindow`, `Vision`, and `Reasoning`:

| Method | Network Call | Failure Behavior | Typical Use |
| :--- | :--- | :--- | :--- |
| `Router.LookupPresetModel(spec)` | No | Returns `false` on miss | Zero-latency context window lookup during `axle.Open` |
| `Router.ListModels(ctx)` | Yes (concurrent) | Falls back to static presets per failing provider | Interactive model pickers (`/model`) |
| `Router.ListModelsReport(ctx)` | Yes (concurrent) | Returns merged list + per-provider error map | `axle models` diagnostics and health checks |
| `HTTPProvider.FetchModels(ctx)` | Yes (5s timeout) | Returns `*llmprovider.APIError` directly | Probing one provider's credentials and connectivity |

---

## 4. Cross-Protocol Capability Normalization

Axle normalizes reasoning depth, prompt caching, structured outputs, stop reasons, token accounting, and errors across every built-in codec so application code never branches on provider quirks:

| Provider | Reasoning (`ReasoningEffort`) | Prompt Caching | Structured Outputs (`ResponseFormat`) |
| :--- | :--- | :--- | :--- |
| **OpenAI** | `reasoning_effort` (`none`/`low`/`medium`/`high`) | Automatic server-side prefix cache | Native strict `json_schema` |
| **DeepSeek** | `thinking` toggle + `reasoning_effort` + tool-turn `reasoning_content` echo + `<think>` splitting | Automatic server-side prefix cache | Degrades to `json_object` (validated & repaired by `RunTyped`) |
| **Anthropic** | `thinking.budget_tokens` (auto-raises `max_tokens` when needed) | Explicit `cache_control` breakpoints on static system prefix, last tool, and latest history message before `<system-reminder>` | Native `output_config.format` (`json_schema`, auto-injects `additionalProperties: false`) |
| **Gemini** | `thinkingConfig` (`thinkingBudget` + `includeThoughts`) | Automatic server-side prefix cache | `application/json` + sanitized `responseSchema` |
| **OpenCode Go / Compat** | `reasoning_effort` (OpenCode Go) + `<think>` splitting | Upstream prefix cache | Degrades to `json_object` (validated & repaired by `RunTyped`) |

Key guarantees across all built-in codecs:
- **Normalized scale**: Reasoning normalizes to `none`, `low`, `medium` (default), `high`, and `max`; `<think>...</think>` spans emit `EventThoughtDelta`.
- **Normalized stop reasons**: Provider finish reasons (`stop`, `stop_sequence`, `length`, `content_filter`, `safety`) map onto `runtime.Stop*` (`StopEndTurn`, `StopMaxTokens`, `StopRefusal`).
- **Consistent token accounting**: `Usage.InputTokens` always equals total input tokens inclusive of cache reads and writes, preventing double-counting.

### Unified Error Classification (`APIError` & `runtime.ClassifyError`)

| Kind | Trigger | Runtime Behavior |
| :--- | :--- | :--- |
| `ErrAuth` | Missing API key or HTTP 401/403 | Fails immediately (no retry) |
| `ErrRateLimit` | HTTP 429 | Retried with exponential backoff |
| `ErrServer` / `ErrNetwork` | HTTP 5xx or connection/read failure | Retried if no stream output was emitted yet |
| `ErrContextOverflow` | HTTP 400/422 context-length overflow | Triggers reactive compaction (LLM → rule fallback) + step retry |
| `ErrBadRequest` | Other HTTP 400/422 errors | Fails immediately with raw provider message |

---

## 5. Connecting Custom Gateways & Protocols

- **OpenAI-compatible gateways**: Configure `NewOpenAICompat` with an `OpenAIDialect` (custom path, max-tokens field, `<think>` tag splitting, JSON Schema support) and register it on `Router` for Ollama, vLLM, LiteLLM, Azure, or internal proxies.
- **Dynamic credentials**: Pass `llmprovider.AuthFunc` to `NewHTTPProvider` to inject per-request OAuth2, KMS, or tenant headers on every call without restarting the agent.
- **Custom HTTP/SSE wire codecs**: Implement `llmprovider.WireCodec` (plus optional `ModelListCodec`) and pass it to `NewHTTPProvider` to inherit pooling, proxies, timeouts, auth, preset merging, and error classification.
- **Non-HTTP transports (gRPC / CGO / mocks)**: Implement `runtime.LLMProvider` (`ID`, `Stream`) and pass it via `axle.ModelConfig.LLMProvider` (or adapt it via `llmprovider.NewModel`).
- **Cross-cutting middleware**: Attach `runtime.ModelMiddleware` via `axle.ModelConfig.Middlewares` for logging, context dumps (`observe`), fallback routing, or custom rate limiting without modifying any provider.

---

## 6. Examples

### Shared Router with Aliases, Local Gateway & Hot Reload

```go
router := llmprovider.BuildRouter(llmprovider.RouterConfig{
	DefaultModel: "deepseek/deepseek-flash",
	DeepSeek:     llmprovider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
	Anthropic:    llmprovider.EndpointConfig{APIKey: os.Getenv("ANTHROPIC_API_KEY")},
}.WithEnv())

router.Register(llmprovider.NewOpenAICompat(llmprovider.OpenAICompatConfig{
	ProviderID:   "ollama",
	BaseURL:      "http://localhost:11434/v1",
	DefaultModel: "qwen2.5-coder:32b",
}))
router.Alias("fast", "deepseek/deepseek-flash")
router.Alias("local", "ollama/qwen2.5-coder:32b")

// Later, hot-swap credentials without tearing down active harnesses:
router.Reload(updatedCfg)
```

### Custom Enterprise Gateway with Dynamic Auth (`AuthFunc`)

```go
corp := llmprovider.NewHTTPProvider(llmprovider.HTTPConfig{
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
router.Register(corp)
```
