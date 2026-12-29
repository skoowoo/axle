package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCompileSeatbeltProfileSecurityOrder(t *testing.T) {
	ws := t.TempDir()
	secretDir := filepath.Join(t.TempDir(), "secrets")

	prof := Profile{
		WorkspaceRoot:    ws,
		Dir:              ws,
		AllowWrite:       true,
		DefaultReadDeny:  true,
		DeniedReadPaths:  []string{secretDir},
		DeniedWritePaths: []string{filepath.Join(ws, ".git", "hooks"), filepath.Join(ws, ".git", "config")},
		Network:          NetworkNone,
	}

	sbpl, err := compileSeatbeltProfile(prof)
	if err != nil {
		t.Fatalf("CompileSeatbeltProfile: %v", err)
	}

	// Verify last-match-wins ordering:
	// 1. Sensitive read deny must appear AFTER workspace read allow.
	allowReadIdx := strings.Index(sbpl, "(allow file-read* (subpath ")
	denyReadIdx := strings.Index(sbpl, "(deny file-read-data (subpath ")
	if allowReadIdx < 0 || denyReadIdx < 0 || denyReadIdx <= allowReadIdx {
		t.Fatalf("expected deny file-read-data after allow file-read*:\n%s", sbpl)
	}

	// 2. .git/hooks write deny must appear AFTER workspace write allow.
	allowWriteIdx := strings.Index(sbpl, `(allow file-write* (subpath "`+filepath.Clean(ws)+`"`)
	denyHooksIdx := strings.Index(sbpl, `.git/hooks"`)
	if allowWriteIdx < 0 || denyHooksIdx < 0 || denyHooksIdx <= allowWriteIdx {
		t.Fatalf("expected .git/hooks deny after workspace write allow:\n%s", sbpl)
	}

	// 3. NetworkNone must not allow IP network access.
	if strings.Contains(sbpl, "(allow network*)") || strings.Contains(sbpl, "remote ip") {
		t.Fatalf("NetworkNone must not emit IP network allows:\n%s", sbpl)
	}

	// 4. NetworkLocalhost emits localhost-only IP rules.
	prof.Network = NetworkLocalhost
	sbplLocal, err := compileSeatbeltProfile(prof)
	if err != nil {
		t.Fatalf("localhost compile: %v", err)
	}
	if !strings.Contains(sbplLocal, `remote ip "localhost:*"`) {
		t.Fatalf("expected localhost network rule:\n%s", sbplLocal)
	}

	// 5. Permissive defaults: AllowWrite permits /tmp and OS user cache dirs when DenyTempWrite/DenyCacheWrite are false,
	//    and does not inject hardcoded sensitive path denies when DeniedReadPaths is empty.
	permissive, err := compileSeatbeltProfile(Profile{
		WorkspaceRoot: ws,
		Dir:           ws,
		AllowWrite:    true,
		Network:       NetworkAll,
	})
	if err != nil {
		t.Fatalf("permissive compile: %v", err)
	}
	if !strings.Contains(permissive, `(allow file-write* (subpath "/tmp"))`) && !strings.Contains(permissive, `(allow file-write* (subpath "/private/tmp"))`) {
		t.Fatalf("expected temp dir writable by default:\n%s", permissive)
	}
	if cacheDirs := defaultCacheDirs(); len(cacheDirs) > 0 {
		if !strings.Contains(permissive, cacheDirs[0]) {
			t.Fatalf("expected OS cache dir %q writable by default:\n%s", cacheDirs[0], permissive)
		}
		lockedCache, err := compileSeatbeltProfile(Profile{
			WorkspaceRoot:  ws,
			Dir:            ws,
			AllowWrite:     true,
			DenyCacheWrite: true,
			Network:        NetworkAll,
		})
		if err != nil {
			t.Fatalf("locked cache compile: %v", err)
		}
		if strings.Contains(lockedCache, cacheDirs[0]) {
			t.Fatalf("DenyCacheWrite=true must omit OS cache dir %q:\n%s", cacheDirs[0], lockedCache)
		}
		llDefault := buildLandlockSpec(Profile{WorkspaceRoot: ws, AllowWrite: true})
		llDenied := buildLandlockSpec(Profile{WorkspaceRoot: ws, AllowWrite: true, DenyCacheWrite: true})
		hasCache := func(paths []string, target string) bool {
			for _, p := range paths {
				if p == target {
					return true
				}
			}
			return false
		}
		if !hasCache(llDefault.WritePaths, cacheDirs[0]) {
			t.Fatalf("expected Landlock default WritePaths to include %q, got %v", cacheDirs[0], llDefault.WritePaths)
		}
		if hasCache(llDenied.WritePaths, cacheDirs[0]) {
			t.Fatalf("expected Landlock DenyCacheWrite=true to omit %q, got %v", cacheDirs[0], llDenied.WritePaths)
		}
	}
	if strings.Contains(permissive, "deny file-read-data") {
		t.Fatalf("permissive profile must not emit hardcoded sensitive read denies:\n%s", permissive)
	}

	// 6. DefaultReadDeny grants matching read access for temp/cache dirs when allowed for write,
	//    and omits them when DenyTempWrite/DenyCacheWrite are set; includes /Applications & Linux /run,/sys,/opt.
	strictRead, err := compileSeatbeltProfile(Profile{
		WorkspaceRoot:   ws,
		Dir:             ws,
		AllowWrite:      true,
		DefaultReadDeny: true,
		Network:         NetworkAll,
	})
	if err != nil {
		t.Fatalf("strictRead compile: %v", err)
	}
	if !strings.Contains(strictRead, `(allow file-read* (subpath "/Applications"))`) {
		t.Fatalf("expected /Applications in macOS system read dirs:\n%s", strictRead)
	}
	if cacheDirs := defaultCacheDirs(); len(cacheDirs) > 0 {
		if !strings.Contains(strictRead, `(allow file-read* (subpath "`+cacheDirs[0]+`"`) {
			t.Fatalf("expected cache dir %q readable under DefaultReadDeny when DenyCacheWrite=false:\n%s", cacheDirs[0], strictRead)
		}
		strictNoCache, err := compileSeatbeltProfile(Profile{
			WorkspaceRoot:   ws,
			Dir:             ws,
			AllowWrite:      true,
			DefaultReadDeny: true,
			DenyTempWrite:   true,
			DenyCacheWrite:  true,
			Network:         NetworkNone,
		})
		if err != nil {
			t.Fatalf("strictNoCache compile: %v", err)
		}
		if strings.Contains(strictNoCache, cacheDirs[0]) {
			t.Fatalf("DenyCacheWrite=true must omit cache dir %q from DefaultReadDeny:\n%s", cacheDirs[0], strictNoCache)
		}
	}
	llStrict := buildLandlockSpec(Profile{WorkspaceRoot: ws, AllowWrite: true, DefaultReadDeny: true})
	for _, wantDir := range []string{"/run", "/sys", "/opt"} {
		found := false
		for _, p := range llStrict.ReadPaths {
			if p == wantDir {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected Linux Landlock ReadPaths to include %q, got %v", wantDir, llStrict.ReadPaths)
		}
	}
}

func TestQuoteSBPLStringInjectionDefense(t *testing.T) {
	// Quotes and backslashes must be escaped.
	q, err := quoteSBPLString(`/tmp/a"b\c`)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if q != `"/tmp/a\"b\\c"` {
		t.Fatalf("got %s, want %s", q, `"/tmp/a\"b\\c"`)
	}

	// Newlines or NUL bytes must be rejected to prevent SBPL rule injection.
	for _, bad := range []string{"/tmp/ok\n(allow default)", "/tmp/bad\r", "/tmp/bad\x00"} {
		if _, err := quoteSBPLString(bad); err == nil {
			t.Fatalf("expected error for malicious path %q", bad)
		}
	}
}

func TestEnvFilter(t *testing.T) {
	env := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/Users/dev",
		"TERM=dumb",
		"COLORTERM=truecolor",
		"GOPATH=/Users/dev/go",
		"OPENAI_API_KEY=sk-secret",
		"GITHUB_TOKEN=ghp_12345",
		"SSH_AUTH_SOCK=/tmp/ssh-agent.sock",
		"AWS_SECRET_ACCESS_KEY=aws-secret",
		"MY_APP_CUSTOM_TOKEN=tok",
		"db_password=pw",
		"KEEP_ME_TOKEN=allowed-explicitly",
	}

	filter := NewSensitiveEnvFilter([]string{"KEEP_ME_TOKEN"})
	cleaned, stripped := filter.Filter(env)

	joined := strings.Join(cleaned, "\n")
	for _, mustKeep := range []string{"PATH=", "HOME=", "TERM=", "COLORTERM=", "GOPATH=", "KEEP_ME_TOKEN=allowed-explicitly"} {
		if !strings.Contains(joined, mustKeep) {
			t.Fatalf("expected %q to be preserved, got:\n%s", mustKeep, joined)
		}
	}
	for _, mustStrip := range []string{"OPENAI_API_KEY", "GITHUB_TOKEN", "SSH_AUTH_SOCK", "AWS_SECRET_ACCESS_KEY", "MY_APP_CUSTOM_TOKEN", "db_password"} {
		if strings.Contains(joined, mustStrip) {
			t.Fatalf("expected %q to be stripped, got:\n%s", mustStrip, joined)
		}
	}
	if len(stripped) != 6 {
		t.Fatalf("expected 6 stripped keys, got %d (%v)", len(stripped), stripped)
	}
}

