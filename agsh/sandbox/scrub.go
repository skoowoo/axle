package sandbox

import "strings"

// EnvScrubber strips sensitive credential and agent-socket environment variables
// before launching external child processes.
type EnvScrubber struct {
	passThrough map[string]struct{}
}

// NewEnvScrubber creates an EnvScrubber that preserves any keys explicitly listed
// in passThrough (case-sensitive).
func NewEnvScrubber(passThrough []string) *EnvScrubber {
	var pt map[string]struct{}
	if len(passThrough) > 0 {
		pt = make(map[string]struct{}, len(passThrough))
		for _, k := range passThrough {
			k = strings.TrimSpace(k)
			if k != "" {
				pt[k] = struct{}{}
			}
		}
	}
	return &EnvScrubber{passThrough: pt}
}

// Scrub filters env (KEY=VALUE entries), returning the cleaned environment and
// the names of stripped keys (never their values).
func (s *EnvScrubber) Scrub(env []string) (cleaned []string, strippedKeys []string) {
	if len(env) == 0 {
		return nil, nil
	}
	cleaned = make([]string, 0, len(env))
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if s != nil && len(s.passThrough) > 0 {
			if _, allowed := s.passThrough[k]; allowed {
				cleaned = append(cleaned, kv)
				continue
			}
		}
		if isSensitiveEnvKey(k) {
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
	"COLORTERM":     {},
	"TERM":          {},
	"TERM_PROGRAM":  {},
	"GPG_TTY":       {},
	"PATH":          {},
	"HOME":          {},
	"USER":          {},
	"LOGNAME":       {},
	"SHELL":         {},
	"PWD":           {},
	"OLDPWD":        {},
	"TMPDIR":        {},
	"LANG":          {},
	"LC_ALL":        {},
	"GOPATH":        {},
	"GOROOT":        {},
	"GOMODCACHE":    {},
	"GOCACHE":       {},
	"CARGO_HOME":    {},
	"RUSTUP_HOME":   {},
	"XDG_CACHE_HOME":  {},
	"XDG_CONFIG_HOME": {},
	"XDG_DATA_HOME":   {},
}

var exactSensitiveEnvKeys = map[string]struct{}{
	"SSH_AUTH_SOCK":        {},
	"SSH_AGENT_PID":        {},
	"GPG_AGENT_INFO":       {},
	"DOCKER_AUTH_CONFIG":   {},
	"DATABASE_URL":         {},
	"DB_URL":               {},
	"REDIS_URL":            {},
	"MONGODB_URI":          {},
	"NPM_TOKEN":            {},
	"NODE_AUTH_TOKEN":      {},
	"GITHUB_TOKEN":         {},
	"GH_TOKEN":             {},
	"GITLAB_TOKEN":         {},
	"GL_TOKEN":             {},
	"PYPI_TOKEN":           {},
	"TWINE_PASSWORD":       {},
	"OPENAI_API_KEY":       {},
	"ANTHROPIC_API_KEY":    {},
	"GEMINI_API_KEY":       {},
	"GOOGLE_API_KEY":       {},
	"XAI_API_KEY":          {},
	"GROK_API_KEY":         {},
	"STRIPE_API_KEY":       {},
	"STRIPE_SECRET_KEY":    {},
	"SLACK_TOKEN":          {},
	"SLACK_BOT_TOKEN":      {},
	"DISCORD_TOKEN":        {},
	"CLOUDFLARE_API_TOKEN": {},
	"VERCEL_TOKEN":         {},
	"NETLIFY_AUTH_TOKEN":   {},
	"SENTRY_AUTH_TOKEN":    {},
	"DATADOG_API_KEY":      {},
	"DD_API_KEY":           {},
	"HF_TOKEN":             {},
	"HUGGING_FACE_HUB_TOKEN": {},
	"CURSOR_API_KEY":       {},
	"KUBECONFIG":           {},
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
