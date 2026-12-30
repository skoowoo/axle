package workspace

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

const DefaultMaxImageBytes = 10 << 20

// ImageFileOptions controls how local image files are turned into content blocks.
// ImageFileBlocks reads the host filesystem directly; it does not go through FS.
type ImageFileOptions struct {
	Root          string // if set, resolved files must stay inside this directory
	MaxFileBytes  int64  // per-file size cap; 0 means DefaultMaxImageBytes
	MaxTotalBytes int64  // optional cap across all accepted files
	MaxCount      int    // optional cap on accepted images
	SkipInvalid   bool   // skip unreadable or disallowed files instead of returning an error
}

// ImageFileBlock reads one local image and returns a base64 image block.
func ImageFileBlock(path string, opts ImageFileOptions) (runtime.ContentBlock, error) {
	blocks, err := ImageFileBlocks([]string{path}, opts)
	if err != nil {
		return runtime.ContentBlock{}, err
	}
	if len(blocks) == 0 {
		return runtime.ContentBlock{}, fmt.Errorf("image %s was skipped", path)
	}
	return blocks[0], nil
}

// ImageFileBlocks reads local image files into base64 content blocks.
func ImageFileBlocks(paths []string, opts ImageFileOptions) ([]runtime.ContentBlock, error) {
	maxFile := opts.MaxFileBytes
	if maxFile <= 0 {
		maxFile = DefaultMaxImageBytes
	}
	var (
		out   []runtime.ContentBlock
		total int64
	)
	for _, raw := range paths {
		if opts.MaxCount > 0 && len(out) >= opts.MaxCount {
			break
		}
		block, size, err := readImageFile(raw, opts.Root, maxFile)
		if err != nil {
			if opts.SkipInvalid {
				continue
			}
			return nil, err
		}
		if opts.MaxTotalBytes > 0 && total+size > opts.MaxTotalBytes {
			if opts.SkipInvalid {
				continue
			}
			return nil, fmt.Errorf("image %s exceeds total size limit of %d bytes", raw, opts.MaxTotalBytes)
		}
		total += size
		out = append(out, block)
	}
	return out, nil
}

// SniffImageMIME detects PNG, JPEG, GIF, or WEBP from file magic bytes.
func SniffImageMIME(data []byte) string {
	if len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n" {
		return "image/png"
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "image/jpeg"
	}
	if len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a") {
		return "image/gif"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	return ""
}

// --- Internal Helpers ---

func readImageFile(path, root string, maxFile int64) (runtime.ContentBlock, int64, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return runtime.ContentBlock{}, 0, fmt.Errorf("empty image path")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		real = path
	}
	st, err := os.Stat(real)
	if err != nil {
		return runtime.ContentBlock{}, 0, err
	}
	if st.IsDir() || !st.Mode().IsRegular() {
		return runtime.ContentBlock{}, 0, fmt.Errorf("image %s is not a regular file", path)
	}
	if root != "" {
		if err := ensureInsideRoot(real, root); err != nil {
			return runtime.ContentBlock{}, 0, err
		}
	}
	if st.Size() > maxFile {
		return runtime.ContentBlock{}, 0, fmt.Errorf("image %s exceeds %d bytes", path, maxFile)
	}
	data, err := os.ReadFile(real)
	if err != nil {
		return runtime.ContentBlock{}, 0, err
	}
	mime := SniffImageMIME(data)
	if mime == "" {
		mime = mimeFromExt(real)
	}
	if mime == "" {
		return runtime.ContentBlock{}, 0, fmt.Errorf("unsupported image format: %s", path)
	}
	return runtime.ImageBase64Block(mime, base64.StdEncoding.EncodeToString(data)), int64(len(data)), nil
}

func ensureInsideRoot(path, root string) error {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		realRoot, err = filepath.Abs(root)
		if err != nil {
			return err
		}
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		realPath = path
	}
	rel, err := filepath.Rel(realRoot, realPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("image %s is outside allowed root", path)
	}
	return nil
}

func mimeFromExt(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	default:
		return ""
	}
}
