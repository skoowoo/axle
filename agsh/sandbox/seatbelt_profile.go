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
	if !p.DefaultReadDeny {
		sb.WriteString("(allow file-read*)\n")
	} else {
		// Allow metadata traversal of parent directories so tools can resolve paths,
		// and root inode read required by macOS dyld/libSystem during process startup.
		sb.WriteString("(allow file-read-metadata)\n")
		sb.WriteString("(allow file-read* (literal \"/\"))\n")
		readSeen := make(map[string]struct{}, 32)
		emitReadSubpath := func(raw string) error {
			if raw == "" {
				return nil
			}
			for _, expanded := range expandPathVariants(raw) {
				if _, ok := readSeen[expanded]; ok {
					continue
				}
				readSeen[expanded] = struct{}{}
				if err := writeSubpathRule(&sb, "allow", "file-read*", expanded); err != nil {
					return err
				}
			}
			return nil
		}
		for _, sysDir := range darwinSystemReadDirs {
			if err := emitReadSubpath(sysDir); err != nil {
				return "", err
			}
		}
		if !p.IsolateWrites {
			for _, tmpDir := range []string{"/private/tmp", "/tmp", os.TempDir()} {
				if err := emitReadSubpath(tmpDir); err != nil {
					return "", err
				}
			}
			for _, cd := range defaultCacheDirs() {
				if err := emitReadSubpath(cd); err != nil {
					return "", err
				}
			}
		}
		if err := emitReadSubpath(p.WorkspaceRoot); err != nil {
			return "", err
		}
		if p.Dir != "" && p.Dir != p.WorkspaceRoot {
			if err := emitReadSubpath(p.Dir); err != nil {
				return "", err
			}
		}
		for _, rp := range p.ReadablePaths {
			if err := emitReadSubpath(rp); err != nil {
				return "", err
			}
		}
		for _, wp := range p.WritablePaths {
			if err := emitReadSubpath(wp); err != nil {
				return "", err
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
	switch p.Network {
	case NetworkAll:
		sb.WriteString("(allow network*)\n")
	case NetworkNone:
		// All IP network access remains denied by (deny default).
		// Allow only local unix socket binding and essential system/workspace sockets
		// (blocking arbitrary host daemon sockets such as /var/run/docker.sock).
		sb.WriteString("(allow network* (local unix))\n")
		for _, sock := range darwinSafeUnixSockets {
			if err := writeUnixSocketLiteralRule(&sb, "allow", "network-outbound", sock); err != nil {
				return "", err
			}
		}
		if p.WorkspaceRoot != "" {
			for _, expanded := range expandPathVariants(p.WorkspaceRoot) {
				if err := writeUnixSocketSubpathRule(&sb, "allow", "network-outbound", expanded); err != nil {
					return "", err
				}
			}
		}
		if !p.IsolateWrites {
			for _, tmp := range []string{"/tmp", os.TempDir()} {
				if tmp == "" {
					continue
				}
				for _, expanded := range expandPathVariants(tmp) {
					if err := writeUnixSocketSubpathRule(&sb, "allow", "network-outbound", expanded); err != nil {
						return "", err
					}
				}
			}
		}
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
	if !p.IsolateWrites {
		add(os.TempDir())
		add("/tmp")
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
// (resolving the longest existing ancestor so non-existent denied paths like
// .git/config or .hylo under /var -> /private/var are also covered).
func expandPathVariants(p string) []string {
	abs := p
	if !filepath.IsAbs(abs) {
		if a, err := filepath.Abs(abs); err == nil {
			abs = a
		}
	}
	cleaned := filepath.Clean(abs)
	if resolved := resolveAncestorSymlinks(cleaned); resolved != cleaned {
		return []string{cleaned, resolved}
	}
	return []string{cleaned}
}

func resolveAncestorSymlinks(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(r)
	}
	dir := filepath.Dir(p)
	base := filepath.Base(p)
	for dir != "/" && dir != "." && dir != "" {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Clean(filepath.Join(r, base))
		}
		base = filepath.Join(filepath.Base(dir), base)
		dir = filepath.Dir(dir)
	}
	return p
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

func writeUnixSocketLiteralRule(sb *strings.Builder, verb, op, path string) error {
	quoted, err := quoteSBPLString(path)
	if err != nil {
		return err
	}
	sb.WriteByte('(')
	sb.WriteString(verb)
	sb.WriteByte(' ')
	sb.WriteString(op)
	sb.WriteString(" (remote unix-socket (path-literal ")
	sb.WriteString(quoted)
	sb.WriteString(")))\n")
	return nil
}

func writeUnixSocketSubpathRule(sb *strings.Builder, verb, op, path string) error {
	quoted, err := quoteSBPLString(path)
	if err != nil {
		return err
	}
	sb.WriteByte('(')
	sb.WriteString(verb)
	sb.WriteByte(' ')
	sb.WriteString(op)
	sb.WriteString(" (remote unix-socket (subpath ")
	sb.WriteString(quoted)
	sb.WriteString(")))\n")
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

var darwinSafeUnixSockets = []string{
	"/private/var/run/syslog",
	"/var/run/syslog",
}

var darwinSystemReadDirs = []string{
	"/System",
	"/usr",
	"/bin",
	"/sbin",
	"/Library",
	"/Applications",
	"/opt",
	"/dev",
	"/private/etc",
	"/private/var/db",
	"/private/var/run",
	"/private/var/select",
}
