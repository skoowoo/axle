package permission_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

func TestModeEngineAndDenyOnAsk(t *testing.T) {
	ctx := context.Background()

	sup := permission.NewModeChecker(permission.ModeSupervised)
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

	ro := permission.NewModeChecker(permission.ModeReadOnly)
	if v, _ := ro.Evaluate(ctx, runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); v.Action != runtime.PermissionDeny {
		t.Fatalf("readonly mode should deny write, got %+v", v)
	}
	if v, _ := ro.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"touch a"}`)}, runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}); v.Action != runtime.PermissionDeny {
		t.Fatalf("readonly mode should deny mutating bash, got %+v", v)
	}

	std := permission.NewModeChecker(permission.ModeStandard)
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

	perm := permission.NewModeChecker(permission.ModePermissive)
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

	// Readonly Rules denies writes uniformly for edit/write.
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

	// 1. User-authored delta JSON with explicit ask=["git push"] survives ApplyMode(permissive),
	//    while explicit allow=["rm -rf tmp"] overrides ModeStandard's destructive category Ask.
	userCfg, err := permission.ParseRules([]byte(`{
		"mode": "standard",
		"command": {
			"allow": ["rm -rf tmp"],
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
	// Specific allow beats ModeStandard's preset destructive Ask.
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"rm", "-rf", "tmp"}, Cwd: ws}); dec.Action != runtime.PermissionAllow {
		t.Fatalf("expected explicit allow 'rm -rf tmp' to override preset destructive ask, got %+v", dec)
	}
	// Other destructive commands still Ask under ModeStandard.
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"rm", "-rf", "build"}, Cwd: ws}); dec.Action != runtime.PermissionAsk {
		t.Fatalf("expected 'rm -rf build' to still ask under ModeStandard, got %+v", dec)
	}
	// Immutable red lines cannot be overridden even by explicit allow.
	eng.AllowCommand("sudo")
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"sudo", "ls"}, Cwd: ws}); dec.Action != runtime.PermissionDeny {
		t.Fatalf("expected immutable hard deny 'sudo' to stay denied, got %+v", dec)
	}
	if err := eng.ApplyMode(permission.ModePermissive); err != nil {
		t.Fatal(err)
	}
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"git", "push", "origin", "main"}, Cwd: ws}); dec.Action != runtime.PermissionAsk {
		t.Fatalf("expected user-authored ask rule for git push preserved across ApplyMode(permissive), got %+v", dec)
	}
	// Preset ask (rm -rf build) is cleared cleanly by ApplyMode(permissive).
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"rm", "-rf", "build"}, Cwd: ws}); dec.Action != runtime.PermissionAllow {
		t.Fatalf("expected preset destructive ask cleared after ApplyMode(permissive), got %+v", dec)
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

	// 3. BuildEngine protects ~/.config/axle even when constructed from a minimal delta Rules.
	deltaEng, err := userCfg.BuildEngine(ws)
	if err != nil {
		t.Fatal(err)
	}
	if dec := deltaEng.EvalFile(agsh.FileRequest{Path: agsh.ExpandHome("~/.config/axle/config.toml"), Op: agsh.FileRead, Cwd: ws}); dec.Action != runtime.PermissionDeny {
		t.Fatalf("expected custom Rules engine to deny reading ~/.config/axle, got %+v", dec)
	}
}

func TestSubAgentPresetAndDefaultReadAccess(t *testing.T) {
	fc := permission.SubAgentPreset("/opt/docs")
	if fc.Mode != permission.ModeStandard || fc.Path.DefaultRead != "allow" || fc.Sandbox.Network != "none" || !fc.Sandbox.IsolateWrites {
		t.Fatalf("expected SubAgentPreset broad non-sensitive reads + strict write/net lockdown: %+v", fc)
	}
	if len(fc.Path.AllowRead) != 1 || fc.Path.AllowRead[0] != "/opt/docs" {
		t.Fatalf("unexpected AllowRead: %+v", fc.Path.AllowRead)
	}

	// Verify binary Path.DefaultRead ("allow" | "deny") in Rules.BuildEngine.
	ws := t.TempDir()
	ext := filepath.Join(t.TempDir(), "ext.txt")

	fcAllow, _ := permission.Preset(permission.ModeStandard)
	fcAllow.Path.DefaultRead = "allow"
	engAllow, err := fcAllow.BuildEngine(ws)
	if err != nil {
		t.Fatalf("BuildEngine(default_read=allow): %v", err)
	}
	if dec := engAllow.EvalFile(agsh.FileRequest{Path: ext, Op: agsh.FileRead, Cwd: ws}); dec.Action != runtime.PermissionAllow {
		t.Fatalf("expected non-sensitive outside read allowed under default_read=allow, got %+v", dec)
	}

	fcDeny, _ := permission.Preset(permission.ModeStandard)
	fcDeny.Path.DefaultRead = "deny"
	fcDeny.Sandbox.IsolateWrites = true
	engDeny, err := fcDeny.BuildEngine(ws)
	if err != nil {
		t.Fatalf("BuildEngine(default_read=deny): %v", err)
	}
	if dec := engDeny.EvalFile(agsh.FileRequest{Path: ext, Op: agsh.FileRead, Cwd: ws}); dec.Action != runtime.PermissionDeny {
		t.Fatalf("expected read outside workspace Denied under default_read=deny, got %+v", dec)
	}

	for _, bad := range []string{"ask", "bogus"} {
		fcBad, _ := permission.Preset(permission.ModeStandard)
		fcBad.Path.DefaultRead = bad
		if _, err := fcBad.BuildEngine(ws); err == nil {
			t.Fatalf("expected error for invalid path.default_read %q", bad)
		}
	}
}

