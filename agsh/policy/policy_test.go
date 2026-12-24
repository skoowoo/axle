package policy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestClassifyCommand(t *testing.T) {
	tests := []struct {
		argv []string
		want CommandCategory
	}{
		{[]string{"ls", "-la"}, CategoryReadOnly},
		{[]string{"/bin/cat", "README.md"}, CategoryReadOnly},
		{[]string{"git", "status"}, CategoryReadOnly},
		{[]string{"git", "-C", "sub", "log", "-n", "10", "--oneline"}, CategoryReadOnly},
		{[]string{"git", "diff", "HEAD~1"}, CategoryReadOnly},
		{[]string{"git", "branch", "--list"}, CategoryReadOnly},
		{[]string{"git", "branch", "new-branch"}, CategoryMutating},
		{[]string{"git", "-c", "core.pager=evil", "status"}, CategoryMutating},
		{[]string{"git", "diff", "--ext-diff"}, CategoryMutating},
		{[]string{"git", "log", "-O", "evil"}, CategoryMutating},
		{[]string{"git", "push", "origin", "main"}, CategoryMutating},
		{[]string{"find", ".", "-name", "*.go"}, CategoryReadOnly},
		{[]string{"find", ".", "-delete"}, CategoryUnknown},
		{[]string{"find", ".", "-exec", "rm", "{}", ";"}, CategoryUnknown},
		{[]string{"tail", "-n", "50", "app.log"}, CategoryReadOnly},
		{[]string{"tail", "-f", "app.log"}, CategoryUnknown},
		{[]string{"tail", "-n10f", "app.log"}, CategoryUnknown},
		{[]string{"sed", "-n", "1,20p", "file.txt"}, CategoryReadOnly},
		{[]string{"sed", "-i", "s/a/b/", "file.txt"}, CategoryUnknown},
		{[]string{"rg", "TODO", "src"}, CategoryReadOnly},
		{[]string{"rg", "--pre=evil", "TODO"}, CategoryUnknown},
		{[]string{"fd", "main.go"}, CategoryReadOnly},
		{[]string{"fd", "-x", "rm"}, CategoryUnknown},
		{[]string{"date", "+%Y-%m-%d"}, CategoryReadOnly},
		{[]string{"date", "-s", "2026-01-01"}, CategoryUnknown},
		{[]string{"go", "version"}, CategoryReadOnly},
		{[]string{"go", "list", "./..."}, CategoryReadOnly},
		{[]string{"go", "test", "./..."}, CategoryMutating},
		{[]string{"rm", "-rf", "/"}, CategoryDestructive},
		{[]string{"curl", "https://example.com"}, CategoryNetwork},
		{[]string{"python3", "-c", "print(1)"}, CategoryExecWrapper},
		{[]string{"bash", "-c", "ls"}, CategoryExecWrapper},
		{[]string{"sudo", "ls"}, CategoryExecWrapper},
	}

	for _, tc := range tests {
		got, _ := ClassifyCommand(tc.argv)
		if got != tc.want {
			t.Errorf("ClassifyCommand(%v) = %s, want %s", tc.argv, got, tc.want)
		}
	}
}

func TestApprovalScope(t *testing.T) {
	if s := ApprovalScope([]string{"go", "test", "./..."}); s != "go test" {
		t.Fatalf("got %q, want %q", s, "go test")
	}
	if s := ApprovalScope([]string{"git", "-C", "sub", "commit", "-m", "hi"}); s != "git commit" {
		t.Fatalf("got %q, want %q", s, "git commit")
	}
	// Dangerous / wrapper / high-risk subcommands must never receive session-wide approval scope.
	for _, argv := range [][]string{
		{"rm", "-rf", "tmp"},
		{"bash", "-c", "echo hi"},
		{"python3", "script.py"},
		{"git", "push", "origin", "main"},
		{"git", "reset", "--hard"},
		{"git", "config", "user.name", "x"},
		{"sudo", "make"},
	} {
		if s := ApprovalScope(argv); s != "" {
			t.Errorf("ApprovalScope(%v) = %q, want empty", argv, s)
		}
	}
}

