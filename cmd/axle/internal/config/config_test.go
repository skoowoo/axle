package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

func TestSaveRulesAllowRoundTrip(t *testing.T) {
	dir := t.TempDir()
	policyPath := filepath.Join(dir, "permissions.json")

	if err := SaveRulesAllow(policyPath, "bash:go test"); err != nil {
		t.Fatalf("SaveRulesAllow: %v", err)
	}
	if err := SaveRulesAllow(policyPath, "bash:go build"); err != nil {
		t.Fatalf("SaveRulesAllow 2: %v", err)
	}
	// Duplicate should be idempotent.
	if err := SaveRulesAllow(policyPath, "bash:go test"); err != nil {
		t.Fatalf("SaveRulesAllow dup: %v", err)
	}
	if err := SaveRulesAllow(policyPath, "bash:git push"); err != nil {
		t.Fatalf("SaveRulesAllow git push: %v", err)
	}

	fc, err := permission.LoadRulesFile(policyPath)
	if err != nil {
		t.Fatalf("LoadRulesFile: %v", err)
	}
	// Delta-only persistence: must NOT flatten preset ask/deny lists into permissions.json.
	if len(fc.Command.Ask) != 0 || len(fc.Command.Deny) != 0 {
		t.Fatalf("expected minimal delta permissions.json without flattened presets, got %+v", fc)
	}
	if len(fc.Command.Allow) != 3 || fc.Command.Allow[0] != "git push" || fc.Command.Allow[1] != "go build" || fc.Command.Allow[2] != "go test" {
		t.Fatalf("unexpected command.allow: %+v", fc.Command.Allow)
	}

	// Loading this delta policy and overriding with --permission-mode permissive must
	// allow preset destructive commands without being blocked by flattened preset asks.
	fc.Mode = permission.ModePermissive
	eng, err := fc.BuildEngine(dir)
	if err != nil {
		t.Fatalf("BuildEngine: %v", err)
	}
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"rm", "-rf", "tmp"}, Cwd: dir}); dec.Action != runtime.PermissionAllow {
		t.Fatalf("expected --permission-mode permissive to allow rm -rf tmp after SaveRulesAllow, got %+v", dec)
	}
}

func TestLoadOpenCodeGoTOMLAndEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, key := range []string{
		"DEEPSEEK_API_KEY",
		"ANTHROPIC_API_KEY",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"OPENCODE_API_KEY",
		"AXLE_COMPAT_BASE_URL", "AXLE_COMPAT_API_KEY",
		"AXLE_MODEL",
	} {
		t.Setenv(key, "")
	}

	cfgDir := filepath.Join(home, ".config", "axle")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	tomlBody := "[opencode-go]\napi_key = \"sk-from-toml\"\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(tomlBody), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	cfg := Load()
	if cfg.OpenCodeGo.APIKey != "sk-from-toml" {
		t.Fatalf("unexpected TOML load: %+v", cfg.OpenCodeGo)
	}
	if !cfg.HasLLMProvider() {
		t.Fatal("expected HasProvider")
	}
	wantDefault := "opencode-go/" + llmprovider.DefaultOpenCodeGoModel
	if cfg.DefaultModel != wantDefault {
		t.Fatalf("DefaultModel = %q, want %q", cfg.DefaultModel, wantDefault)
	}

	// Environment variable overrides config.toml.
	t.Setenv("OPENCODE_API_KEY", "sk-from-env")
	cfgEnv := Load()
	if cfgEnv.OpenCodeGo.APIKey != "sk-from-env" {
		t.Fatalf("env override failed: %q", cfgEnv.OpenCodeGo.APIKey)
	}
	rc := cfgEnv.RouterConfig(nil)
	if rc.OpenCodeGo.APIKey != "sk-from-env" {
		t.Fatalf("RouterConfig OpenCodeGo.APIKey = %q", rc.OpenCodeGo.APIKey)
	}
}

func TestDefaultSkillDirsPrecedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := filepath.Join(t.TempDir(), "proj")
	explicit := filepath.Join(t.TempDir(), "override-skills")

	dirs := DefaultSkillDirs(cwd, explicit)
	if len(dirs) != 3 {
		t.Fatalf("unexpected dirs: %v", dirs)
	}
	if dirs[0] != explicit {
		t.Fatalf("explicit --skills-dir must have highest precedence, got order: %v", dirs)
	}
	if dirs[1] != filepath.Join(cwd, ".agents", "skills") || dirs[2] != filepath.Join(home, ".agents", "skills") {
		t.Fatalf("unexpected skill dirs order: %v", dirs)
	}

	// Empty cwd (e.g. temp workspace) must not emit relative .agents/skills entries.
	emptyDirs := DefaultSkillDirs("")
	for _, d := range emptyDirs {
		if !filepath.IsAbs(d) {
			t.Fatalf("DefaultSkillDirs(\"\") returned relative path %q: %v", d, emptyDirs)
		}
	}
}

