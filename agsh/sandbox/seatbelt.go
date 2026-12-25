package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// compileSeatbeltProfile generates a macOS Seatbelt (SBPL) policy string from p.
// Pure and cross-platform so SBPL generation and escaping can be unit-tested on any OS.
//
// Seatbelt follows last-match-wins semantics: broad allows come first, and
// explicit denies (sensitive reads, .git/hooks writes) come last so they always win.
func compileSeatbeltProfile(p Profile) (string, error) {
	var sb strings.Builder
	sb.Grow(2048)

	sb.WriteString("(version 1)\n")
	sb.WriteString("(deny default)\n")

	// Core process lifecycle, IPC, and system metadata required by normal CLI tools.
	sb.WriteString("(allow process-exec*)\n")
	sb.WriteString("(allow process-fork)\n")
	sb.WriteString("(allow signal (target self))\n")
	sb.WriteString("(allow signal (target same-sandbox))\n")
	sb.WriteString("(allow sysctl-read)\n")
	sb.WriteString("(allow mach-lookup)\n")
	sb.WriteString("(allow ipc-posix-shm*)\n")
	sb.WriteString("(allow file-ioctl)\n")
	sb.WriteString("(allow pseudo-tty)\n")

	// --- 1. File Read Rules ---
	if !p.RestrictReads {
		sb.WriteString("(allow file-read*)\n")
	} else {
		// Allow metadata traversal of parent directories so tools can resolve paths.
		sb.WriteString("(allow file-read-metadata)\n")
		for _, sysDir := range darwinSystemReadDirs {
			if err := writeSubpathRule(&sb, "allow", "file-read*", sysDir); err != nil {
				return "", err
			}
		}
		if p.WorkspaceRoot != "" {
			for _, expanded := range expandPathVariants(p.WorkspaceRoot) {
				if err := writeSubpathRule(&sb, "allow", "file-read*", expanded); err != nil {
					return "", err
				}
			}
		}
		if p.Dir != "" && p.Dir != p.WorkspaceRoot {
			for _, expanded := range expandPathVariants(p.Dir) {
				if err := writeSubpathRule(&sb, "allow", "file-read*", expanded); err != nil {
					return "", err
				}
			}
		}
		for _, rp := range p.ReadablePaths {
			for _, expanded := range expandPathVariants(rp) {
				if err := writeSubpathRule(&sb, "allow", "file-read*", expanded); err != nil {
					return "", err
				}
			}
		}
		for _, wp := range p.WritablePaths {
			for _, expanded := range expandPathVariants(wp) {
				if err := writeSubpathRule(&sb, "allow", "file-read*", expanded); err != nil {
					return "", err
				}
			}
		}
	}

	// Deny explicitly configured read-denied paths AFTER read allows (last-match-wins).
	for _, dp := range p.DeniedReadPaths {
		if dp == "" {
			continue
		}
		for _, expanded := range expandPathVariants(dp) {
			if err := writeSubpathRule(&sb, "deny", "file-read-data", expanded); err != nil {
				return "", err
			}
		}
	}

	// --- 2. File Write Rules ---
	// Harmless character devices always remain writable.
	for _, dev := range darwinSafeDevices {
		if err := writeLiteralRule(&sb, "allow", "file-write*", dev); err != nil {
			return "", err
		}
	}

	if p.AllowWrite {
		writableSet := collectWritablePaths(p)
		for _, wp := range writableSet {
			if err := writeSubpathRule(&sb, "allow", "file-write*", wp); err != nil {
				return "", err
			}
		}

		// Deny explicitly configured write-denied paths AFTER write allows (last-match-wins).
		for _, dp := range p.DeniedWritePaths {
			if dp == "" {
				continue
			}
			for _, expanded := range expandPathVariants(dp) {
				if err := writeSubpathRule(&sb, "deny", "file-write*", expanded); err != nil {
					return "", err
				}
			}
		}
	}

	// --- 3. Network Rules ---
	// Always allow local unix domain sockets (used by Go/system DNS/IPC helpers).
	sb.WriteString("(allow network* (local unix))\n")
	sb.WriteString("(allow network* (remote unix))\n")
	switch p.Network {
	case NetworkAll:
		sb.WriteString("(allow network*)\n")
	case NetworkLocalhost:
		sb.WriteString("(allow network-outbound (remote ip \"localhost:*\"))\n")
		sb.WriteString("(allow network-inbound (local ip \"localhost:*\"))\n")
		sb.WriteString("(allow network-bind (local ip \"localhost:*\"))\n")
	case NetworkNone:
		// All IP network access remains denied by (deny default).
	}

	return sb.String(), nil
}

