// Package agsh provides a single-import facade over agsh's subpackages
// (runtime, policy, sandbox, output, audit, builtin) for common Go SDK integrations.
//
// agsh is a pure safe shell execution & fact-classification kernel: it provides
// POSIX/Bash execution, OS sandboxing, workspace PathGuard, AST inspection,
// semantic command classification, output budgeting, background job management,
// and binary execution hooks (BeforeRun, BeforeExec, BeforeFile, BeforeDir).
// Business policy decisions (such as Allow/Ask/Deny and human approval flows)
// live in the embedding host/agent.
package agsh

import (
	"context"

	"github.com/skoowoo/axle/agsh/audit"
	"github.com/skoowoo/axle/agsh/builtin"
	"github.com/skoowoo/axle/agsh/output"
	"github.com/skoowoo/axle/agsh/policy"
	"github.com/skoowoo/axle/agsh/runtime"
	"github.com/skoowoo/axle/agsh/sandbox"
)

// --- Runtime ---

type (
	Shell             = runtime.Shell
	Config            = runtime.Config
	ExecEvent         = runtime.ExecEvent
	FileEvent         = runtime.FileEvent
	DirEvent          = runtime.DirEvent
	EnvConfig         = runtime.EnvConfig
	SandboxConfig     = runtime.SandboxConfig
	EnvironmentInfo   = runtime.EnvironmentInfo
	BackgroundJobInfo = runtime.BackgroundJobInfo
	Result            = runtime.Result
	BlockError        = runtime.BlockError
)

// New constructs a configured Shell ready for stateless per-Run execution
// with persistent OS background process management.
func New(cfg Config) (*Shell, error) { return runtime.New(cfg) }

// ForegroundContext bounds a host interactive hook to the originating foreground
// Run context (returning ok=false if a detached background job fires after Run returned).
func ForegroundContext(ctx context.Context) (context.Context, func(), bool) {
	return runtime.ForegroundContext(ctx)
}

// --- Shell Facts, AST Inspection & PathGuard ---

type (
	CommandCategory   = policy.CommandCategory
	CommandRequest    = policy.CommandRequest
	FileRequest       = policy.FileRequest
	FileOp            = policy.FileOp
	PathRule          = policy.PathRule
	PathPattern       = policy.PathPattern
	PathMatch         = policy.PathMatch
	PathMatcher       = policy.PathMatcher
	PathGuard         = policy.PathGuard
	PathGuardConfig   = policy.PathGuardConfig
	PathCheckResult   = policy.CheckResult
	Classifier        = policy.Classifier
	ClassifyFunc      = policy.ClassifyFunc
	Inspection        = policy.Inspection
	InspectedCommand  = policy.InspectedCommand
	InspectedRedirect = policy.InspectedRedirect
)

const (
	CategoryUnknown     = policy.CategoryUnknown
	CategoryReadOnly    = policy.CategoryReadOnly
	CategoryMutating    = policy.CategoryMutating
	CategoryDestructive = policy.CategoryDestructive
	CategoryNetwork     = policy.CategoryNetwork
	CategoryExecWrapper = policy.CategoryExecWrapper
)

const (
	FileRead    = policy.FileRead
	FileWrite   = policy.FileWrite
	FileReadDir = policy.FileReadDir
	FileStat    = policy.FileStat
	FileReadAny = policy.FileReadAny
	FileAny     = policy.FileAny
)

func ParseCommandCategory(s string) (CommandCategory, bool) { return policy.ParseCommandCategory(s) }
func CommandBaseName(arg string) string                     { return policy.CommandBaseName(arg) }
func NormalizeCommandArgv(argv []string) []string           { return policy.NormalizeCommandArgv(argv) }
func NewPathGuard(cfg PathGuardConfig) *PathGuard           { return policy.NewPathGuard(cfg) }
func NewPathMatcher(root string, patterns ...PathPattern) *PathMatcher {
	return policy.NewPathMatcher(root, patterns...)
}
func ExpandHome(p string) string         { return policy.ExpandHome(p) }
func DefaultClassifier() *Classifier     { return policy.DefaultClassifier() }
func NewClassifier() *Classifier         { return policy.NewClassifier() }
func DefaultSensitivePaths() []string    { return policy.DefaultSensitivePaths() }
func ApprovalScope(argv []string) string { return policy.ApprovalScope(argv) }
func ClassifyCommand(argv []string) (CommandCategory, string) {
	return policy.ClassifyCommand(argv)
}
func IsCatastrophicRM(argv []string) bool               { return policy.IsCatastrophicRM(argv) }
func Inspect(cls *Classifier, script string) Inspection { return policy.Inspect(cls, script) }
func FormatInspection(ins Inspection) string            { return policy.FormatInspection(ins) }
func IsReadOnlyScript(cls *Classifier, script string) bool {
	return policy.IsReadOnlyScript(cls, script)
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
	NetworkAll       = sandbox.NetworkAll
	NetworkLocalhost = sandbox.NetworkLocalhost
	NetworkNone      = sandbox.NetworkNone
)

func ResolveSandbox(name string) (Sandbox, error)   { return sandbox.Resolve(name) }
func ParseNetworkMode(s string) (NetworkMode, bool) { return sandbox.ParseNetworkMode(s) }
func AutoSandbox() Sandbox                          { return sandbox.Auto() }
func Doctor() DoctorReport                          { return sandbox.Doctor() }
func MaybeRunTrampoline()                           { sandbox.MaybeRunTrampoline() }

// --- Output ---

type (
	OutputConfig = output.BudgetConfig
	Snapshot     = output.Snapshot
)

// --- Audit ---

type (
	AuditSink  = audit.Sink
	AuditEvent = audit.Event
	AuditFunc  = audit.FuncSink
)

func OpenAuditFile(path string) (*audit.JSONLSink, error) { return audit.OpenJSONLFile(path) }
func MultiAuditSink(sinks ...AuditSink) AuditSink         { return audit.MultiSink(sinks...) }

// --- Builtin ---

type (
	BuiltinRegistry = builtin.Registry
	BuiltinIO       = builtin.IO
	BuiltinFunc     = builtin.Func
)

func NewBuiltinRegistry() *BuiltinRegistry { return builtin.NewRegistry() }
