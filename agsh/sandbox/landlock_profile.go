package sandbox

import (
	"encoding/base64"
	"encoding/json"
	"path/filepath"
)

// TrampolineArg is the internal argv[1] marker used by the Linux Landlock
// self-exec trampoline before syscall.Exec replaces the process image.
const TrampolineArg = "__agsh_landlock_exec"

// LandlockSpec is the compact, serializable rule specification passed across
// the self-exec trampoline on Linux.
type LandlockSpec struct {
	ReadPaths  []string    `json:"r,omitempty"`
	WritePaths []string    `json:"w,omitempty"`
	Network    NetworkMode `json:"n,omitempty"`
}

// BuildLandlockSpec converts a generic sandbox.Profile into a concrete
// LandlockSpec containing explicit read and read-write filesystem roots.
func BuildLandlockSpec(p Profile) LandlockSpec {
	spec := LandlockSpec{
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
		if p.WorkspaceRoot != "" {
			addRead(p.WorkspaceRoot)
		}
		if p.Dir != "" {
			addRead(p.Dir)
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

// EncodeLandlockSpec encodes spec into URL-safe base64 JSON for trampoline argv.
func EncodeLandlockSpec(spec LandlockSpec) (string, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// DecodeLandlockSpec decodes a base64url LandlockSpec produced by EncodeLandlockSpec.
func DecodeLandlockSpec(encoded string) (LandlockSpec, error) {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return LandlockSpec{}, err
	}
	var spec LandlockSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return LandlockSpec{}, err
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
	"/dev",
	"/tmp",
}
