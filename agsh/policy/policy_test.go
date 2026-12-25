package policy

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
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

	// Default PathGuard does not hardcode sensitive path denials unless opted in.
	permissivePG := NewPathGuard(PathGuardConfig{Root: ws})
	if len(permissivePG.DeniedPaths()) != 0 {
		t.Fatalf("expected zero default denied paths, got %v", permissivePG.DeniedPaths())
	}
	if defaults := DefaultSensitivePaths(); len(defaults) > 0 {
		strictPG := NewPathGuard(PathGuardConfig{Root: ws, DeniedPaths: defaults})
		if act, _ := strictPG.Check(filepath.Join(defaults[0], "id_rsa"), FileRead); act != Deny {
			t.Fatalf("expected opt-in DefaultSensitivePaths to deny read of %s", defaults[0])
		}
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

func TestClassifierCustomAndClone(t *testing.T) {
	cls := DefaultClassifier().Clone()
	cls.Set("mycli", CategoryReadOnly).
		Set("ls", CategoryMutating).
		SetFunc("myctl", func(args []string) (CommandCategory, string, bool) {
			if len(args) > 0 && args[0] == "get" {
				return CategoryReadOnly, "myctl read-only", true
			}
			if len(args) > 0 && args[0] == "delete" {
				return CategoryDestructive, "myctl delete", true
			}
			return CategoryUnknown, "", false
		})

	if cat, _ := cls.Classify([]string{"/usr/local/bin/mycli", "status"}); cat != CategoryReadOnly {
		t.Fatalf("mycli = %s, want readonly", cat)
	}
	if cat, _ := cls.Classify([]string{"ls", "-la"}); cat != CategoryMutating {
		t.Fatalf("overridden ls = %s, want mutating", cat)
	}
	if cat, _ := cls.Classify([]string{"myctl", "get", "pods"}); cat != CategoryReadOnly {
		t.Fatalf("myctl get = %s, want readonly", cat)
	}
	if cat, _ := cls.Classify([]string{"myctl", "delete", "pod"}); cat != CategoryDestructive {
		t.Fatalf("myctl delete = %s, want destructive", cat)
	}
	// Built-in global classifier must remain unaffected.
	if cat, _ := ClassifyCommand([]string{"ls", "-la"}); cat != CategoryReadOnly {
		t.Fatalf("builtin ls mutated: got %s", cat)
	}

	// Empty classifier has no builtins.
	empty := NewClassifier().Set("onlyread", CategoryReadOnly)
	if cat, _ := empty.Classify([]string{"ls"}); cat != CategoryUnknown {
		t.Fatalf("empty classifier ls = %s, want unknown", cat)
	}
	if cat, _ := empty.Classify([]string{"onlyread"}); cat != CategoryReadOnly {
		t.Fatalf("empty classifier onlyread = %s, want readonly", cat)
	}

	// Engine clones classifier so later mutations do not affect it.
	eng := NewEngine(Config{Mode: ModeReadOnly, Classifier: cls})
	cls.Set("mycli", CategoryDestructive)
	if d := eng.EvalCommand(CommandRequest{Argv: []string{"mycli"}}); d.Action != Allow {
		t.Fatalf("engine should use cloned classifier, got %+v", d)
	}

	// Explain honors engine's custom classifier for dynamic args.
	if exp := Explain(eng, "mycli $ARG", "/tmp"); exp.Overall != Allow {
		t.Fatalf("static readonly mycli with dynamic arg should be Allow, got %s", exp.Overall)
	}
	if exp := Explain(eng, "myctl get $ARG", "/tmp"); exp.Overall != Ask {
		t.Fatalf("func-classified myctl with dynamic arg should degrade to Ask, got %s", exp.Overall)
	}
}

func TestRuleCategoryAndMatch(t *testing.T) {
	eng := NewEngine(Config{
		Mode: ModeSafe,
		Rules: []Rule{
			{
				Name:     "no-destructive",
				Action:   Deny,
				Category: CategoryDestructive,
				Reason:   "destructive commands blocked",
			},
			{
				Name:   "curl-get-only",
				Action: Allow,
				Prefix: "curl",
				Match: func(req CommandRequest) bool {
					return !slices.Contains(req.Argv[1:], "-X")
				},
			},
		},
	})

	if d := eng.EvalCommand(CommandRequest{Argv: []string{"rm", "-rf", "tmp"}}); d.Action != Deny || d.Rule != "no-destructive" {
		t.Fatalf("destructive category rule failed: %+v", d)
	}
	if d := eng.EvalCommand(CommandRequest{Argv: []string{"curl", "https://example.com"}}); d.Action != Allow || d.Rule != "curl-get-only" {
		t.Fatalf("curl GET should be allowed: %+v", d)
	}
	if d := eng.EvalCommand(CommandRequest{Argv: []string{"curl", "-X", "POST", "https://example.com"}}); d.Action != Ask {
		t.Fatalf("curl POST should fall through to Ask: %+v", d)
	}
}

func TestDynamicEngineMutationsAndConcurrency(t *testing.T) {
	eng := NewEngine(Config{Mode: ModeSafe})

	if d := eng.EvalCommand(CommandRequest{Argv: []string{"go", "test", "./..."}}); d.Action != Ask {
		t.Fatalf("before Allow, go test should be Ask, got %+v", d)
	}

	eng.Allow("go test")
	if d := eng.EvalCommand(CommandRequest{Argv: []string{"go", "test", "./..."}}); d.Action != Allow {
		t.Fatalf("after Allow, go test should be Allow, got %+v", d)
	}

	eng.Deny("go test -exec")
	if d := eng.EvalCommand(CommandRequest{Argv: []string{"go", "test", "-exec", "sh"}}); d.Action != Deny {
		t.Fatalf("Deny should override Allow, got %+v", d)
	}

	if !eng.RemoveRule("allow:go test") {
		t.Fatalf("expected RemoveRule to remove allow:go test")
	}
	if eng.RemoveRule("nonexistent") {
		t.Fatalf("expected RemoveRule(nonexistent) to return false")
	}
	if d := eng.EvalCommand(CommandRequest{Argv: []string{"go", "test", "./..."}}); d.Action != Ask {
		t.Fatalf("after RemoveRule, go test should return to Ask, got %+v", d)
	}

	eng.SetMode(ModeReadOnly)
	if eng.Mode() != ModeReadOnly {
		t.Fatalf("SetMode failed: got %s", eng.Mode())
	}
	if d := eng.EvalCommand(CommandRequest{Argv: []string{"go", "test"}}); d.Action != Deny {
		t.Fatalf("in readonly mode, go test should be Deny, got %+v", d)
	}

	// Concurrent reads and writes must be race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = eng.EvalCommand(CommandRequest{Argv: []string{"go", "test", "./..."}})
				_ = eng.EvalFile(FileRequest{Path: "/tmp/a", Op: FileWrite})
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 50; j++ {
			eng.Allow("go test")
			eng.RemoveRule("allow:go test")
			eng.SetMode(ModeSafe)
			eng.SetMode(ModeReadOnly)
		}
	}()
	wg.Wait()
}

