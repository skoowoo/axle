package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/workspace"
)

func BenchmarkGrepLocalFS(b *testing.B) {
	root := b.TempDir()
	for i := 0; i < 400; i++ {
		dir := filepath.Join(root, fmt.Sprintf("pkg%d", i%20))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		body := fmt.Sprintf("package p\nfunc F%d() { println(\"needle\") }\n", i)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.go", i)), []byte(body), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	tool := &GrepTool{FS: workspace.NewLocalFS(root)}
	call := runtime.ToolCall{ID: "b1", Name: "grep", Input: json.RawMessage(`{"pattern":"needle"}`)}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := tool.Execute(context.Background(), call); err != nil {
			b.Fatal(err)
		}
	}
}