func TestLandlockSpecRoundTrip(t *testing.T) {
	ws := t.TempDir()
	spec := buildLandlockSpec(Profile{
		WorkspaceRoot:   ws,
		AllowWrite:      true,
		DefaultReadDeny: true,
		Network:         NetworkNone,
	})

	enc, err := encodeLandlockSpec(spec)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	dec, err := decodeLandlockSpec(enc)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if dec.Network != NetworkNone || len(dec.ReadPaths) == 0 || len(dec.WritePaths) == 0 {
		t.Fatalf("unexpected decoded spec: %+v", dec)
	}
}

func TestDoctorAndResolve(t *testing.T) {
	rep := Doctor()
	if rep.OS == "" || rep.Arch == "" || len(rep.Backends) != 2 {
		t.Fatalf("unexpected doctor report: %+v", rep)
	}
	sbOff, err := Resolve("off")
	if err != nil || sbOff.Capabilities().Name != "noop" {
		t.Fatalf("Resolve(off) failed: sb=%v err=%v", sbOff, err)
	}
	if _, err := Resolve("auto"); err != nil {
		t.Fatalf("Resolve(auto) should never fail: %v", err)
	}
	if _, err := Resolve("bogus"); err == nil {
		t.Fatalf("Resolve(bogus) should fail")
	}
}

