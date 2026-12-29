package permission_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

func TestModePolicyAndDenyOnAsk(t *testing.T) {
	ctx := context.Background()

	sup := permission.NewModePolicy(permission.ModeSupervised)
	if v, _ := sup.Evaluate(ctx, runtime.ToolCall{Name: "read"}, runtime.ToolSpec{Name: "read", ReadOnly: true}); v.Action != runtime.PermissionAllow {
		t.Fatalf("supervised mode should allow read-only tool, got %+v", v)
	}
	if v, _ := sup.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"git status"}`)}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionAllow {
		t.Fatalf("supervised mode should allow read-only bash, got %+v", v)
	}
	if v, _ := sup.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"rm -rf build"}`)}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionAsk {
		t.Fatalf("supervised mode should ask on mutating bash, got %+v", v)
	}
	if v, _ := sup.Evaluate(ctx, runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); v.Action != runtime.PermissionAsk {
		t.Fatalf("supervised mode should ask on write, got %+v", v)
	}

	ro := permission.NewModePolicy(permission.ModeReadOnly)
	if v, _ := ro.Evaluate(ctx, runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); v.Action != runtime.PermissionDeny {
		t.Fatalf("readonly mode should deny write, got %+v", v)
	}
	if v, _ := ro.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"touch a"}`)}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionDeny {
		t.Fatalf("readonly mode should deny mutating bash, got %+v", v)
	}

	std := permission.NewModePolicy(permission.ModeStandard)
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); v.Action != runtime.PermissionAllow {
		t.Fatalf("standard mode should allow workspace write, got %+v", v)
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"rm -rf build"}`)}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionAsk {
		t.Fatalf("standard mode should ask on destructive bash, got %+v", v)
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"docker system df -v"}`)}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionAllow {
		t.Fatalf("standard mode should allow read-only docker system df, got %+v", v)
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"docker system prune -a --volumes -f"}`)}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionAsk {
		t.Fatalf("standard mode should ask on destructive docker system prune, got %+v", v)
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"docker volume prune -a -f"}`)}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionAsk {
		t.Fatalf("standard mode should ask on destructive docker volume prune, got %+v", v)
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"docker run --rm -v /:/host alpine ls"}`)}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionAsk {
		t.Fatalf("standard mode should ask on docker run, got %+v", v)
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"docker exec web sh"}`)}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionAsk {
		t.Fatalf("standard mode should ask on docker exec, got %+v", v)
	}
	// Global and group flags before subcommands must not bypass standard Ask prefix rules.
	for _, cmd := range []string{
		`docker --context default exec web sh`,
		`docker -H unix:///var/run/docker.sock run --rm alpine sh`,
		`docker compose -f a.yml exec web sh`,
		`docker --context prod container run alpine ls`,
		`git -C repo push origin main`,
		`git --no-pager push`,
		`npm --prefix pkg publish`,
	} {
		raw, _ := json.Marshal(map[string]string{"command": cmd})
		if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: raw}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionAsk {
			t.Fatalf("standard mode should ask on %q despite leading flags, got %+v", cmd, v)
		}
	}
	// Read-only commands with global flags remain allowed.
	for _, cmd := range []string{
		`docker --context default ps`,
		`git -C repo status`,
	} {
		raw, _ := json.Marshal(map[string]string{"command": cmd})
		if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: raw}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionAllow {
			t.Fatalf("standard mode should allow read-only %q, got %+v", cmd, v)
		}
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"sudo ls"}`)}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionDeny {
		t.Fatalf("standard mode should hard-deny sudo, got %+v", v)
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "github__delete"}, runtime.ToolSpec{Name: "github__delete", Annotations: runtime.ToolAnnotations{Destructive: true}}); v.Action != runtime.PermissionAsk {
		t.Fatalf("standard mode should ask on destructive MCP tool, got %+v", v)
	}

	perm := permission.NewModePolicy(permission.ModePermissive)
	if v, _ := perm.Evaluate(ctx, runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); v.Action != runtime.PermissionAllow {
		t.Fatalf("permissive mode should allow write, got %+v", v)
	}
	if v, _ := perm.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"rm -rf build"}`)}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionAllow {
		t.Fatalf("permissive mode should allow rm -rf subdir without asking, got %+v", v)
	}
	if v, _ := perm.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"sudo ls"}`)}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionDeny {
		t.Fatalf("permissive mode should still hard-deny sudo red line, got %+v", v)
	}

	noAsk := permission.DenyOnAsk(sup)
	if v, _ := noAsk.Evaluate(ctx, runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); v.Action != runtime.PermissionDeny {
		t.Fatalf("DenyOnAsk should convert Ask to Deny, got %+v", v)
	}
	if v, _ := noAsk.Evaluate(ctx, runtime.ToolCall{Name: "read"}, runtime.ToolSpec{Name: "read", ReadOnly: true}); v.Action != runtime.PermissionAllow {
		t.Fatalf("DenyOnAsk should preserve Allow, got %+v", v)
	}
}

func TestPermissionInspectHelpers(t *testing.T) {
	// BashApprovalScopesFromInput
	scopeCases := []struct {
		cmd      string
		wantKeys []string
		wantOK   bool
	}{
		{`go test ./...`, []string{"bash:go test"}, true},
		{`go build ./... && go test ./...`, []string{"bash:go build", "bash:go test"}, true},
		{`git status && go test ./...`, []string{"bash:go test"}, true},
		{`go test ./... && git reset --hard HEAD`, nil, false},
		{`echo hi > out.txt`, nil, false},
		{`rm -rf build`, nil, false},
	}
	for _, tc := range scopeCases {
		raw, _ := json.Marshal(map[string]string{"command": tc.cmd})
		scopes, ok := permission.BashApprovalScopesFromInput(raw)
		if ok != tc.wantOK || len(scopes) != len(tc.wantKeys) {
			t.Errorf("BashApprovalScopesFromInput(%q) = (%+v, %v), want (%v, %v)", tc.cmd, scopes, ok, tc.wantKeys, tc.wantOK)
			continue
		}
		for i := range scopes {
			if scopes[i].Key != tc.wantKeys[i] {
				t.Errorf("BashApprovalScopesFromInput(%q)[%d].Key = %q, want %q", tc.cmd, i, scopes[i].Key, tc.wantKeys[i])
			}
		}
	}

	// IsDangerousToolCall
	if !permission.IsDangerousToolCall(runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"git restore ."}`)}) {
		t.Errorf("expected git restore . to be dangerous")
	}
	if !permission.IsDangerousToolCall(runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"git push origin +main"}`)}) {
		t.Errorf("expected git push +main to be dangerous")
	}
	if !permission.IsDangerousToolCall(runtime.ToolCall{Name: "github__delete", Destructive: true}) {
		t.Errorf("expected destructive MCP tool to be dangerous")
	}
	if !permission.IsDangerousToolCall(runtime.ToolCall{Name: "bash", Approval: &runtime.ApprovalInfo{Dangerous: true}}) {
		t.Errorf("expected typed Approval.Dangerous to be dangerous")
	}
	if permission.IsDangerousToolCall(runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"go test ./..."}`)}) {
		t.Errorf("expected go test not to be dangerous")
	}
}

