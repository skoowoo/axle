package permission

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

// ShellTarget is implemented by shell executors (such as workspace.AgshExec)
// that accept objective execution-posture updates without depending on permission.Mode.
type ShellTarget interface {
	SetAllowWrite(allow bool)
	SetNetworkMode(mode agsh.NetworkMode)
}

// ShellEnforcement selects how bash tool calls are enforced between runtime pre-flight
// and agsh post-expansion hooks.
type ShellEnforcement int

const (
	// ShellEnforcementNone applies when no agsh executor is attached.
	ShellEnforcementNone ShellEnforcement = iota
	// ShellEnforcementDelegated delegates bash policy and approval to agsh post-expansion hooks.
	ShellEnforcementDelegated
	// ShellEnforcementPreFlight enforces bash statically via Engine.PreFlightPolicy (e.g. SuspendApprover).
	ShellEnforcementPreFlight
	// ShellEnforcementCustomPolicy keeps agsh hard red lines/PathGuard/OS sandbox active while
	// a caller-supplied CustomPolicy gates runtime tool calls pre-flight.
	ShellEnforcementCustomPolicy
)

// ControllerConfig configures single-source compilation of a Controller from
// declarative PolicyConfig / Mode plus workspace paths and explicit rules.
type ControllerConfig struct {
	Cwd               string
	PolicyConfig      *PolicyConfig // optional explicit declarative policy; nil uses Preset(Mode)
	Mode              Mode          // preset (default: ModeStandard); layered onto PolicyConfig when both are set
	ExtraReadableDirs []string
	ExtraWritableDirs []string
	CommandRules      []CommandRule
	PathRules         []PathRule
	LayeredPolicies   []runtime.PermissionPolicy
	CustomPolicy      runtime.PermissionPolicy
	Enforcement       ShellEnforcement
	DisableWorkspace  bool // when true, skips workspace self-protection rules and shell compilation
}

// Controller is the single source of truth coordinating a live *Engine, its shared
// *agsh.PathGuard, compiled agsh.Config, runtime PermissionPolicy, and any bound
// ShellTarget across runtime SetMode transitions.
type Controller struct {
	mu            sync.Mutex
	engine        *Engine
	shellCfg      agsh.Config
	enforcement   ShellEnforcement
	mode          Mode
	layered       []runtime.PermissionPolicy
	customPolicy  runtime.PermissionPolicy
	baseNetMode   agsh.NetworkMode
	denyTempWrite bool
	shellTarget   ShellTarget
	policySetter  func(runtime.PermissionPolicy)
}

// NewController validates opts, compiles the unified *Engine, *agsh.PathGuard, and
// agsh.Config once, and returns a concurrency-safe Controller.
func NewController(opts ControllerConfig) (*Controller, error) {
	mode := opts.Mode
	if mode == "" {
		mode = ModeStandard
	}
	parsedMode, ok := ParseMode(string(mode))
	if !ok {
		return nil, fmt.Errorf("unknown permission mode: %q (want readonly|supervised|standard|permissive)", opts.Mode)
	}

	var layered []runtime.PermissionPolicy
	if opts.CustomPolicy == nil {
		for _, p := range opts.LayeredPolicies {
			if p != nil {
				layered = append(layered, p)
			}
		}
	}

	c := &Controller{
		enforcement:  opts.Enforcement,
		mode:         parsedMode,
		layered:      layered,
		customPolicy: opts.CustomPolicy,
		baseNetMode:  agsh.NetworkAll,
	}

	if opts.DisableWorkspace || opts.Enforcement == ShellEnforcementNone {
		return c, nil
	}

	cwd := strings.TrimSpace(opts.Cwd)
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("permission controller: getwd: %w", err)
		}
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return nil, fmt.Errorf("permission controller: abs cwd: %w", err)
	}
	absCwd = filepath.Clean(absCwd)

	var fc PolicyConfig
	if opts.PolicyConfig != nil {
		fc = *opts.PolicyConfig
	} else {
		preset, _ := Preset(parsedMode)
		if opts.Enforcement == ShellEnforcementCustomPolicy {
			// Keep red-line denies, PathGuard, and OS sandbox active inside agsh
			// without double-prompting while CustomPolicy gates calls pre-flight.
			preset.Command.Default = string(runtime.PermissionAllow)
			preset.Path.DefaultWrite = string(runtime.PermissionAllow)
			preset.Command.Ask = nil
			preset.Command.AskCategories = nil
		}
		fc = preset
	}

	eng, err := fc.BuildEngine(absCwd)
	if err != nil {
		return nil, fmt.Errorf("permission controller: %w", err)
	}
	if len(opts.ExtraReadableDirs) > 0 {
		eng.AllowRead(opts.ExtraReadableDirs...)
	}
	if len(opts.ExtraWritableDirs) > 0 {
		eng.AllowWrite(opts.ExtraWritableDirs...)
	}
	// Always protect workspace-local policy file, git hooks/config, and ~/.config/axle.
	applyProtectedPaths(eng)
	if len(opts.CommandRules) > 0 {
		eng.AddCommandRule(opts.CommandRules...)
	}
	if len(opts.PathRules) > 0 {
		eng.AddPathRule(opts.PathRules...)
	}

	rtCfg, err := fc.BuildShellConfig(absCwd, eng)
	if err != nil {
		return nil, fmt.Errorf("permission controller: %w", err)
	}

	baseNet := rtCfg.Sandbox.Network
	if eng.IsReadOnly() && baseNet == agsh.NetworkNone {
		baseNet = agsh.NetworkAll
	}
	c.engine = eng
	c.shellCfg = rtCfg
	c.baseNetMode = baseNet
	c.denyTempWrite = rtCfg.Sandbox.DenyTempWrite

	// When both an explicit PolicyConfig and an explicit Mode are supplied under
	// delegated/pre-flight enforcement, layer Mode onto the compiled Engine and
	// shell posture while preserving custom PolicyConfig rules.
	if opts.PolicyConfig != nil && opts.Mode != "" &&
		(opts.Enforcement == ShellEnforcementDelegated || opts.Enforcement == ShellEnforcementPreFlight) {
		if err := eng.ApplyMode(parsedMode); err != nil {
			if rtCfg.Audit != nil {
				_ = rtCfg.Audit.Close()
			}
			return nil, fmt.Errorf("permission controller: %w", err)
		}
		allowWrite := parsedMode != ModeReadOnly
		c.shellCfg.ReadOnly = !allowWrite
		if pg := eng.PathGuard(); pg != nil {
			pg.SetTempWriteAllowed(allowWrite && !c.denyTempWrite)
		}
		if !allowWrite {
			c.shellCfg.Sandbox.Network = agsh.NetworkNone
		} else {
			c.shellCfg.Sandbox.Network = c.baseNetMode
		}
	}

	return c, nil
}

