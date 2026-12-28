package permission_test

import (
	"context"
	"encoding/json"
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
	if v, _ := sup.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"git status"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionAllow {
		t.Fatalf("supervised mode should allow read-only bash, got %+v", v)
	}
	if v, _ := sup.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"rm -rf build"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionAsk {
		t.Fatalf("supervised mode should ask on mutating bash, got %+v", v)
	}
	if v, _ := sup.Evaluate(ctx, runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); v.Action != runtime.PermissionAsk {
		t.Fatalf("supervised mode should ask on write, got %+v", v)
	}

	ro := permission.NewModePolicy(permission.ModeReadOnly)
	if v, _ := ro.Evaluate(ctx, runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); v.Action != runtime.PermissionDeny {
		t.Fatalf("readonly mode should deny write, got %+v", v)
	}
	if v, _ := ro.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"touch a"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionDeny {
		t.Fatalf("readonly mode should deny mutating bash, got %+v", v)
	}

	std := permission.NewModePolicy(permission.ModeStandard)
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); v.Action != runtime.PermissionAllow {
		t.Fatalf("standard mode should allow workspace write, got %+v", v)
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"rm -rf build"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionAsk {
		t.Fatalf("standard mode should ask on destructive bash, got %+v", v)
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"docker system df -v"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionAllow {
		t.Fatalf("standard mode should allow read-only docker system df, got %+v", v)
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"docker system prune -a --volumes -f"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionAsk {
		t.Fatalf("standard mode should ask on destructive docker system prune, got %+v", v)
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"docker volume prune -a -f"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionAsk {
		t.Fatalf("standard mode should ask on destructive docker volume prune, got %+v", v)
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"docker run --rm -v /:/host alpine ls"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionAsk {
		t.Fatalf("standard mode should ask on docker run, got %+v", v)
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"docker exec web sh"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionAsk {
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
		if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: raw}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionAsk {
			t.Fatalf("standard mode should ask on %q despite leading flags, got %+v", cmd, v)
		}
	}
	// Read-only commands with global flags remain allowed.
	for _, cmd := range []string{
		`docker --context default ps`,
		`git -C repo status`,
	} {
		raw, _ := json.Marshal(map[string]string{"command": cmd})
		if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: raw}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionAllow {
			t.Fatalf("standard mode should allow read-only %q, got %+v", cmd, v)
		}
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"sudo ls"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionDeny {
		t.Fatalf("standard mode should hard-deny sudo, got %+v", v)
	}
	if v, _ := std.Evaluate(ctx, runtime.ToolCall{Name: "github__delete"}, runtime.ToolSpec{Name: "github__delete", Meta: map[string]any{"destructiveHint": true}}); v.Action != runtime.PermissionAsk {
		t.Fatalf("standard mode should ask on destructive MCP tool, got %+v", v)
	}

	perm := permission.NewModePolicy(permission.ModePermissive)
	if v, _ := perm.Evaluate(ctx, runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); v.Action != runtime.PermissionAllow {
		t.Fatalf("permissive mode should allow write, got %+v", v)
	}
	if v, _ := perm.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"rm -rf build"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionAllow {
		t.Fatalf("permissive mode should allow rm -rf subdir without asking, got %+v", v)
	}
	if v, _ := perm.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"sudo ls"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionDeny {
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
		keys, _, ok := permission.BashApprovalScopesFromInput(raw)
		if ok != tc.wantOK || len(keys) != len(tc.wantKeys) {
			t.Errorf("BashApprovalScopesFromInput(%q) = (%v, %v), want (%v, %v)", tc.cmd, keys, ok, tc.wantKeys, tc.wantOK)
			continue
		}
		for i := range keys {
			if keys[i] != tc.wantKeys[i] {
				t.Errorf("BashApprovalScopesFromInput(%q)[%d] = %q, want %q", tc.cmd, i, keys[i], tc.wantKeys[i])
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
	if !permission.IsDangerousToolCall(runtime.ToolCall{Name: "github__delete", Meta: map[string]any{"destructiveHint": true}}) {
		t.Errorf("expected destructiveHint=true MCP tool to be dangerous")
	}
	if permission.IsDangerousToolCall(runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"go test ./..."}`)}) {
		t.Errorf("expected go test not to be dangerous")
	}

	// IsReadOnlyToolCall (including cd + glob + gofmt -l/-d)
	roCases := []struct {
		name string
		cmd  string
		want bool
	}{
		{"read", "", true},
		{"edit", "", false},
		{"bash", `cd /Users/demo/repo && sed -n 1,40p main.go`, true},
		{"bash", `grep -rn "EnvConfig" agsh/*.go agsh/runtime/*.go | head -20`, true},
		{"bash", `gofmt -l . ; cd agsh && gofmt -l .`, true},
		{"bash", `docker system df -v`, true},
		{"bash", `docker buildx du --verbose`, true},
		{"bash", `docker volume ls`, true},
		{"bash", `docker volume prune -a -f`, false},
		{"bash", `gofmt -d tui/app.go | head -30`, true},
		{"bash", `gofmt -w tui/app.go`, false},
		{"bash", `git commit -m "hi"`, false},
		{"bash", `echo hi > out.txt`, false},
		{"bash", `echo $(rm -rf foo)`, false},
	}
	for _, tc := range roCases {
		var raw json.RawMessage
		if tc.cmd != "" {
			raw, _ = json.Marshal(map[string]string{"command": tc.cmd})
		}
		if got := permission.IsReadOnlyToolCall(tc.name, raw); got != tc.want {
			t.Errorf("IsReadOnlyToolCall(%q, %q) = %v, want %v", tc.name, tc.cmd, got, tc.want)
		}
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

	// Normal workspace edit/write is allowed autonomously under standard preset.
	v, _ := eng.Evaluate(ctx, runtime.ToolCall{Name: "edit", Input: json.RawMessage(`{"path":"main.go"}`)}, runtime.ToolSpec{Name: "edit"})
	if v.Action != runtime.PermissionAllow {
		t.Fatalf("expected workspace edit allowed, got %+v", v)
	}

	// .git/config and .git/hooks writes are hard-denied for edit/write tools too.
	v, _ = eng.Evaluate(ctx, runtime.ToolCall{Name: "write", Input: json.RawMessage(`{"path":".git/config"}`)}, runtime.ToolSpec{Name: "write"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected .git/config write denied, got %+v", v)
	}
	v, _ = eng.Evaluate(ctx, runtime.ToolCall{Name: "edit", Input: json.RawMessage(`{"path":".git/hooks/pre-commit"}`)}, runtime.ToolSpec{Name: "edit"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected .git/hooks edit denied, got %+v", v)
	}

	// Outside workspace writes are denied.
	v, _ = eng.Evaluate(ctx, runtime.ToolCall{Name: "write", Input: json.RawMessage(`{"path":"/etc/hosts"}`)}, runtime.ToolSpec{Name: "write"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected outside write denied, got %+v", v)
	}

	// Destructive MCP tools ask under standard preset, and allow after switching to permissive.
	destSpec := runtime.ToolSpec{Name: "github__delete", Meta: map[string]any{"destructiveHint": true}}
	v, _ = eng.Evaluate(ctx, runtime.ToolCall{Name: "github__delete"}, destSpec)
	if v.Action != runtime.PermissionAsk {
		t.Fatalf("expected destructive MCP tool to ask in standard mode, got %+v", v)
	}
	if err := eng.ApplyMode(permission.ModePermissive); err != nil {
		t.Fatal(err)
	}
	v, _ = eng.Evaluate(ctx, runtime.ToolCall{Name: "github__delete"}, destSpec)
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
	v, _ = eng.Evaluate(ctx, runtime.ToolCall{Name: "write", Input: json.RawMessage(`{"path":"main.go"}`)}, runtime.ToolSpec{Name: "write"})
	if v.Action != runtime.PermissionAsk {
		t.Fatalf("expected supervised policy to ask on workspace write, got %+v", v)
	}
	v, _ = eng.Evaluate(ctx, runtime.ToolCall{Name: "edit", Input: json.RawMessage(`{"path":".git/hooks/pre-commit"}`)}, runtime.ToolSpec{Name: "edit"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected .git/hooks edit to remain denied in supervised mode, got %+v", v)
	}

	// Readonly FileConfig denies writes uniformly for edit/write.
	roFC, _ := permission.Preset(permission.ModeReadOnly)
	roEng, err := roFC.BuildEngine(cwd)
	if err != nil {
		t.Fatal(err)
	}
	v, _ = roEng.Evaluate(ctx, runtime.ToolCall{Name: "write", Input: json.RawMessage(`{"path":"main.go"}`)}, runtime.ToolSpec{Name: "write"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected readonly policy to deny write, got %+v", v)
	}

	// IsReadOnlyToolCallWithEngine honors custom command.classify entries on the live engine.
	customCls := agsh.DefaultClassifier().Set("myinspect", agsh.CategoryReadOnly)
	customEng := permission.NewEngine(permission.EngineConfig{Classifier: customCls})
	if permission.IsReadOnlyToolCall("bash", json.RawMessage(`{"command":"myinspect --json"}`)) {
		t.Fatalf("default engine should not treat unknown myinspect as read-only")
	}
	if !permission.IsReadOnlyToolCallWithEngine(customEng, "bash", json.RawMessage(`{"command":"myinspect --json"}`)) {
		t.Fatalf("expected IsReadOnlyToolCallWithEngine to honor custom readonly classifier")
	}
}

func TestSubAgentPresetLocksDownAskAndSandbox(t *testing.T) {
	fc := permission.SubAgentPreset("/opt/docs")
	if len(fc.Command.Ask) != 0 || len(fc.Command.AskCategories) != 0 || len(fc.Path.AskWrite) != 0 {
		t.Fatalf("expected SubAgentPreset to upgrade all Ask rules to Deny: %+v", fc)
	}
	if !fc.Path.RestrictReads || fc.Sandbox.Network != "none" || !fc.Sandbox.DenyTempWrite {
		t.Fatalf("expected SubAgentPreset sandbox lockdown: path=%+v sandbox=%+v", fc.Path, fc.Sandbox)
	}
	if len(fc.Path.AllowRead) != 1 || fc.Path.AllowRead[0] != "/opt/docs" {
		t.Fatalf("unexpected AllowRead: %+v", fc.Path.AllowRead)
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
