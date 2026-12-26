package mcpclient

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNormalizeToolSchemaAndStderrUTF8(t *testing.T) {
	for _, in := range []any{nil, make(chan int)} {
		got := string(normalizeToolSchema(in))
		if got != `{"type":"object","properties":{}}` {
			t.Fatalf("normalizeToolSchema(%T) = %q, want empty object schema", in, got)
		}
	}

	valid := string(normalizeToolSchema(map[string]any{"type": "object"}))
	if valid != `{"type":"object"}` {
		t.Fatalf("normalizeToolSchema(valid) = %q", valid)
	}

	cjk := strings.Repeat("中文错误信息", 60)
	snip := compactStderrSnippet(cjk)
	if !utf8.ValidString(snip) {
		t.Fatalf("compactStderrSnippet returned invalid UTF-8: %q", snip)
	}
}
