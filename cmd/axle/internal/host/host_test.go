package host

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	sessionstore "github.com/skoowoo/axle/session/store"
)

func TestSessionServiceListAndDelete(t *testing.T) {
	store, err := sessionstore.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := store.OpenOrCreate(ctx, "sess-a", runtime.SessionMeta{Cwd: "/tmp/a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenOrCreate(ctx, "sess-b", runtime.SessionMeta{Cwd: "/tmp/b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenOrCreate(ctx, "sess-empty", runtime.SessionMeta{Cwd: ""}); err != nil {
		t.Fatal(err)
	}

	svc := NewSessionService(store)
	all, err := svc.ListByCwd(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("list = %+v", all)
	}
	filtered, err := svc.ListByCwd(ctx, "/tmp/a/")
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != 1 || filtered[0].SessionID != "sess-a" || filtered[0].Cwd != "/tmp/a" {
		t.Fatalf("filtered = %+v", filtered)
	}
	if err := svc.Delete(ctx, "sess-a"); err != nil {
		t.Fatal(err)
	}
	left, err := svc.ListByCwd(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 {
		t.Fatalf("after delete = %+v", left)
	}
}

func TestIsBroadWorkspaceRoot(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	if !IsBroadWorkspaceRoot(home) || !IsBroadWorkspaceRoot(string(filepath.Separator)) {
		t.Fatalf("expected home and root to be treated as broad workspace roots")
	}
	proj := filepath.Join(t.TempDir(), "proj")
	if IsBroadWorkspaceRoot(proj) {
		t.Fatalf("did not expect project dir %q to be treated as broad workspace root", proj)
	}
}

func TestHarnessPortAccessorsReturnTrueNil(t *testing.T) {
	var empty Harness
	if empty.ModelCatalog() != nil {
		t.Fatal("expected nil ModelCatalog interface")
	}
	if empty.SessionCatalog() != nil {
		t.Fatal("expected nil SessionCatalog interface")
	}
	if empty.MCPInspector() != nil {
		t.Fatal("expected nil MCPInspector interface")
	}
}

type mockHostStream struct {
	done bool
}

func (s *mockHostStream) Next() (runtime.ModelEvent, error) {
	if s.done {
		return runtime.ModelEvent{}, io.EOF
	}
	s.done = true
	return runtime.ModelEvent{Type: runtime.ModelEventDone, StopReason: "end_turn"}, nil
}
func (s *mockHostStream) Close() error { return nil }

func captureHostTools(t *testing.T, cfg Config) []runtime.ToolSpec {
	t.Helper()
	var captured []runtime.ToolSpec
	cfg.ModelMiddlewares = append(cfg.ModelMiddlewares, func(_ runtime.Model) runtime.Model {
		return runtime.ModelFunc(func(_ context.Context, req runtime.ModelRequest) (runtime.ModelResponse, error) {
			captured = append([]runtime.ToolSpec(nil), req.Tools...)
			return runtime.ModelResponse{StopReason: runtime.StopEndTurn}, nil
		})
	})
	h, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("host.Open: %v", err)
	}
	defer h.Close()
	if _, err := h.RunText(context.Background(), "", "ping"); err != nil {
		t.Fatalf("RunText: %v", err)
	}
	return captured
}

func TestHostOpenRegistersSubAgentToolByDefault(t *testing.T) {
	cwd := t.TempDir()

	// Enabled by default when workspace is active.
	tools := captureHostTools(t, Config{
		Cwd:            cwd,
		DisableSession: true,
		Config:         axlecfg.Config{DefaultModel: "deepseek/deepseek-flash"},
	})
	hasSubAgent := false
	for _, sp := range tools {
		if sp.Name == "subagent" && sp.Annotations.SubAgent && sp.Annotations.Concurrency == runtime.ToolConcurrencyParallel {
			hasSubAgent = true
		}
	}
	if !hasSubAgent {
		t.Fatalf("expected default host.Open to register parallel subagent tool, got %+v", tools)
	}

	// Disabled when [subagent] enabled = false.
	disabled := false
	toolsDisabled := captureHostTools(t, Config{
		Cwd:            cwd,
		DisableSession: true,
		Config: axlecfg.Config{
			DefaultModel: "deepseek/deepseek-flash",
			SubAgent:     axlecfg.SubAgentConfig{Enabled: &disabled},
		},
	})
	for _, sp := range toolsDisabled {
		if sp.Name == "subagent" {
			t.Fatalf("did not expect subagent tool when disabled in config")
		}
	}

	// Disabled when DisableWorkspace is true.
	toolsNoWS := captureHostTools(t, Config{
		DisableWorkspace: true,
		DisableSession:   true,
		Config:           axlecfg.Config{DefaultModel: "deepseek/deepseek-flash"},
	})
	for _, sp := range toolsNoWS {
		if sp.Name == "subagent" {
			t.Fatalf("did not expect subagent tool when DisableWorkspace=true")
		}
	}
}

func TestLoadRulesModeOverrideWritesRulesMode(t *testing.T) {
	dir := t.TempDir()
	policyPath := filepath.Join(dir, "permissions.json")
	if err := os.WriteFile(policyPath, []byte(`{"mode":"standard","command":{"allow":["customtool"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	pol, err := LoadRules(policyPath, dir, permission.ModeReadOnly)
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	if pol.Rules == nil || pol.Rules.Mode != permission.ModeReadOnly {
		t.Fatalf("expected --permission-mode to write Rules.Mode, got %+v", pol.Rules)
	}
	if len(pol.Rules.Command.Allow) != 1 || pol.Rules.Command.Allow[0] != "customtool" {
		t.Fatalf("expected file allow rules preserved, got %+v", pol.Rules.Command.Allow)
	}
}
