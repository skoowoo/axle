package guard

import (
	"os"
	"path/filepath"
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

func TestCommandScope(t *testing.T) {
	if s := CommandScope([]string{"go", "test", "./..."}); s != "go test" {
		t.Fatalf("got %q, want %q", s, "go test")
	}
	if s := CommandScope([]string{"git", "-C", "sub", "commit", "-m", "hi"}); s != "git commit" {
		t.Fatalf("got %q, want %q", s, "git commit")
	}
	for _, argv := range [][]string{
		{"rm", "-rf", "tmp"},
		{"bash", "-c", "echo hi"},
		{"python3", "script.py"},
		{"git", "push", "origin", "main"},
		{"git", "reset", "--hard"},
		{"git", "config", "user.name", "x"},
		{"sudo", "make"},
	} {
		if s := CommandScope(argv); s != "" {
			t.Errorf("CommandScope(%v) = %q, want empty", argv, s)
		}
	}
}

func TestPathGuardSymlinkBoundsAndDynamicRules(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	docsDir := t.TempDir()
	cacheDir := t.TempDir()

	linkPath := filepath.Join(ws, "escape-link")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	pg := NewPathGuard(PathGuardConfig{
		Root:        ws,
		DefaultRead: ReadDeny,
	})

	if chk := pg.Check(FileRequest{Path: filepath.Join(ws, "sub", "file.txt"), Op: FileWrite}); !chk.Allowed {
		t.Fatalf("write inside root should be allowed: %+v", chk)
	}
	if chk := pg.Check(FileRequest{Path: filepath.Join(outside, "evil.txt"), Op: FileWrite}); chk.Allowed {
		t.Fatalf("write outside root should be denied")
	}
	if chk := pg.Check(FileRequest{Path: filepath.Join(linkPath, "evil.txt"), Op: FileWrite}); chk.Allowed {
		t.Fatalf("write via symlink escaping root must be denied")
	}
	if chk := pg.Check(FileRequest{Path: filepath.Join(outside, "secret.txt"), Op: FileRead}); chk.Allowed {
		t.Fatalf("read outside root with DefaultRead=ReadDeny must be denied")
	}
	if chk := pg.Check(FileRequest{Path: "/dev/null", Op: FileWrite}); !chk.Allowed {
		t.Fatalf("/dev/null must always be allowed")
	}
	if ok, _ := pg.CheckDirChange(outside); ok {
		t.Fatalf("cd outside root must be denied")
	}
	if ok, _ := pg.CheckDirChange(ws); !ok {
		t.Fatalf("cd to root must be allowed")
	}

	// Dynamic rules: AllowRead, DenyWrite, AllowWrite, RemoveRule.
	pg.AllowRead(docsDir)
	if chk := pg.Check(FileRequest{Path: filepath.Join(docsDir, "guide.md"), Op: FileRead}); !chk.Allowed {
		t.Fatalf("AllowRead should permit read: %+v", chk)
	}
	if chk := pg.Check(FileRequest{Path: filepath.Join(docsDir, "guide.md"), Op: FileWrite}); chk.Allowed {
		t.Fatalf("AllowRead must NOT permit write: %+v", chk)
	}

	pg.DenyWrite(".git/hooks", ".git/config")
	if chk := pg.Check(FileRequest{Path: filepath.Join(ws, ".git", "hooks", "pre-commit"), Op: FileWrite}); chk.Allowed {
		t.Fatalf("DenyWrite must block .git/hooks write")
	}
	if chk := pg.Check(FileRequest{Path: filepath.Join(ws, ".git", "config"), Op: FileRead}); !chk.Allowed {
		t.Fatalf("DenyWrite must still allow reading .git/config")
	}

	pg.AllowWrite(cacheDir)
	if chk := pg.Check(FileRequest{Path: filepath.Join(cacheDir, "obj.a"), Op: FileWrite}); !chk.Allowed {
		t.Fatalf("AllowWrite should permit write")
	}

	// Temp write toggle works dynamically.
	pg.SetTempWriteAllowed(true)
	if chk := pg.Check(FileRequest{Path: "/tmp/agsh-test-temp.txt", Op: FileWrite}); !chk.Allowed {
		t.Fatalf("expected /tmp allowed when SetTempWriteAllowed(true)")
	}
	pg.SetTempWriteAllowed(false)
	if chk := pg.Check(FileRequest{Path: "/tmp/agsh-test-temp.txt", Op: FileWrite}); chk.Allowed {
		t.Fatalf("expected /tmp denied when SetTempWriteAllowed(false)")
	}

	// DefaultSensitivePaths opt-in.
	if defaults := DefaultSensitivePaths(); len(defaults) > 0 {
		strictPG := NewPathGuard(PathGuardConfig{Root: ws, DeniedPaths: defaults})
		if chk := strictPG.Check(FileRequest{Path: filepath.Join(defaults[0], "id_rsa"), Op: FileRead}); chk.Allowed {
			t.Fatalf("expected opt-in DefaultSensitivePaths to deny read of %s", defaults[0])
		}
	}

	// Concurrent reads and writes must be race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = pg.Check(FileRequest{Path: filepath.Join(ws, "a.txt"), Op: FileWrite})
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 50; j++ {
			pg.AddRule(BoundaryRule{Name: "tmp-rule", Deny: true, Op: FileWrite, Path: "a.txt"})
			pg.RemoveRule("tmp-rule")
		}
	}()
	wg.Wait()
}

func TestInspectFastPathAndClassifierCustom(t *testing.T) {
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
	if !cls.IsAlwaysReadOnly("mycli") {
		t.Fatalf("expected static readonly mycli to report IsAlwaysReadOnly=true")
	}
	if cls.IsAlwaysReadOnly("myctl") {
		t.Fatalf("expected func-classified myctl to report IsAlwaysReadOnly=false")
	}

	insFast := Inspect(cls, "mycli status")
	if !insFast.FastPath || len(insFast.Commands) != 1 || insFast.Commands[0].Category != CategoryReadOnly {
		t.Fatalf("unexpected fast inspect: %+v", insFast)
	}
	insDyn := Inspect(cls, "CMD=rm; $CMD -rf /")
	if !insDyn.HasDynamicCode {
		t.Fatalf("expected HasDynamicCode=true")
	}
}