func BenchmarkEnvFilter(b *testing.B) {
	env := []string{
		"PATH=/usr/bin:/bin", "HOME=/Users/dev", "USER=dev", "SHELL=/bin/zsh",
		"TERM=dumb", "CI=1", "NO_COLOR=1", "GOPATH=/Users/dev/go",
		"OPENAI_API_KEY=sk-1", "GITHUB_TOKEN=ghp_1", "SSH_AUTH_SOCK=/tmp/s",
	}
	filter := NewSensitiveEnvFilter([]string{"GITHUB_TOKEN"})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cleaned, _ := filter.Filter(env)
		if len(cleaned) == 0 {
			b.Fatal("unexpected")
		}
	}
}

func BenchmarkCompileSeatbeltProfile(b *testing.B) {
	prof := Profile{
		WorkspaceRoot:    "/tmp/ws",
		Dir:              "/tmp/ws",
		AllowWrite:       true,
		DeniedReadPaths:  []string{"/Users/dev/.ssh", "/Users/dev/.aws"},
		DeniedWritePaths: []string{"/tmp/ws/.git/hooks"},
		Network:          NetworkNone,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s, err := compileSeatbeltProfile(prof)
		if err != nil || len(s) == 0 {
			b.Fatal(err)
		}
	}
}

func TestDefaultCacheDirsIncludesGoModCache(t *testing.T) {
	customModCache := filepath.Join(t.TempDir(), "custom-modcache")
	t.Setenv("GOMODCACHE", customModCache)
	t.Setenv("GOCACHE", "")
	t.Setenv("GOPATH", "")

	prof := Profile{
		WorkspaceRoot: t.TempDir(),
		AllowWrite:    true,
	}
	sbpl, err := compileSeatbeltProfile(prof)
	if err != nil {
		t.Fatalf("compileSeatbeltProfile: %v", err)
	}
	if !strings.Contains(sbpl, customModCache) {
		t.Fatalf("expected Seatbelt profile to allow GOMODCACHE %q:\n%s", customModCache, sbpl)
	}
}

