package sandbox

import (
	"path"
	"strings"
)

// EnvFilter strips denied and/or built-in sensitive environment variables
// before launching external child processes.
type EnvFilter struct {
	denySensitive bool
	allowExact    map[string]struct{}
	allowGlobs    []string
	denyExact     map[string]struct{}
	denyGlobs     []string
}

// NewSensitiveEnvFilter creates an EnvFilter with built-in sensitive key filtering enabled,
// preserving any keys explicitly listed in passThrough (exact name or */? glob).
func NewSensitiveEnvFilter(passThrough []string) *EnvFilter {
	return NewEnvFilter(true, passThrough, nil)
}

// NewEnvFilter creates an EnvFilter with configurable built-in sensitive filtering,
// explicit allowlist (takes precedence over deny/sensitive), and custom denylist.
// Patterns in allow and deny support exact names or */? globs.
func NewEnvFilter(denySensitive bool, allow, deny []string) *EnvFilter {
	s := &EnvFilter{denySensitive: denySensitive}
	s.allowExact, s.allowGlobs = splitEnvPatterns(allow)
	s.denyExact, s.denyGlobs = splitEnvPatterns(deny)
	return s
}

func splitEnvPatterns(patterns []string) (map[string]struct{}, []string) {
	var exact map[string]struct{}
	var globs []string
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.IndexAny(p, "*?[") >= 0 {
			globs = append(globs, p)
			continue
		}
		if exact == nil {
			exact = make(map[string]struct{})
		}
		exact[p] = struct{}{}
	}
	return exact, globs
}

func matchEnvPattern(key string, exact map[string]struct{}, globs []string) bool {
	if len(exact) > 0 {
		if _, ok := exact[key]; ok {
			return true
		}
	}
	for _, g := range globs {
		if ok, _ := path.Match(g, key); ok {
			return true
		}
	}
	return false
}

// Filter filters env (KEY=VALUE entries), returning the cleaned environment and
// the names of stripped keys (never their values).
func (s *EnvFilter) Filter(env []string) (cleaned []string, strippedKeys []string) {
	if len(env) == 0 {
		return nil, nil
	}
	cleaned = make([]string, 0, len(env))
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if s != nil && matchEnvPattern(k, s.allowExact, s.allowGlobs) {
			cleaned = append(cleaned, kv)
			continue
		}
		if s != nil && matchEnvPattern(k, s.denyExact, s.denyGlobs) {
			strippedKeys = append(strippedKeys, k)
			continue
		}
		if (s == nil || s.denySensitive) && isSensitiveEnvKey(k) {
			strippedKeys = append(strippedKeys, k)
			continue
		}
		cleaned = append(cleaned, kv)
	}
	return cleaned, strippedKeys
}

// isSensitiveEnvKey identifies credential, API key, token, and agent-socket env vars
// using exact lookup + uppercase suffix checks without regex overhead.
func isSensitiveEnvKey(key string) bool {
	upper := toUpperASCII(key)

	if _, ok := safeEnvKeys[upper]; ok {
		return false
	}
	if _, ok := exactSensitiveEnvKeys[upper]; ok {
		return true
	}
	for _, prefix := range sensitiveEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	for _, suffix := range sensitiveEnvSuffixes {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	return false
}

// toUpperASCII avoids allocations when key is already uppercase ASCII (99% of env vars).
func toUpperASCII(s string) string {
	needs := false
	for i := 0; i < len(s); i++ {
		if s[i] >= 'a' && s[i] <= 'z' {
			needs = true
			break
		}
	}
	if !needs {
		return s
	}
	return strings.ToUpper(s)
}

var safeEnvKeys = map[string]struct{}{
	"COLORTERM":       {},
	"TERM":            {},
	"TERM_PROGRAM":    {},
	"GPG_TTY":         {},
	"PATH":            {},
	"HOME":            {},
	"USER":            {},
	"LOGNAME":         {},
	"SHELL":           {},
	"PWD":             {},
	"OLDPWD":          {},
	"TMPDIR":          {},
	"LANG":            {},
	"LC_ALL":          {},
	"GOPATH":          {},
	"GOROOT":          {},
	"GOMODCACHE":      {},
	"GOCACHE":         {},
	"CARGO_HOME":      {},
	"RUSTUP_HOME":     {},
	"XDG_CACHE_HOME":  {},
	"XDG_CONFIG_HOME": {},
	"XDG_DATA_HOME":   {},
}

var exactSensitiveEnvKeys = map[string]struct{}{
	"SSH_AUTH_SOCK":          {},
	"SSH_AGENT_PID":          {},
	"GPG_AGENT_INFO":         {},
	"DOCKER_AUTH_CONFIG":     {},
	"DATABASE_URL":           {},
	"DB_URL":                 {},
	"REDIS_URL":              {},
	"MONGODB_URI":            {},
	"NPM_TOKEN":              {},
	"NODE_AUTH_TOKEN":        {},
	"GITHUB_TOKEN":           {},
	"GH_TOKEN":               {},
	"GITLAB_TOKEN":           {},
	"GL_TOKEN":               {},
	"PYPI_TOKEN":             {},
	"TWINE_PASSWORD":         {},
	"OPENAI_API_KEY":         {},
	"ANTHROPIC_API_KEY":      {},
	"GEMINI_API_KEY":         {},
	"GOOGLE_API_KEY":         {},
	"XAI_API_KEY":            {},
	"GROK_API_KEY":           {},
	"STRIPE_API_KEY":         {},
	"STRIPE_SECRET_KEY":      {},
	"SLACK_TOKEN":            {},
	"SLACK_BOT_TOKEN":        {},
	"DISCORD_TOKEN":          {},
	"CLOUDFLARE_API_TOKEN":   {},
	"VERCEL_TOKEN":           {},
	"NETLIFY_AUTH_TOKEN":     {},
	"SENTRY_AUTH_TOKEN":      {},
	"DATADOG_API_KEY":        {},
	"DD_API_KEY":             {},
	"HF_TOKEN":               {},
	"HUGGING_FACE_HUB_TOKEN": {},
	"CURSOR_API_KEY":         {},
	"KUBECONFIG":             {},
}

var sensitiveEnvPrefixes = []string{
	"AWS_SECRET",
	"AWS_SESSION",
	"AWS_ACCESS_KEY",
	"AZURE_CLIENT_SECRET",
	"GCP_SERVICE_ACCOUNT",
	"GOOGLE_APPLICATION_CREDENTIALS",
}

var sensitiveEnvSuffixes = []string{
	"_SECRET",
	"_SECRET_KEY",
	"_API_KEY",
	"_APIKEY",
	"_ACCESS_KEY",
	"_ACCESS_TOKEN",
	"_AUTH_TOKEN",
	"_PRIVATE_KEY",
	"_PASSWORD",
	"_PASSWD",
	"_CREDENTIAL",
	"_CREDENTIALS",
	"_TOKEN",
	"_PAT",
	"_COOKIE",
}
