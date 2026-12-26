package sandbox

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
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
	spec := landlockSpec{
		Network: p.Network,
	}

	readSeen := make(map[string]struct{}, 16)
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

	// Base Linux system directories needed for dynamic linking and standard binaries.
	for _, d := range linuxSystemReadDirs {
		addRead(d)
	}
	if !p.RestrictReads {
		// In non-strict read mode, allow read-only access to common roots while
		// keeping writes strictly locked to WorkspaceRoot + WritablePaths + /tmp.
		addRead("/")
	} else {
		if !p.DenyTempWrite {
			addRead(os.TempDir())
		}
		if !p.DenyCacheWrite {
			for _, cd := range defaultCacheDirs() {
				addRead(cd)
			}
		}
		if p.WorkspaceRoot != "" {
			addRead(p.WorkspaceRoot)
		}
		if p.Dir != "" {
			addRead(p.Dir)
		}
		for _, rp := range p.ReadablePaths {
			addRead(rp)
		}
		for _, wp := range p.WritablePaths {
			addRead(wp)
		}
	}

	if p.AllowWrite {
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
		if p.WorkspaceRoot != "" {
			addWrite(p.WorkspaceRoot)
		}
		if !p.DenyTempWrite {
			addWrite(os.TempDir())
			addWrite("/tmp")
		}
		if !p.DenyCacheWrite {
			for _, cd := range defaultCacheDirs() {
				addWrite(cd)
			}
		}
		for _, wp := range p.WritablePaths {
			addWrite(wp)
		}
		addWrite("/dev/null")
		addWrite("/dev/zero")
	} else {
		spec.WritePaths = []string{"/dev/null", "/dev/zero"}
	}

	return spec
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
	"/tmp",
	"/var/tmp",
}