func TestPathGuardRemoveRuleOnEngine(t *testing.T) {
	ws := t.TempDir()
	fc, _ := permission.Preset(permission.ModeStandard)
	eng, err := fc.BuildEngine(ws)
	if err != nil {
		t.Fatal(err)
	}

	eng.PathGuard().AddRule(agsh.BoundaryRule{Name: "deny-secret", Deny: true, Op: agsh.FileRead, Path: "secret.txt"})
	if dec := eng.EvalFile(agsh.FileRequest{Path: "secret.txt", Op: agsh.FileRead, Cwd: ws}); dec.Action != runtime.PermissionDeny {
		t.Fatalf("expected Deny before RemoveRule, got %+v", dec)
	}
	if !eng.PathGuard().RemoveRule("deny-secret") {
		t.Fatal("expected PathGuard.RemoveRule(deny-secret) to return true")
	}
	if eng.PathGuard().RemoveRule("nonexistent") {
		t.Fatal("expected PathGuard.RemoveRule(nonexistent) to return false")
	}
	if dec := eng.EvalFile(agsh.FileRequest{Path: "secret.txt", Op: agsh.FileRead, Cwd: ws}); dec.Action != runtime.PermissionAllow {
		t.Fatalf("expected Allow after removing Deny path rule, got %+v", dec)
	}
}

func TestEvalScriptDynamicArgsUnderStandardPreFlight(t *testing.T) {
	ws := t.TempDir()
	fc, _ := permission.Preset(permission.ModeStandard)
	eng, err := fc.BuildEngine(ws)
	if err != nil {
		t.Fatal(err)
	}
	// Ordinary commands with dynamic args should not spuriously suspend under ModeStandard.
	planGo := eng.EvalScript("go test ./$PKG", ws)
	if planGo.Overall != runtime.PermissionAllow {
		t.Fatalf("expected 'go test ./$PKG' allowed pre-flight in standard mode, got %+v", planGo)
	}
	// Rule-sensitive commands (rm, git) with dynamic args stay conservative (Ask).
	planRM := eng.EvalScript("rm $FLAGS build", ws)
	if planRM.Overall != runtime.PermissionAsk {
		t.Fatalf("expected 'rm $FLAGS build' to ask pre-flight in standard mode, got %+v", planRM)
	}
	planGit := eng.EvalScript("git $SUB origin main", ws)
	if planGit.Overall != runtime.PermissionAsk {
		t.Fatalf("expected 'git $SUB origin main' to ask pre-flight in standard mode, got %+v", planGit)
	}
}

func TestEvaluateDoesNotBypassReadOnlyByToolName(t *testing.T) {
	std := permission.NewModeChecker(permission.ModeStandard)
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
	ro := permission.NewModeChecker(permission.ModeReadOnly)
	decRO, err := ro.Evaluate(
		context.Background(),
		runtime.ToolCall{Name: "read"},
		runtime.ToolSpec{Name: "read", ReadOnly: false},
	)
	if err != nil || decRO.Action != runtime.PermissionDeny {
		t.Fatalf("expected non-ReadOnly custom tool named 'read' to be denied in ModeReadOnly, got dec=%+v err=%v", decRO, err)
	}
}

