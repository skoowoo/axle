package policy

import (
	"testing"
)

func TestIsReadOnlyScript(t *testing.T) {
	eng := NewEngine(Config{Mode: ModeAsk})

	allowCases := []string{
		"ls -la",
		"git status",
		"git log --oneline -5",
		"find . -name '*.go' 2>/dev/null | head -n 20",
		"rg 'foo' . 2>/dev/null",
		"pwd && echo ok",
		"cat foo.txt | wc -l",
		"command -v go",
	}
	for _, sc := range allowCases {
		if !IsReadOnlyScript(eng, sc, ".") {
			t.Errorf("expected %q to be classified read-only", sc)
		}
	}

	rejectCases := []string{
		"",
		"cd sub && ls",
		"export FOO=1",
		"FOO=1",
		"echo hi > out.txt",
		"echo hi >> out.txt",
		"sleep 1 &",
		"rm foo.txt",
		"go test ./...",
		"f() { echo hi; }",
		"alias ll='ls -la'",
		"for x in a b; do echo $x; done",
		"echo ${FOO:=bar}",
		"echo $((x++))",
		"diff <(ls a) <(ls b)",
		"$CMD foo",
		"git $SUB",
		"unset FOO",
		"eval 'ls'",
	}
	for _, sc := range rejectCases {
		if IsReadOnlyScript(eng, sc, ".") {
			t.Errorf("expected %q NOT to be classified read-only", sc)
		}
	}

	// Explicit deny overrides read-only eligibility.
	denyEng := NewEngine(Config{Mode: ModeAsk}).Deny("cat")
	if IsReadOnlyScript(denyEng, "cat foo.txt", ".") {
		t.Errorf("explicitly denied command must not be read-only eligible")
	}
}