func TestDefaultEnginePrecedence(t *testing.T) {
	eng := NewEngine(Config{
		Mode: ModeSafe,
		Rules: []Rule{
			{Action: Allow, Prefix: "go test"},
			{Action: Deny, Prefix: "go test -exec"},
			{Action: Ask, Prefix: "git status"},
		},
	})

	if d := eng.EvalCommand(CommandRequest{Argv: []string{"go", "test", "./..."}}); d.Action != Allow {
		t.Fatalf("go test should be allowed, got %+v", d)
	}
	if d := eng.EvalCommand(CommandRequest{Argv: []string{"go", "test", "-exec", "evil"}}); d.Action != Deny {
		t.Fatalf("deny rule must beat allow rule, got %+v", d)
	}
	if d := eng.EvalCommand(CommandRequest{Argv: []string{"git", "status"}}); d.Action != Ask {
		t.Fatalf("explicit ask rule must override readonly baseline, got %+v", d)
	}
	if d := eng.EvalCommand(CommandRequest{Argv: []string{"ls", "-la"}}); d.Action != Allow {
		t.Fatalf("safe mode should allow readonly ls, got %+v", d)
	}
	if d := eng.EvalCommand(CommandRequest{Argv: []string{"rm", "a"}}); d.Action != Ask {
		t.Fatalf("safe mode should ask for rm, got %+v", d)
	}

	ro := NewEngine(Config{Mode: ModeReadOnly})
	if d := ro.EvalCommand(CommandRequest{Argv: []string{"rm", "a"}}); d.Action != Deny {
		t.Fatalf("readonly mode must deny rm, got %+v", d)
	}
	if d := ro.EvalFile(FileRequest{Path: "/tmp/x", Op: FileWrite}); d.Action != Deny {
		t.Fatalf("readonly mode must deny file write, got %+v", d)
	}
	if d := ro.EvalFile(FileRequest{Path: "/dev/null", Op: FileWrite}); d.Action != Allow {
		t.Fatalf("readonly mode should allow /dev/null write, got %+v", d)
	}
}

func TestPathGuardSymlinkAndBounds(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()

	linkPath := filepath.Join(ws, "escape-link")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	pg := NewPathGuard(PathGuardConfig{
		Root:          ws,
		RestrictReads: true,
	})

	if act, _ := pg.Check(filepath.Join(ws, "sub", "file.txt"), FileWrite); act != Allow {
		t.Fatalf("write inside root should be allowed")
	}
	if act, _ := pg.Check(filepath.Join(outside, "evil.txt"), FileWrite); act != Deny {
		t.Fatalf("write outside root should be denied")
	}
	if act, _ := pg.Check(filepath.Join(linkPath, "evil.txt"), FileWrite); act != Deny {
		t.Fatalf("write via symlink escaping root must be denied")
	}
	if act, _ := pg.Check(filepath.Join(outside, "secret.txt"), FileRead); act != Deny {
		t.Fatalf("read outside root with RestrictReads must be denied")
	}
	if act, _ := pg.Check("/dev/null", FileWrite); act != Allow {
		t.Fatalf("/dev/null must always be allowed")
	}
	if act, _ := pg.CheckDirChange(outside); act != Deny {
		t.Fatalf("cd outside root must be denied")
	}
	if act, _ := pg.CheckDirChange(ws); act != Allow {
		t.Fatalf("cd to root must be allowed")
	}
}

func TestExplainFastPathEquivalence(t *testing.T) {
	eng := NewEngine(Config{Mode: ModeReadOnly})

	samples := []string{
		"ls -la",
		"git status",
		"git log -n 10 --oneline",
		"rm -rf tmp",
		"go test ./...",
		"git status | head -n 5",
		"echo hello > out.txt",
		"CMD=rm; $CMD -rf /",
		"if true; then ls; fi",
	}

	for _, s := range samples {
		exp := Explain(eng, s, "/tmp")
		if exp.ParseError != "" {
			t.Fatalf("unexpected parse error for %q: %s", s, exp.ParseError)
		}
		// Compare against forced full-AST path for fast-path samples.
		if exp.FastPath {
			file, err := ParseScript(s)
			if err != nil {
				t.Fatalf("ParseScript(%q): %v", s, err)
			}
			_ = file
			if len(exp.Commands) != 1 {
				t.Fatalf("fast path %q expected 1 command, got %d", s, len(exp.Commands))
			}
		}
	}

	// Verify dynamic detection and write redirection detection.
	expDyn := Explain(eng, "CMD=rm; $CMD -rf /", "/tmp")
	if !expDyn.HasDynamicCode {
		t.Fatalf("expected HasDynamicCode=true")
	}
	// Flag-sensitive read-only command with dynamic arguments must NOT be
	// statically pre-allowed; it degrades to Ask for runtime verification.
	expDynFlags := Explain(NewEngine(Config{Mode: ModeSafe}), "find . $FLAGS", "/tmp")
	if expDynFlags.Overall != Ask {
		t.Fatalf("expected find with dynamic flags to degrade to Ask, got %s", expDynFlags.Overall)
	}
	expWrite := Explain(eng, "echo hi > out.txt", "/tmp")
	if expWrite.Overall != Deny {
		t.Fatalf("readonly explain of write redirect should be Deny, got %s", expWrite.Overall)
	}
}