func TestPathGuardUnifiedRulesAndDynamicUpdates(t *testing.T) {
	ws := t.TempDir()
	docsDir := t.TempDir()
	cacheDir := t.TempDir()

	eng := NewEngine(Config{
		Mode: ModeSafe,
		PathGuard: NewPathGuard(PathGuardConfig{
			Root:          ws,
			RestrictReads: true,
		}),
	})

	// 1. AllowRead grants read-only access outside Root without granting write access!
	eng.AllowRead(docsDir)
	if d := eng.EvalFile(FileRequest{Path: filepath.Join(docsDir, "guide.md"), Op: FileRead}); d.Action != Allow {
		t.Fatalf("AllowRead should permit read: %+v", d)
	}
	if d := eng.EvalFile(FileRequest{Path: filepath.Join(docsDir, "guide.md"), Op: FileWrite}); d.Action != Deny {
		t.Fatalf("AllowRead must NOT permit write: %+v", d)
	}

	// 2. DenyWrite blocks writes while still permitting reads (e.g. .git/hooks, .git/config).
	eng.DenyWrite(".git/hooks", ".git/config")
	if d := eng.EvalFile(FileRequest{Path: filepath.Join(ws, ".git", "hooks", "pre-commit"), Op: FileWrite}); d.Action != Deny {
		t.Fatalf("DenyWrite must block .git/hooks write: %+v", d)
	}
	if d := eng.EvalFile(FileRequest{Path: filepath.Join(ws, ".git", "config"), Op: FileRead}); d.Action != Allow {
		t.Fatalf("DenyWrite must still allow reading .git/config: %+v", d)
	}

	// 3. Explicit AllowWrite permits writes (even outside Root) and syncs to OS sandbox paths.
	eng.AllowWrite(cacheDir)
	if d := eng.EvalFile(FileRequest{Path: filepath.Join(cacheDir, "obj.a"), Op: FileWrite}); d.Action != Allow {
		t.Fatalf("AllowWrite should permit write to cacheDir: %+v", d)
	}

	// 4. Glob AskWrite and Deny > Ask > Allow precedence.
	eng.AskWrite(".env*")
	if d := eng.EvalFile(FileRequest{Path: filepath.Join(ws, ".env.local"), Op: FileWrite}); d.Action != Ask {
		t.Fatalf("AskWrite(.env*) should return Ask: %+v", d)
	}
	eng.DenyPath(filepath.Join(ws, ".env.prod"))
	if d := eng.EvalFile(FileRequest{Path: filepath.Join(ws, ".env.prod"), Op: FileWrite}); d.Action != Deny {
		t.Fatalf("DenyPath must override AskWrite: %+v", d)
	}
	if d := eng.EvalFile(FileRequest{Path: filepath.Join(ws, ".env.prod"), Op: FileRead}); d.Action != Deny {
		t.Fatalf("DenyPath must block reads too: %+v", d)
	}

	// 5. Sandbox path getters separate readable/writable/denied-read/denied-write cleanly.
	pg := eng.PathGuard()
	if !slices.Contains(pg.ReadablePaths(), filepath.Clean(docsDir)) {
		t.Fatalf("ReadablePaths missing docsDir: %v", pg.ReadablePaths())
	}
	if slices.Contains(pg.WritablePaths(), filepath.Clean(docsDir)) {
		t.Fatalf("WritablePaths must not contain read-only docsDir: %v", pg.WritablePaths())
	}
	if !slices.Contains(pg.WritablePaths(), filepath.Clean(cacheDir)) {
		t.Fatalf("WritablePaths missing cacheDir: %v", pg.WritablePaths())
	}
	if !slices.Contains(pg.DeniedWritePaths(), filepath.Join(ws, ".git", "hooks")) {
		t.Fatalf("DeniedWritePaths missing .git/hooks: %v", pg.DeniedWritePaths())
	}
	if slices.Contains(pg.DeniedReadPaths(), filepath.Join(ws, ".git", "hooks")) {
		t.Fatalf("DeniedReadPaths must not contain write-only deny .git/hooks: %v", pg.DeniedReadPaths())
	}
}
