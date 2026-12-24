package runtime_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/skoowoo/axle/runtime"
)

func TestImageFileBlocksReadsAndEnforcesRoot(t *testing.T) {
	root := t.TempDir()
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 1, 2, 3}
	inside := filepath.Join(root, "ok.png")
	if err := os.WriteFile(inside, png, 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "nope.png")
	if err := os.WriteFile(outside, png, 0o644); err != nil {
		t.Fatal(err)
	}

	blocks, err := runtime.ImageFileBlocks([]string{inside}, runtime.ImageFileOptions{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 || blocks[0].MimeType != "image/png" || blocks[0].ImageData == "" {
		t.Fatalf("unexpected blocks: %+v", blocks)
	}

	if _, err := runtime.ImageFileBlocks([]string{outside}, runtime.ImageFileOptions{Root: root}); err == nil {
		t.Fatal("expected outside-root image to fail")
	}
	skipped, err := runtime.ImageFileBlocks([]string{outside, inside}, runtime.ImageFileOptions{Root: root, SkipInvalid: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 1 {
		t.Fatalf("expected one skipped-invalid result, got %d", len(skipped))
	}
}