func TestLoadStrictReportsInvalidTOML(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := filepath.Join(home, ".config", "axle")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("default_model = [broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadStrict(); err == nil {
		t.Fatal("expected LoadStrict to return parse error for invalid config.toml")
	}
}

func TestAxleConfigAndDataDirEnvOverrides(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	customCfg := filepath.Join(t.TempDir(), "custom.toml")
	customData := filepath.Join(t.TempDir(), "custom-data")
	if err := os.WriteFile(customCfg, []byte("default_model = \"anthropic/claude-sonnet-4-5\"\n[anthropic]\napi_key = \"sk-custom\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AXLE_CONFIG", customCfg)
	t.Setenv("AXLE_DATA_DIR", customData)
	t.Setenv("AXLE_MODEL", "")
	t.Setenv("ANTHROPIC_API_KEY", "")

	gotPath, err := ConfigPath()
	if err != nil || gotPath != customCfg {
		t.Fatalf("ConfigPath() = %q, %v; want %q", gotPath, err, customCfg)
	}
	cfg, err := LoadStrict()
	if err != nil {
		t.Fatalf("LoadStrict: %v", err)
	}
	if cfg.DataDir != customData {
		t.Fatalf("DataDir = %q, want %q", cfg.DataDir, customData)
	}
	if cfg.Anthropic.APIKey != "sk-custom" || cfg.DefaultModel != "anthropic/claude-sonnet-4-5" {
		t.Fatalf("unexpected custom config load: %+v", cfg)
	}
}

func TestSubAgentConfigLoadAndMerge(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	raw := `default_model = "deepseek/deepseek-flash"

[subagent]
enabled = false
model = "google/gemini-2.5-flash"
reasoning = "low"
max_steps = 10
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AXLE_CONFIG", cfgPath)
	cfg, err := LoadStrict()
	if err != nil {
		t.Fatalf("LoadStrict: %v", err)
	}
	if cfg.SubAgent.IsEnabled() {
		t.Fatalf("expected subagent disabled when enabled = false")
	}
	if cfg.SubAgent.Model != "google/gemini-2.5-flash" || cfg.SubAgent.Reasoning != "low" || cfg.SubAgent.MaxSteps != 10 {
		t.Fatalf("unexpected subagent config: %+v", cfg.SubAgent)
	}

	// Default zero config enables subagent.
	var zero Config
	if !zero.SubAgent.IsEnabled() {
		t.Fatalf("expected zero SubAgentConfig to be enabled by default")
	}

	// Invalid [subagent].reasoning fails early at LoadStrict.
	badPath := filepath.Join(t.TempDir(), "bad.toml")
	if err := os.WriteFile(badPath, []byte("[subagent]\nreasoning = \"hight\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AXLE_CONFIG", badPath)
	if _, err := LoadStrict(); err == nil || !strings.Contains(err.Error(), "subagent.reasoning") {
		t.Fatalf("expected LoadStrict to reject invalid subagent.reasoning, got %v", err)
	}
}

func TestLoadLegacyGoogleTOMLAlias(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, key := range []string{
		"DEEPSEEK_API_KEY",
		"ANTHROPIC_API_KEY",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"OPENCODE_API_KEY",
		"AXLE_COMPAT_BASE_URL", "AXLE_COMPAT_API_KEY",
		"AXLE_MODEL",
	} {
		t.Setenv(key, "")
	}
	cfgDir := filepath.Join(home, ".config", "axle")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("[google]\napi_key = \"gem-from-toml\"\n"), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	cfg, err := LoadStrict()
	if err != nil {
		t.Fatalf("LoadStrict: %v", err)
	}
	if cfg.Gemini.APIKey != "gem-from-toml" {
		t.Fatalf("legacy [google] api_key = %q, want gem-from-toml on Gemini", cfg.Gemini.APIKey)
	}
	if !cfg.HasLLMProvider() {
		t.Fatal("legacy [google] should configure the gemini provider")
	}
}
