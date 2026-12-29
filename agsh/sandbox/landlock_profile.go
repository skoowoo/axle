package sandbox

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// trampolineArg is the internal argv[1] marker used by the Linux Landlock
// self-exec trampoline before syscall.Exec replaces the process image.
const trampolineArg = "__agsh_landlock_exec"

// landlockSpec is the compact, serializable rule specification passed across
// the self-exec trampoline on Linux.
type landlockSpec struct {
	ReadPaths  []string    `json:"r,omitempty"`
	WritePaths []string    `json:"w,omitempty"`
	Network    NetworkMode `json:"n,omitempty"`
}

// buildLandlockSpec converts a generic sandbox.Profile into a concrete
// landlockSpec containing explicit read and read-write filesystem roots.
func buildLandlockSpec(p Profile) landlockSpec {
	return buildLandlockSpecWithReadDir(p, os.ReadDir)
}

func buildLandlockSpecWithReadDir(p Profile, readDir func(string) ([]os.DirEntry, error)) landlockSpec {
	spec := landlockSpec{
		Network: p.Network,
	}

	deniedReads := normalizeDeniedPaths(p.DeniedReadPaths)

	readSeen := make(map[string]struct{}, 32)
	addRead := func(path string) {
		if path == "" {
			return
		}
		cleaned := filepath.Clean(path)
		if _, ok := readSeen[cleaned]; !ok {
			readSeen[cleaned] = struct{}{}
			spec.ReadPaths = append(spec.ReadPaths, cleaned)
		}
	}
	addReadRoot := func(root string) {
		if root == "" {
			return
		}
		for _, allowed := range expandAllowedRootsExcludingDenied(filepath.Clean(root), deniedReads, readDir) {
			addRead(allowed)
		}
	}

	if !p.DefaultReadDeny {
		// When reads default to allow, permit read-only access across the filesystem
		// while excluding any DeniedReadPaths (Landlock is purely additive, so
		// ancestors of denied paths are expanded into non-denied sibling roots).
		if len(deniedReads) == 0 {
			for _, d := range linuxSystemReadDirs {
				addRead(d)
			}
			addRead("/")
		} else {
			addReadRoot("/")
			// Ensure workspace root and explicit readable paths remain covered on unusual mounts.
			if p.WorkspaceRoot != "" {
				addReadRoot(p.WorkspaceRoot)
			}
			if p.Dir != "" {
				addReadRoot(p.Dir)
			}
			for _, rp := range p.ReadablePaths {
				addReadRoot(rp)
			}
			for _, wp := range p.WritablePaths {
				addReadRoot(wp)
			}
		}
	} else {
		// Base Linux system directories needed for dynamic linking and standard binaries.
		for _, d := range linuxSystemReadDirs {
			addReadRoot(d)
		}
		if !p.IsolateWrites {
			for _, tmpDir := range []string{"/tmp", "/var/tmp", os.TempDir()} {
				addReadRoot(tmpDir)
			}
			for _, cd := range defaultCacheDirs() {
				addReadRoot(cd)
			}
		}
		if p.WorkspaceRoot != "" {
			addReadRoot(p.WorkspaceRoot)
		}
		if p.Dir != "" {
			addReadRoot(p.Dir)
		}
		for _, rp := range p.ReadablePaths {
			addReadRoot(rp)
		}
		for _, wp := range p.WritablePaths {
			addReadRoot(wp)
		}
	}

	if p.AllowWrite {
		// Exclude both DeniedWritePaths and DeniedReadPaths from WritePaths because
		// Landlock write rules grant full handledFS (including read), so leaving a
		// denied path inside an allowed write root would re-grant access to it.
		var rawDeniedWrites []string
		rawDeniedWrites = append(rawDeniedWrites, p.DeniedWritePaths...)
		rawDeniedWrites = append(rawDeniedWrites, p.DeniedReadPaths...)
		deniedWrites := normalizeDeniedPaths(rawDeniedWrites)

		writeSeen := make(map[string]struct{}, 8)
		addWrite := func(path string) {
			if path == "" {
				return
			}
			cleaned := filepath.Clean(path)
			if _, ok := writeSeen[cleaned]; !ok {
				writeSeen[cleaned] = struct{}{}
				spec.WritePaths = append(spec.WritePaths, cleaned)
			}
		}
		addWriteRoot := func(root string) {
			if root == "" {
				return
			}
			for _, allowed := range expandAllowedRootsExcludingDenied(filepath.Clean(root), deniedWrites, readDir) {
				addWrite(allowed)
			}
		}
		if p.WorkspaceRoot != "" {
			addWriteRoot(p.WorkspaceRoot)
		}
		if !p.IsolateWrites {
			addWriteRoot(os.TempDir())
			addWriteRoot("/tmp")
			for _, cd := range defaultCacheDirs() {
				addWriteRoot(cd)
			}
		}
		for _, wp := range p.WritablePaths {
			addWriteRoot(wp)
		}
		addWrite("/dev/null")
		addWrite("/dev/zero")
	} else {
		spec.WritePaths = []string{"/dev/null", "/dev/zero"}
	}

	return spec
}

func normalizeDeniedPaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(paths)*2)
	out := make([]string, 0, len(paths)*2)
	for _, raw := range paths {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		for _, v := range expandPathVariants(raw) {
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				out = append(out, v)
			}
		}
	}
	return out
}

// expandAllowedRootsExcludingDenied projects a root directory into Landlock's
// additive-only allowlist model while excluding every path in denied (and any
// subtree beneath a denied path). Only directories that are strict ancestors of
// at least one denied path are expanded; all other subtrees remain a single rule.
func expandAllowedRootsExcludingDenied(root string, denied []string, readDir func(string) ([]os.DirEntry, error)) []string {
	root = filepath.Clean(root)
	if len(denied) == 0 {
		return []string{root}
	}
	if pathMatchesAnyDenied(root, denied) {
		return nil
	}
	if !pathIsStrictAncestorOfAny(root, denied) {
		return []string{root}
	}
	if readDir == nil {
		return nil
	}
	entries, err := readDir(root)
	if err != nil {
		// Fail closed if an ancestor of a denied path cannot be enumerated.
		return nil
	}
	var out []string
	for _, e := range entries {
		child := filepath.Join(root, e.Name())
		if pathMatchesAnyDenied(child, denied) {
			continue
		}
		// Never allow a symlink pointing into a denied path.
		if e.Type()&os.ModeSymlink != 0 {
			if resolved, rerr := filepath.EvalSymlinks(child); rerr == nil {
				resolved = filepath.Clean(resolved)
				if pathMatchesAnyDenied(resolved, denied) || pathIsStrictAncestorOfAny(resolved, denied) {
					continue
				}
			}
		}
		if pathIsStrictAncestorOfAny(child, denied) {
			out = append(out, expandAllowedRootsExcludingDenied(child, denied, readDir)...)
			continue
		}
		out = append(out, child)
	}
	return out
}

func pathMatchesAnyDenied(p string, denied []string) bool {
	for _, d := range denied {
		if pathWithin(p, d) {
			return true
		}
	}
	return false
}

func pathIsStrictAncestorOfAny(dir string, denied []string) bool {
	for _, d := range denied {
		if d != dir && pathWithin(d, dir) {
			return true
		}
	}
	return false
}

func pathWithin(p, base string) bool {
	if p == base {
		return true
	}
	if base == string(filepath.Separator) {
		return strings.HasPrefix(p, base)
	}
	return len(p) > len(base) && strings.HasPrefix(p, base) && p[len(base)] == filepath.Separator
}

// encodeLandlockSpec encodes spec into URL-safe base64 JSON for trampoline argv.
func encodeLandlockSpec(spec landlockSpec) (string, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// decodeLandlockSpec decodes a base64url landlockSpec produced by encodeLandlockSpec.
func decodeLandlockSpec(encoded string) (landlockSpec, error) {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return landlockSpec{}, err
	}
	var spec landlockSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return landlockSpec{}, err
	}
	return spec, nil
}

var linuxSystemReadDirs = []string{
	"/usr",
	"/bin",
	"/sbin",
	"/lib",
	"/lib64",
	"/etc",
	"/proc",
	"/sys",
	"/run",
	"/opt",
	"/nix/store",
	"/dev",
}
