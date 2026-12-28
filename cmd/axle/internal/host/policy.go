package host

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/agsh"
	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

// Policy is the host-resolved declarative security policy ready to feed
// into axle.SafetyConfig.
type Policy struct {
	Config     *permission.PolicyConfig
	PathRules  []permission.PathRule
	ModeLabel  string
	LoadedPath string
}

// ResolvePolicyFile loads axle's declarative policy in precedence order:
//  1. Explicit --policy-config path (errors if unreadable/invalid)
//  2. Workspace-local <cwd>/.axle/policy.json if present
//  3. User-level ~/.config/axle/policy.json if present
//  4. Built-in standard preset (permission.Preset(permission.ModeStandard))
func ResolvePolicyFile(explicitPath, cwd string) (permission.PolicyConfig, string, string, error) {
	homePath, _ := axlecfg.PolicyConfigPath()
	return ResolvePolicyFileWithHome(explicitPath, cwd, homePath)
}

// ResolvePolicyFileWithHome is ResolvePolicyFile with an injectable home config path for testing.
func ResolvePolicyFileWithHome(explicitPath, cwd, homePath string) (permission.PolicyConfig, string, string, error) {
	load := func(p string) (permission.PolicyConfig, string, string, error) {
		fc, err := permission.LoadPolicyFile(p)
		if err != nil {
			return permission.PolicyConfig{}, "", "", err
		}
		return fc, permission.LabelForPolicy(fc), p, nil
	}
	if p := strings.TrimSpace(explicitPath); p != "" {
		return load(p)
	}
	if projPath := axlecfg.ProjectPolicyConfigPath(cwd); projPath != "" {
		if _, err := os.Stat(projPath); err == nil {
			return load(projPath)
		}
	}
	if hp := strings.TrimSpace(homePath); hp != "" {
		if _, err := os.Stat(hp); err == nil {
			return load(hp)
		}
	}
	fc, _ := permission.Preset(permission.ModeStandard)
	return fc, string(permission.ModeStandard), "", nil
}

// LoadPolicy resolves the active FileConfig, optional mode override, and
// write-protection rule for the loaded agsh policy file.
func LoadPolicy(explicitPath, cwd string, permMode permission.Mode) (Policy, error) {
	fc, modeLabel, loadedPath, err := ResolvePolicyFile(explicitPath, cwd)
	if err != nil {
		return Policy{}, err
	}
	if permMode != "" {
		if loadedPath == "" {
			if preset, ok := permission.Preset(permMode); ok {
				fc = preset
			}
		}
		modeLabel = string(permMode)
	}
	var pathRules []permission.PathRule
	if loadedPath != "" {
		pathRules = append(pathRules, permission.PathRule{
			Name:   "deny:write:active-policy-config",
			Action: runtime.PermissionDeny,
			Op:     agsh.FileWrite,
			Path:   loadedPath,
			Reason: "modifying active policy config is denied",
		})
	}
	return Policy{
		Config:     &fc,
		PathRules:  pathRules,
		ModeLabel:  modeLabel,
		LoadedPath: loadedPath,
	}, nil
}

// ApplyScopeToPolicy updates a live permission.Engine when the user grants a
// session-scoped or persistent approval in an interactive surface.
func ApplyScopeToPolicy(eng *permission.Engine, scopeKey string) {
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
		eng.AllowWrite(".")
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