// Engine returns the compiled live *Engine (nil when workspace/agsh is disabled).
func (c *Controller) Engine() *Engine {
	if c == nil {
		return nil
	}
	return c.engine
}

// PathGuard returns the shared *agsh.PathGuard compiled for this controller.
func (c *Controller) PathGuard() *agsh.PathGuard {
	if c == nil || c.engine == nil {
		return nil
	}
	return c.engine.PathGuard()
}

// ShellConfig returns the compiled agsh.Config ready to pass into workspace.NewAgshExec.
func (c *Controller) ShellConfig() agsh.Config {
	if c == nil {
		return agsh.Config{}
	}
	return c.shellCfg
}

// BindShell registers the shell executor that receives objective posture updates on SetMode.
func (c *Controller) BindShell(target ShellTarget) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.shellTarget = target
	c.mu.Unlock()
}

// BindPolicySetter registers the callback (typically Agent.SetPermissionPolicy)
// updated atomically whenever SetMode changes the active policy.
func (c *Controller) BindPolicySetter(fn func(runtime.PermissionPolicy)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.policySetter = fn
	c.mu.Unlock()
}

// Policy returns the active composed runtime.PermissionPolicy for this controller.
func (c *Controller) Policy() runtime.PermissionPolicy {
	if c == nil {
		return NewModePolicy(ModeStandard)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buildPolicyLocked(c.mode)
}

func (c *Controller) buildPolicyLocked(mode Mode) runtime.PermissionPolicy {
	if c.customPolicy != nil && c.enforcement == ShellEnforcementCustomPolicy {
		return c.customPolicy
	}
	var base runtime.PermissionPolicy
	switch c.enforcement {
	case ShellEnforcementDelegated:
		if c.engine != nil {
			base = c.engine
		} else {
			base = NewModePolicy(mode)
		}
	case ShellEnforcementPreFlight:
		if c.engine != nil {
			base = c.engine.PreFlightPolicy()
		} else {
			base = NewModePolicy(mode)
		}
	default:
		base = NewModePolicy(mode)
	}
	return composeLayered(c.layered, base)
}

// SetMode atomically updates the active restriction level across the Engine,
// shared PathGuard, bound ShellTarget, and Agent PermissionPolicy.
//
// When constructed with ShellEnforcementCustomPolicy (Safety.Policy), SetMode
// updates the backing OS sandbox and PathGuard posture (AllowWrite, Network)
// while preserving the caller's CustomPolicy so explicit policy overrides are
// never silently discarded.
func (c *Controller) SetMode(mode Mode) error {
	if c == nil {
		return nil
	}
	parsed, ok := ParseMode(string(mode))
	if !ok {
		return fmt.Errorf("unknown permission mode: %q (want readonly|supervised|standard|permissive)", mode)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	var (
		nextPolicy runtime.PermissionPolicy
		allowWrite = parsed != ModeReadOnly
		nextNet    = c.baseNetMode
	)
	if !allowWrite {
		nextNet = agsh.NetworkNone
	}

	switch c.enforcement {
	case ShellEnforcementDelegated, ShellEnforcementPreFlight:
		if err := c.applyEngineLocked(parsed, allowWrite, nextNet); err != nil {
			return err
		}

	case ShellEnforcementCustomPolicy:
		targetMode := ModePermissive
		if parsed == ModeReadOnly {
			targetMode = ModeReadOnly
		}
		if err := c.applyEngineLocked(targetMode, allowWrite, nextNet); err != nil {
			return err
		}
	}

	nextPolicy = c.buildPolicyLocked(parsed)
	c.mode = parsed
	if c.policySetter != nil && nextPolicy != nil {
		c.policySetter(nextPolicy)
	}
	return nil
}

func (c *Controller) applyEngineLocked(engineMode Mode, allowWrite bool, nextNet agsh.NetworkMode) error {
	if c.engine != nil {
		if err := c.engine.ApplyMode(engineMode); err != nil {
			return err
		}
		if pg := c.engine.PathGuard(); pg != nil {
			pg.SetTempWriteAllowed(allowWrite && !c.denyTempWrite)
		}
	}
	if c.shellTarget != nil {
		c.shellTarget.SetAllowWrite(allowWrite)
		c.shellTarget.SetNetworkMode(nextNet)
	}
	return nil
}

func composeLayered(layers []runtime.PermissionPolicy, base runtime.PermissionPolicy) runtime.PermissionPolicy {
	if len(layers) == 0 {
		return base
	}
	chain := make([]runtime.PermissionPolicy, 0, len(layers)+1)
	chain = append(chain, layers...)
	chain = append(chain, base)
	return runtime.ComposePermissionPolicies(chain...)
}