func TestEngineBashAdmissionDefersToHooksUnlessPreflight(t *testing.T) {
	eng := permission.NewEngine(permission.EngineConfig{Mode: permission.ModeStandard})
	bash := runtime.ToolSpec{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}
	call := runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"rm -rf build"}`)}

	dec, err := eng.Evaluate(context.Background(), call, bash)
	if err != nil || dec.Action != runtime.PermissionAllow {
		t.Fatalf("sync bash admission should allow and defer to hooks, got dec=%+v err=%v", dec, err)
	}

	eng.EnableShellPreflight()
	dec, err = eng.Evaluate(context.Background(), call, bash)
	if err != nil || dec.Action != runtime.PermissionAsk {
		t.Fatalf("preflight bash should ask on destructive command, got dec=%+v err=%v", dec, err)
	}
}

func TestEngineEvaluatesPoliciesBeforeMode(t *testing.T) {
	eng := permission.NewEngine(permission.EngineConfig{
		Mode: permission.ModeStandard,
		Checkers: []runtime.PermissionChecker{
			runtime.PermissionCheckerFunc(func(_ context.Context, call runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
				if call.Name == "delete_order" {
					return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "blocked by policy"}, nil
				}
				return runtime.PermissionDecision{Action: runtime.PermissionPass}, nil
			}),
		},
	})
	dec, err := eng.Evaluate(context.Background(), runtime.ToolCall{Name: "delete_order"}, runtime.ToolSpec{Name: "delete_order"})
	if err != nil || dec.Action != runtime.PermissionDeny {
		t.Fatalf("expected policy deny ahead of standard allow, got dec=%+v err=%v", dec, err)
	}
	dec, err = eng.Evaluate(context.Background(), runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"})
	if err != nil || dec.Action != runtime.PermissionAllow {
		t.Fatalf("expected PermissionPass to fall through to standard write allow, got dec=%+v err=%v", dec, err)
	}
}

func TestEngineSetCheckersConcurrentAndPreservedAcrossApplyMode(t *testing.T) {
	denySpecial := runtime.PermissionCheckerFunc(func(_ context.Context, call runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
		if call.Name == "special" {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "blocked"}, nil
		}
		return runtime.PermissionDecision{Action: runtime.PermissionPass}, nil
	})
	eng := permission.NewEngine(permission.EngineConfig{
		Mode:     permission.ModeStandard,
		Checkers: []runtime.PermissionChecker{denySpecial},
	})
	if err := eng.ApplyMode(permission.ModePermissive); err != nil {
		t.Fatalf("ApplyMode: %v", err)
	}
	dec, err := eng.Evaluate(context.Background(), runtime.ToolCall{Name: "special"}, runtime.ToolSpec{Name: "special"})
	if err != nil || dec.Action != runtime.PermissionDeny {
		t.Fatalf("expected checker preserved across ApplyMode, got dec=%+v err=%v", dec, err)
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			eng.SetCheckers([]runtime.PermissionChecker{denySpecial})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_ = eng.ApplyMode(permission.ModeStandard)
			_ = eng.ApplyMode(permission.ModePermissive)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_, _ = eng.Evaluate(context.Background(), runtime.ToolCall{Name: "special"}, runtime.ToolSpec{Name: "special"})
		}
	}()
	wg.Wait()
}

func TestBuildShellConfigNilEngineHonorsReadOnlyMode(t *testing.T) {
	rules := permission.Rules{Mode: permission.ModeReadOnly}
	cfg, err := rules.BuildShellConfig(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("BuildShellConfig(readonly, nil): %v", err)
	}
	if !cfg.ReadOnly {
		t.Fatal("expected cfg.ReadOnly=true when Rules.Mode is readonly and eng is nil")
	}
	if cfg.Sandbox.Network != agsh.NetworkNone {
		t.Fatalf("expected cfg.Sandbox.Network=none in readonly mode, got %v", cfg.Sandbox.Network)
	}
	invalid := permission.Rules{Mode: "bogus"}
	if _, err := invalid.BuildShellConfig(t.TempDir(), nil); err == nil {
		t.Fatal("expected error for invalid Mode when eng is nil")
	}
}

func TestShellHooksApprovedCallDoesNotBypassDynamicAskCommand(t *testing.T) {
	dir := t.TempDir()
	rules := permission.Rules{
		Mode:    permission.ModeSupervised,
		Sandbox: permission.SandboxRules{Backend: "off"},
	}
	eng, err := rules.BuildEngine(dir)
	if err != nil {
		t.Fatal(err)
	}
	rtCfg, err := rules.BuildShellConfig(dir, eng)
	if err != nil {
		t.Fatal(err)
	}
	rtCfg.Hooks = permission.NewShellHooks(eng, runtime.DenyApprover(), nil)
	sh, err := agsh.New(rtCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()

	// Under WithApprovedCall, a dynamic command that resolves at runtime to an
	// Ask command (touch foo) must NOT be silently bypassed because it was not
	// statically visible in the pre-approved script plan.
	ctx := runtime.WithApprovedCall(context.Background())
	res := sh.Run(ctx, `cmd=touch; $cmd sneaky.txt`)
	if res.ExitCode == 0 {
		t.Fatalf("expected dynamic Ask command to be denied under DenyApprover even with ApprovedCall, got res=%+v", res)
	}
}