func TestLandlockExcludesDeniedReadPathsUnderBroadRead(t *testing.T) {
	root := t.TempDir()
	// Simulate /home/alice with sensitive dirs (.ssh, .config/axle) and normal siblings.
	home := filepath.Join(root, "home", "alice")
	sshDir := filepath.Join(home, ".ssh")
	axleCfgDir := filepath.Join(home, ".config", "axle")
	gitCfgDir := filepath.Join(home, ".config", "git")
	projDir := filepath.Join(home, "projects")
	usrDir := filepath.Join(root, "usr")
	for _, d := range []string{sshDir, axleCfgDir, gitCfgDir, projDir, usrDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[user]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sshDir, filepath.Join(home, "ssh-link")); err != nil {
		t.Fatal(err)
	}

	denied := normalizeDeniedPaths([]string{sshDir, axleCfgDir})
	allowed := expandAllowedRootsExcludingDenied(root, denied, os.ReadDir)

	// Neither root, nor any strict ancestor of denied paths, nor denied paths, nor symlink to denied may be allowed.
	for _, forbidden := range []string{
		root,
		filepath.Join(root, "home"),
		home,
		filepath.Join(home, ".config"),
		sshDir,
		axleCfgDir,
		filepath.Join(home, "ssh-link"),
	} {
		if slices.Contains(allowed, forbidden) {
			t.Fatalf("forbidden path %q was allowed in Landlock expansion: %v", forbidden, allowed)
		}
	}

	// Non-denied siblings at every level must remain readable.
	for _, want := range []string{
		usrDir,
		projDir,
		filepath.Join(home, ".gitconfig"),
		gitCfgDir,
	} {
		if !slices.Contains(allowed, want) {
			t.Fatalf("expected non-denied sibling %q to be allowed, got: %v", want, allowed)
		}
	}

	// Full buildLandlockSpec with DefaultReadDeny=false and DeniedReadPaths must never emit "/".
	spec := buildLandlockSpec(Profile{
		WorkspaceRoot:   projDir,
		DefaultReadDeny: false,
		DeniedReadPaths: []string{sshDir, axleCfgDir},
	})
	if slices.Contains(spec.ReadPaths, "/") {
		t.Fatalf("broad-read Landlock spec with DeniedReadPaths must never allow '/': %v", spec.ReadPaths)
	}
	for _, p := range spec.ReadPaths {
		if pathMatchesAnyDenied(p, denied) {
			t.Fatalf("Landlock spec allowed denied path %q: %v", p, spec.ReadPaths)
		}
	}
}
