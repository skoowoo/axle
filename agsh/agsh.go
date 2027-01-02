// Package agsh provides a single-import facade over agsh's subpackages
// (runtime, guard, sandbox, output, audit, builtin) for common Go SDK integrations.
//
// agsh is a pure safe shell execution & fact-classification kernel: it provides
// POSIX/Bash execution, OS sandboxing, workspace PathGuard, AST inspection,
// semantic command classification, output budgeting, background job management,
// and binary execution hooks (Hooks: BeforeRun, BeforeExec, BeforeFile).
// Business policy decisions (such as Allow/Ask/Deny and human approval flows)
// live in the embedding host/agent.
package agsh

import (
	"context"

	"github.com/skoowoo/axle/agsh/audit"
	"github.com/skoowoo/axle/agsh/builtin"
	"github.com/skoowoo/axle/agsh/guard"
	"github.com/skoowoo/axle/agsh/output"
	"github.com/skoowoo/axle/agsh/runtime"
	"github.com/skoowoo/axle/agsh/sandbox"
)

// --- Runtime ---

type (
	Shell           = runtime.Shell
	Config          = runtime.Config
	Hooks           = runtime.Hooks
	ExecEvent       = runtime.ExecEvent
	FileEvent       = runtime.FileEvent
	EnvConfig       = runtime.EnvConfig
	SandboxConfig   = runtime.SandboxConfig
	EnvironmentInfo = runtime.EnvironmentInfo
	BackgroundJob   = runtime.BackgroundJob
	Result          = runtime.Result
	BlockError      = runtime.BlockError
)

// New constructs a configured Shell ready for stateless per-Run execution
// with persistent OS background process management.
func New(cfg Config) (*Shell, error) { return runtime.New(cfg) }

// ForegroundContext bounds a host interactive hook to the originating foreground
// Run context (returning ok=false if a detached background job fires after Run returned).
func ForegroundContext(ctx context.Context) (context.Context, func(), bool) {
	return runtime.ForegroundContext(ctx)
}

// SandboxDegradationWarning returns a concise warning when the OS sandbox degraded
// from auto-detection or cannot enforce the requested network mode.
func SandboxDegradationWarning(caps Capabilities, net NetworkMode) string {
	return runtime.SandboxDegradationWarning(caps, net)
}

// --- Shell Facts, AST Inspection & PathGuard ---

type (
	CommandCategory   = guard.CommandCategory
	CommandRequest    = guard.CommandRequest
	FileRequest       = guard.FileRequest
	FileOp            = guard.FileOp
	ReadAccess        = guard.ReadAccess
	BoundaryRule      = guard.BoundaryRule
	PathGuard         = guard.PathGuard
	PathGuardConfig   = guard.PathGuardConfig
	PathCheck         = guard.PathCheck
	Classifier        = guard.Classifier
	ClassifyFunc      = guard.ClassifyFunc
	Inspection        = guard.Inspection
	InspectedCommand  = guard.InspectedCommand
	InspectedRedirect = guard.InspectedRedirect
)

const (
	CategoryUnknown     = guard.CategoryUnknown
	CategoryReadOnly    = guard.CategoryReadOnly
	CategoryMutating    = guard.CategoryMutating
	CategoryDestructive = guard.CategoryDestructive
	CategoryNetwork     = guard.CategoryNetwork
	CategoryExecWrapper = guard.CategoryExecWrapper
)

const (
	FileRead  = guard.FileRead
	FileWrite = guard.FileWrite
	FileAny   = guard.FileAny
)

const (
	ReadAllow = guard.ReadAllow
	ReadDeny  = guard.ReadDeny
)

func ParseReadAccess(s string) (ReadAccess, bool)           { return guard.ParseReadAccess(s) }
func ParseCommandCategory(s string) (CommandCategory, bool) { return guard.ParseCommandCategory(s) }
func CommandBaseName(arg string) string                     { return guard.CommandBaseName(arg) }
func NormalizeCommandArgv(argv []string) []string           { return guard.NormalizeCommandArgv(argv) }
func NewPathGuard(cfg PathGuardConfig) *PathGuard           { return guard.NewPathGuard(cfg) }
func ExpandHome(p string) string                            { return guard.ExpandHome(p) }
func DefaultClassifier() *Classifier                        { return guard.DefaultClassifier() }
func NewClassifier() *Classifier                            { return guard.NewClassifier() }
func DefaultSensitivePaths() []string                       { return guard.DefaultSensitivePaths() }
func CommandScope(argv []string) string                     { return guard.CommandScope(argv) }
func ClassifyCommand(argv []string) (CommandCategory, string) {
	return guard.ClassifyCommand(argv)
}
func IsCatastrophicRM(argv []string) bool               { return guard.IsCatastrophicRM(argv) }
func Inspect(cls *Classifier, script string) Inspection { return guard.Inspect(cls, script) }
func FormatInspection(ins Inspection) string            { return guard.FormatInspection(ins) }
func IsReadOnlyScript(cls *Classifier, script string) bool {
	return guard.IsReadOnlyScript(cls, script)
}

// --- Sandbox ---

type (
	Sandbox        = sandbox.Sandbox
	SandboxProfile = sandbox.Profile
	NoopSandbox    = sandbox.Noop
	NetworkMode    = sandbox.NetworkMode
	Capabilities   = sandbox.Capabilities
	DoctorReport   = sandbox.DoctorReport
)

const (
	NetworkAll  = sandbox.NetworkAll
	NetworkNone = sandbox.NetworkNone
)

func ResolveSandbox(name string) (Sandbox, error)   { return sandbox.Resolve(name) }
func ParseNetworkMode(s string) (NetworkMode, bool) { return sandbox.ParseNetworkMode(s) }
func AutoSandbox() Sandbox                          { return sandbox.Auto() }
func Doctor() DoctorReport                          { return sandbox.Doctor() }
func MaybeRunTrampoline()                           { sandbox.MaybeRunTrampoline() }

// --- Output ---

type (
	OutputConfig   = output.BudgetConfig
	OutputSnapshot = output.Snapshot
)

// --- Audit ---

type (
	AuditSink  = audit.Sink
	AuditEvent = audit.Event
	AuditFunc  = audit.FuncSink
)

const AuditKindApproval = audit.KindApproval

func OpenAuditFile(path string) (*audit.JSONLSink, error) { return audit.OpenJSONLFile(path) }
func MultiAuditSink(sinks ...AuditSink) AuditSink         { return audit.MultiSink(sinks...) }

// --- Builtin ---

type (
	BuiltinRegistry = builtin.Registry
	BuiltinIO       = builtin.IO
	BuiltinFunc     = builtin.Func
)

func NewBuiltinRegistry() *BuiltinRegistry { return builtin.NewRegistry() }
