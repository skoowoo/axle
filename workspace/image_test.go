package workspace_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/skoowoo/axle/workspace"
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

	blocks, err := workspace.ImageFileBlocks([]string{inside}, workspace.ImageFileOptions{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 || blocks[0].MimeType != "image/png" || blocks[0].ImageData == "" {
		t.Fatalf("unexpected blocks: %+v", blocks)
	}

	if _, err := workspace.ImageFileBlocks([]string{outside}, workspace.ImageFileOptions{Root: root}); err == nil {
		t.Fatal("expected outside-root image to fail")
	}
	skipped, err := workspace.ImageFileBlocks([]string{outside, inside}, workspace.ImageFileOptions{Root: root, SkipInvalid: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 1 {
		t.Fatalf("expected one skipped-invalid result, got %d", len(skipped))
	}
}
