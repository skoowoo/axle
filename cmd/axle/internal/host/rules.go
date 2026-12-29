package host

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/permission"
)

// LoadedRules is the host-resolved declarative permission rules ready to feed
// into axle.PermissionConfig.
type LoadedRules struct {
	Rules      *permission.Rules
	ModeLabel  string
	LoadedPath string
}

// ResolveRulesFile loads axle's declarative rules in precedence order:
//  1. Explicit --permission-rules path (errors if unreadable/invalid)
//  2. Workspace-local <cwd>/.axle/permissions.json if present
//  3. Workspace-local <cwd>/.axle/policy.json if present (legacy)
//  4. User-level ~/.config/axle/permissions.json if present
//  5. User-level ~/.config/axle/policy.json if present (legacy)
//  6. Built-in standard preset (permission.Preset(permission.ModeStandard))
func ResolveRulesFile(explicitPath, cwd string) (permission.Rules, string, string, error) {
	homePath, _ := axlecfg.RulesPath()
	return ResolveRulesFileWithHome(explicitPath, cwd, homePath)
}

// ResolveRulesFileWithHome is ResolveRulesFile with an injectable home config path for testing.
// homePath is the preferred permissions.json location; a sibling policy.json is used when
// permissions.json is absent.
func ResolveRulesFileWithHome(explicitPath, cwd, homePath string) (permission.Rules, string, string, error) {
	load := func(p string) (permission.Rules, string, string, error) {
		fc, err := permission.LoadRulesFile(p)
		if err != nil {
			return permission.Rules{}, "", "", err
		}
		return fc, permission.ModeLabel(fc), p, nil
	}
	if p := strings.TrimSpace(explicitPath); p != "" {
		return load(p)
	}
	if projPath := firstExistingPath(axlecfg.ProjectRulesPath(cwd), axlecfg.ProjectLegacyRulesPath(cwd)); projPath != "" {
		return load(projPath)
	}
	if hp := strings.TrimSpace(homePath); hp != "" {
		legacyHome := filepath.Join(filepath.Dir(hp), "policy.json")
		if home := firstExistingPath(hp, legacyHome); home != "" {
			return load(home)
		}
	}
	fc, _ := permission.Preset(permission.ModeStandard)
	return fc, string(permission.ModeStandard), "", nil
}

func firstExistingPath(paths ...string) string {
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// LoadRules resolves the active Rules, optional mode override, and
// write-protection rule for the loaded rules file.
func LoadRules(explicitPath, cwd string, permMode permission.Mode) (LoadedRules, error) {
	fc, modeLabel, loadedPath, err := ResolveRulesFile(explicitPath, cwd)
	if err != nil {
		return LoadedRules{}, err
	}
	if permMode != "" {
		if loadedPath == "" {
			if preset, ok := permission.Preset(permMode); ok {
				fc = preset
			}
		} else {
			fc.Mode = permMode
		}
		modeLabel = string(permMode)
	}
	if loadedPath != "" && !slices.Contains(fc.Path.DenyWrite, loadedPath) {
		fc.Path.DenyWrite = append(fc.Path.DenyWrite, loadedPath)
	}
	return LoadedRules{
		Rules:      &fc,
		ModeLabel:  modeLabel,
		LoadedPath: loadedPath,
	}, nil
}

// ApplyScopeToEngine updates a live permission.Engine when the user grants a
// session-scoped approval in an interactive surface.
func ApplyScopeToEngine(eng *permission.Engine, scopeKey string) {
	if eng == nil || scopeKey == "" {
		return
	}
	if prefix, ok := strings.CutPrefix(scopeKey, "bash:"); ok {
		if p := strings.TrimSpace(prefix); p != "" {
			eng.AllowCommand(p)
		}
		return
	}
	if scopeKey == "edit" || scopeKey == "write" {
		eng.AllowWorkspaceWrites()
	}
}

// CleanAbsPath normalizes p to a clean absolute path when possible.
func CleanAbsPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

// IsBroadWorkspaceRoot reports whether dir is the filesystem root or the user's
// home directory, where implicitly mounting a workspace would be unsafe.
func IsBroadWorkspaceRoot(dir string) bool {
	clean := filepath.Clean(dir)
	if filepath.Dir(clean) == clean {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if clean == filepath.Clean(home) {
			return true
		}
	}
	return false
}