func collectWritablePaths(p Profile) []string {
	seen := make(map[string]struct{}, 8)
	var out []string
	add := func(raw string) {
		if raw == "" {
			return
		}
		for _, v := range expandPathVariants(raw) {
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				out = append(out, v)
			}
		}
	}

	add(p.WorkspaceRoot)
	if !p.DenyTempWrite {
		add(os.TempDir())
		add("/tmp")
	}
	if !p.DenyCacheWrite {
		for _, cd := range defaultCacheDirs() {
			add(cd)
		}
	}
	for _, wp := range p.WritablePaths {
		add(wp)
	}
	return out
}

// expandPathVariants returns cleaned path plus its symlink-resolved counterpart
// (critical on macOS where /tmp -> /private/tmp and /var -> /private/var).
func expandPathVariants(p string) []string {
	abs := p
	if !filepath.IsAbs(abs) {
		if a, err := filepath.Abs(abs); err == nil {
			abs = a
		}
	}
	cleaned := filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		resolved = filepath.Clean(resolved)
		if resolved != cleaned {
			return []string{cleaned, resolved}
		}
	}
	return []string{cleaned}
}

func writeSubpathRule(sb *strings.Builder, verb, op, path string) error {
	quoted, err := quoteSBPLString(path)
	if err != nil {
		return err
	}
	sb.WriteByte('(')
	sb.WriteString(verb)
	sb.WriteByte(' ')
	sb.WriteString(op)
	sb.WriteString(" (subpath ")
	sb.WriteString(quoted)
	sb.WriteString("))\n")
	return nil
}

func writeLiteralRule(sb *strings.Builder, verb, op, path string) error {
	quoted, err := quoteSBPLString(path)
	if err != nil {
		return err
	}
	sb.WriteByte('(')
	sb.WriteString(verb)
	sb.WriteByte(' ')
	sb.WriteString(op)
	sb.WriteString(" (literal ")
	sb.WriteString(quoted)
	sb.WriteString("))\n")
	return nil
}

// quoteSBPLString safely quotes a path literal for SBPL, rejecting control
// characters (NUL/CR/LF) that could break rule boundaries.
func quoteSBPLString(s string) (string, error) {
	for i := 0; i < len(s); i++ {
		if s[i] == 0 || s[i] == '\n' || s[i] == '\r' {
			return "", fmt.Errorf("invalid control character in sandbox path %q", s)
		}
	}
	var sb strings.Builder
	sb.Grow(len(s) + 2)
	sb.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' || c == '"' {
			sb.WriteByte('\\')
		}
		sb.WriteByte(c)
	}
	sb.WriteByte('"')
	return sb.String(), nil
}

var darwinSafeDevices = []string{
	"/dev/null",
	"/dev/zero",
	"/dev/tty",
	"/dev/dtracehelper",
}

var darwinSystemReadDirs = []string{
	"/System",
	"/usr",
	"/bin",
	"/sbin",
	"/Library",
	"/opt",
	"/dev",
	"/private/etc",
	"/private/var/db",
	"/private/var/run",
	"/private/tmp",
	"/tmp",
}
