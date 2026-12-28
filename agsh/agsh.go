// Package agsh provides a single-import facade over agsh's subpackages
// (runtime, policy, sandbox, output, audit, builtin) for common Go SDK integrations.
//
// All exported types are Go type aliases, so values are 100% interchangeable with
// the underlying subpackages when deeper customization is needed.
package agsh

import (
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
	EnvConfig         = runtime.EnvConfig
	SandboxConfig     = runtime.SandboxConfig
	EnvironmentInfo   = runtime.EnvironmentInfo
	BackgroundJobInfo = runtime.BackgroundJobInfo
	Result            = runtime.Result
	Approver          = runtime.Approver
	ApproverFunc      = runtime.ApproverFunc
	ApprovalRequest   = runtime.ApprovalRequest
	AllowApprover     = runtime.AllowApprover
	DenyApprover      = runtime.DenyApprover
	PolicyError       = runtime.PolicyError
	RejectionError    = runtime.RejectionError
)

// AsRejectionError extracts a *RejectionError from err when present.
func AsRejectionError(err error) (*RejectionError, bool) { return runtime.AsRejectionError(err) }

// New constructs a configured Shell ready for one-shot or stateful multi-turn execution.
func New(cfg Config) (*Shell, error) { return runtime.New(cfg) }

// --- Policy ---

type (
	PolicyEngine    = policy.Engine
	DefaultEngine   = policy.DefaultEngine
	PolicyConfig    = policy.Config
	Mode            = policy.Mode
	Action          = policy.Action
	CommandCategory = policy.CommandCategory
	Rule            = policy.Rule
	PathRule        = policy.PathRule
	CommandRequest  = policy.CommandRequest
	FileRequest     = policy.FileRequest
	FileOp          = policy.FileOp
	Decision        = policy.Decision
	Explanation     = policy.Explanation
	Classifier      = policy.Classifier
	PathGuard       = policy.PathGuard
	PathGuardConfig = policy.PathGuardConfig
)

const (
	ModeReadOnly  = policy.ModeReadOnly
	ModeAsk       = policy.ModeAsk
	ModeAllowlist = policy.ModeAllowlist
	ModeBypass    = policy.ModeBypass
)

const (
	Allow = policy.Allow
	Ask   = policy.Ask
	Deny  = policy.Deny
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

func NewEngine(cfg PolicyConfig) *DefaultEngine               { return policy.NewEngine(cfg) }
func ParseMode(s string) (Mode, bool)                         { return policy.ParseMode(s) }
func NewPathGuard(cfg PathGuardConfig) *PathGuard             { return policy.NewPathGuard(cfg) }
func DefaultClassifier() *Classifier                          { return policy.DefaultClassifier() }
func NewClassifier() *Classifier                              { return policy.NewClassifier() }
func DefaultSensitivePaths() []string                         { return policy.DefaultSensitivePaths() }
func ApprovalScope(argv []string) string                      { return policy.ApprovalScope(argv) }
func ClassifyCommand(argv []string) (CommandCategory, string) { return policy.ClassifyCommand(argv) }
func IsCatastrophicRM(argv []string) bool                     { return policy.IsCatastrophicRM(argv) }
func Explain(eng PolicyEngine, script, cwd string) Explanation {
	return policy.Explain(eng, script, cwd)
}
func FormatExplanation(exp Explanation) string { return policy.FormatExplanation(exp) }
func IsReadOnlyScript(eng PolicyEngine, script, cwd string) bool {
	return policy.IsReadOnlyScript(eng, script, cwd)
}

// --- Sandbox ---

type (
	Sandbox      = sandbox.Sandbox
	NoopSandbox  = sandbox.Noop
	NetworkMode  = sandbox.NetworkMode
	Capabilities = sandbox.Capabilities
	DoctorReport = sandbox.DoctorReport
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

// --- Builtin ---

type (
	BuiltinRegistry = builtin.Registry
	BuiltinIO       = builtin.IO
	BuiltinFunc     = builtin.Func
)

func NewBuiltinRegistry() *BuiltinRegistry { return builtin.NewRegistry() }