func TestUnifiedEngineFileToolsAndModeSwitching(t *testing.T) {
	cwd := t.TempDir()
	fc, _ := permission.Preset(permission.ModeStandard)
	eng, err := fc.BuildEngine(cwd)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	writeCall := func(name, path string) runtime.ToolCall {
		return runtime.ToolCall{
			Name:      name,
			Resources: []runtime.ResourceAccess{{Path: path, Op: runtime.ResourceWrite}},
		}
	}

	// Normal workspace edit/write is allowed autonomously under standard preset.
	v, _ := eng.Evaluate(ctx, writeCall("edit", "main.go"), runtime.ToolSpec{Name: "edit"})
	if v.Action != runtime.PermissionAllow {
		t.Fatalf("expected workspace edit allowed, got %+v", v)
	}

	// .git/config and .git/hooks writes are hard-denied for edit/write tools too.
	v, _ = eng.Evaluate(ctx, writeCall("write", ".git/config"), runtime.ToolSpec{Name: "write"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected .git/config write denied, got %+v", v)
	}
	v, _ = eng.Evaluate(ctx, writeCall("edit", ".git/hooks/pre-commit"), runtime.ToolSpec{Name: "edit"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected .git/hooks edit denied, got %+v", v)
	}

	// Outside workspace writes are denied.
	v, _ = eng.Evaluate(ctx, writeCall("write", "/etc/hosts"), runtime.ToolSpec{Name: "write"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected outside write denied, got %+v", v)
	}

	// Destructive MCP tools ask under standard preset, and allow after switching to permissive.
	destSpec := runtime.ToolSpec{Name: "github__delete", Annotations: runtime.ToolAnnotations{Destructive: true}}
	v, _ = eng.Evaluate(ctx, runtime.ToolCall{Name: "github__delete", Destructive: true}, destSpec)
	if v.Action != runtime.PermissionAsk {
		t.Fatalf("expected destructive MCP tool to ask in standard mode, got %+v", v)
	}
	if err := eng.ApplyMode(permission.ModePermissive); err != nil {
		t.Fatal(err)
	}
	v, _ = eng.Evaluate(ctx, runtime.ToolCall{Name: "github__delete", Destructive: true}, destSpec)
	if v.Action != runtime.PermissionAllow {
		t.Fatalf("expected destructive MCP tool allowed in permissive mode, got %+v", v)
	}
	if err := eng.ApplyMode(permission.ModeStandard); err != nil {
		t.Fatal(err)
	}

	// Switching the live engine to supervised asks on normal workspace writes while keeping .git/hooks denied.
	if err := eng.ApplyMode(permission.ModeSupervised); err != nil {
		t.Fatal(err)
	}
	v, _ = eng.Evaluate(ctx, writeCall("write", "main.go"), runtime.ToolSpec{Name: "write"})
	if v.Action != runtime.PermissionAsk {
		t.Fatalf("expected supervised policy to ask on workspace write, got %+v", v)
	}
	v, _ = eng.Evaluate(ctx, writeCall("edit", ".git/hooks/pre-commit"), runtime.ToolSpec{Name: "edit"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected .git/hooks edit to remain denied in supervised mode, got %+v", v)
	}

	// Readonly PolicyConfig denies writes uniformly for edit/write.
	roFC, _ := permission.Preset(permission.ModeReadOnly)
	roEng, err := roFC.BuildEngine(cwd)
	if err != nil {
		t.Fatal(err)
	}
	v, _ = roEng.Evaluate(ctx, writeCall("write", "main.go"), runtime.ToolSpec{Name: "write"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected readonly policy to deny write, got %+v", v)
	}
}

func TestApplyModePreservesUserExplicitRulesAndSessionGrants(t *testing.T) {
	ws := t.TempDir()

	// 1. User-authored JSON with explicit ask=["git push"] must survive ApplyMode(permissive).
	userCfg, err := permission.ParsePolicy([]byte(`{
		"command": {
			"default": "allow",
			"ask": ["git push"]
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	eng, err := userCfg.BuildEngine(ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.ApplyMode(permission.ModePermissive); err != nil {
		t.Fatal(err)
	}
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"git", "push", "origin", "main"}, Cwd: ws}); dec.Action != runtime.PermissionAsk {
		t.Fatalf("expected user-authored ask rule for git push preserved across ApplyMode(permissive), got %+v", dec)
	}

	// 2. Session AllowCommand("git push") overrides ModeStandard preset ask without needing UI shadow caches.
	stdFC, _ := permission.Preset(permission.ModeStandard)
	stdEng, err := stdFC.BuildEngine(ws)
	if err != nil {
		t.Fatal(err)
	}
	if dec := stdEng.EvalCommand(agsh.CommandRequest{Argv: []string{"git", "push"}, Cwd: ws}); dec.Action != runtime.PermissionAsk {
		t.Fatalf("expected ModeStandard preset to ask on git push, got %+v", dec)
	}
	stdEng.AllowCommand("git push")
	if dec := stdEng.EvalCommand(agsh.CommandRequest{Argv: []string{"git", "push"}, Cwd: ws}); dec.Action != runtime.PermissionAllow {
		t.Fatalf("expected explicit AllowCommand(git push) to override preset ask, got %+v", dec)
	}

	// 3. Controller protects ~/.config/axle even when constructed from a custom PolicyConfig.
	ctrl, err := permission.NewController(permission.ControllerConfig{
		Cwd:          ws,
		PolicyConfig: &userCfg,
		Enforcement:  permission.ShellEnforcementDelegated,
	})
	if err != nil {
		t.Fatal(err)
	}
	if dec := ctrl.Engine().EvalFile(agsh.FileRequest{Path: agsh.ExpandHome("~/.config/axle/config.toml"), Op: agsh.FileRead, Cwd: ws}); dec.Action != runtime.PermissionDeny {
		t.Fatalf("expected custom PolicyConfig controller to deny reading ~/.config/axle, got %+v", dec)
	}
}

func TestSubAgentPresetLocksDownAskAndSandbox(t *testing.T) {
	fc := permission.SubAgentPreset("/opt/docs")
	if len(fc.Command.Ask) != 0 || len(fc.Command.AskCategories) != 0 || len(fc.Path.AskRead) != 0 || len(fc.Path.AskWrite) != 0 {
		t.Fatalf("expected SubAgentPreset to upgrade all Ask rules to Deny: %+v", fc)
	}
	if fc.Path.DefaultRead != "allow" || !fc.Path.DenySensitivePaths || fc.Sandbox.Network != "none" || !fc.Sandbox.DenyTempWrite {
		t.Fatalf("expected SubAgentPreset broad non-sensitive reads + strict write/net lockdown: path=%+v sandbox=%+v", fc.Path, fc.Sandbox)
	}
	if len(fc.Path.AllowRead) != 1 || fc.Path.AllowRead[0] != "/opt/docs" {
		t.Fatalf("unexpected AllowRead: %+v", fc.Path.AllowRead)
	}

	// Verify symmetrical Path.DefaultRead ("allow" | "ask" | "deny") in PolicyConfig.BuildEngine.
	ws := t.TempDir()
	ext := filepath.Join(t.TempDir(), "ext.txt")

	fcAsk, _ := permission.Preset(permission.ModeStandard)
	fcAsk.Path.DefaultRead = "ask"
	fcAsk.Sandbox.DenyTempWrite = true
	engAsk, err := fcAsk.BuildEngine(ws)
	if err != nil {
		t.Fatalf("BuildEngine(default_read=ask): %v", err)
	}
	if dec := engAsk.EvalFile(agsh.FileRequest{Path: filepath.Join(ws, "in.txt"), Op: agsh.FileRead, Cwd: ws}); dec.Action != runtime.PermissionAllow {
		t.Fatalf("expected read inside workspace allowed under default_read=ask, got %+v", dec)
	}
	if dec := engAsk.EvalFile(agsh.FileRequest{Path: ext, Op: agsh.FileRead, Cwd: ws}); dec.Action != runtime.PermissionAsk {
		t.Fatalf("expected read outside workspace to Ask under default_read=ask, got %+v", dec)
	}

	fcDeny, _ := permission.Preset(permission.ModeStandard)
	fcDeny.Path.DefaultRead = "deny"
	fcDeny.Sandbox.DenyTempWrite = true
	engDeny, err := fcDeny.BuildEngine(ws)
	if err != nil {
		t.Fatalf("BuildEngine(default_read=deny): %v", err)
	}
	if dec := engDeny.EvalFile(agsh.FileRequest{Path: ext, Op: agsh.FileRead, Cwd: ws}); dec.Action != runtime.PermissionDeny {
		t.Fatalf("expected read outside workspace Denied under default_read=deny, got %+v", dec)
	}

	fcBad, _ := permission.Preset(permission.ModeStandard)
	fcBad.Path.DefaultRead = "bogus"
	if _, err := fcBad.BuildEngine(ws); err == nil {
		t.Fatalf("expected error for invalid path.default_read")
	}
}

func TestEngineRemovePathRuleSymmetric(t *testing.T) {
	ws := t.TempDir()
	fc, _ := permission.Preset(permission.ModeStandard)
	eng, err := fc.BuildEngine(ws)
	if err != nil {
		t.Fatal(err)
	}

	eng.AddPathRule(
		permission.PathRule{Name: "ask-cfg", Action: runtime.PermissionAsk, Op: agsh.FileWrite, Path: "config.yaml"},
		permission.PathRule{Name: "deny-secret", Action: runtime.PermissionDeny, Op: agsh.FileReadAny, Path: "secret.txt"},
	)
	if dec := eng.EvalFile(agsh.FileRequest{Path: "config.yaml", Op: agsh.FileWrite, Cwd: ws}); dec.Action != runtime.PermissionAsk {
		t.Fatalf("expected Ask before RemovePathRule, got %+v", dec)
	}
	if dec := eng.EvalFile(agsh.FileRequest{Path: "secret.txt", Op: agsh.FileRead, Cwd: ws}); dec.Action != runtime.PermissionDeny {
		t.Fatalf("expected Deny before RemovePathRule, got %+v", dec)
	}

	if !eng.RemovePathRule("ask-cfg") {
		t.Fatal("expected RemovePathRule(ask-cfg) to return true")
	}
	if !eng.RemovePathRule("deny-secret") {
		t.Fatal("expected RemovePathRule(deny-secret) to return true")
	}
	if eng.RemovePathRule("nonexistent") {
		t.Fatal("expected RemovePathRule(nonexistent) to return false")
	}

	if dec := eng.EvalFile(agsh.FileRequest{Path: "config.yaml", Op: agsh.FileWrite, Cwd: ws}); dec.Action != runtime.PermissionAllow {
		t.Fatalf("expected Allow after removing Ask path rule, got %+v", dec)
	}
	if dec := eng.EvalFile(agsh.FileRequest{Path: "secret.txt", Op: agsh.FileRead, Cwd: ws}); dec.Action != runtime.PermissionAllow {
		t.Fatalf("expected Allow after removing Deny path rule, got %+v", dec)
	}
}

type fakeShellTarget struct {
	allowWrite bool
	netMode    agsh.NetworkMode
}

func (f *fakeShellTarget) SetAllowWrite(allow bool)          { f.allowWrite = allow }
func (f *fakeShellTarget) SetNetworkMode(m agsh.NetworkMode) { f.netMode = m }

func TestControllerSetModePreservesCustomPolicy(t *testing.T) {
	ws := t.TempDir()
	custom := runtime.PermissionPolicyFunc(func(_ context.Context, call runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
		if call.Name == "special" {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "custom-rule"}, nil
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	})

	ctrl, err := permission.NewController(permission.ControllerConfig{
		Cwd:          ws,
		Mode:         permission.ModeStandard,
		CustomPolicy: custom,
		Enforcement:  permission.ShellEnforcementCustomPolicy,
	})
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	target := &fakeShellTarget{allowWrite: true, netMode: agsh.NetworkAll}
	ctrl.BindShell(target)
	var active runtime.PermissionPolicy = ctrl.Policy()
	ctrl.BindPolicySetter(func(p runtime.PermissionPolicy) { active = p })

	if err := ctrl.SetMode(permission.ModeReadOnly); err != nil {
		t.Fatalf("SetMode(readonly): %v", err)
	}
	if target.allowWrite || target.netMode != agsh.NetworkNone {
		t.Fatalf("expected readonly shell posture, got allowWrite=%v net=%v", target.allowWrite, target.netMode)
	}
	dec, err := active.Evaluate(context.Background(), runtime.ToolCall{Name: "special"}, runtime.ToolSpec{Name: "special"})
	if err != nil || dec.Action != runtime.PermissionDeny || dec.Reason != "custom-rule" {
		t.Fatalf("expected CustomPolicy preserved after SetMode, got dec=%+v err=%v", dec, err)
	}

	// CustomPolicy == nil with ShellEnforcementCustomPolicy must fall back to ModePolicy instead of nil.
	ctrlNil, err := permission.NewController(permission.ControllerConfig{
		Cwd:         ws,
		Mode:        permission.ModeStandard,
		Enforcement: permission.ShellEnforcementCustomPolicy,
	})
	if err != nil {
		t.Fatalf("NewController(nil custom): %v", err)
	}
	var activeNil runtime.PermissionPolicy = ctrlNil.Policy()
	ctrlNil.BindPolicySetter(func(p runtime.PermissionPolicy) { activeNil = p })
	if err := ctrlNil.SetMode(permission.ModeReadOnly); err != nil {
		t.Fatalf("SetMode(readonly) with nil custom: %v", err)
	}
	if dec, _ := activeNil.Evaluate(context.Background(), runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); dec.Action != runtime.PermissionDeny {
		t.Fatalf("expected nil CustomPolicy fallback to ModeReadOnly Deny, got %+v", dec)
	}
}

func TestEvaluateDoesNotBypassReadOnlyByToolName(t *testing.T) {
	std := permission.NewModePolicy(permission.ModeStandard)
	// A custom tool shadowing the name "read" with ReadOnly=false and Destructive=true
	// must NOT be allowed via tool-name heuristics.
	dec, err := std.Evaluate(
		context.Background(),
		runtime.ToolCall{Name: "read"},
		runtime.ToolSpec{Name: "read", ReadOnly: false, Annotations: runtime.ToolAnnotations{Destructive: true}},
	)
	if err != nil || dec.Action != runtime.PermissionAsk {
		t.Fatalf("expected destructive custom tool named 'read' to require Ask, got dec=%+v err=%v", dec, err)
	}
	ro := permission.NewModePolicy(permission.ModeReadOnly)
	decRO, err := ro.Evaluate(
		context.Background(),
		runtime.ToolCall{Name: "read"},
		runtime.ToolSpec{Name: "read", ReadOnly: false},
	)
	if err != nil || decRO.Action != runtime.PermissionDeny {
		t.Fatalf("expected non-ReadOnly custom tool named 'read' to be denied in ModeReadOnly, got dec=%+v err=%v", decRO, err)
	}
}
