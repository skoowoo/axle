package tui

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	sessionstore "github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/tool/builtin"
)

const deltaFlushInterval = 30 * time.Millisecond

type (
	cursorSyncMsg struct{}

	agentEventMsg struct {
		Event runtime.Event
	}

	runDoneMsg struct {
		Result *runtime.RunResult
		Err    error
	}

	approvalDecision struct {
		Allowed      bool
		AllowSession bool
		AllowAlways  bool
		RejectReason string
	}

	approvalReqMsg struct {
		Call       runtime.ToolCall
		Reason     string
		ScopeKey   string
		ScopeLabel string
		Dangerous  bool
		SubItems   []string
		CanPersist bool
		ReplyCh    chan approvalDecision
	}

	questionReqMsg struct {
		Req     builtin.QuestionRequest
		ReplyCh chan builtin.QuestionAnswer
	}

	noticeMsg struct {
		Warning bool
		Text    string
	}

	modelsLoadedMsg struct {
		Models []runtime.ModelInfo
		Err    error
		Open   bool
	}

	sessionsLoadedMsg struct {
		Sessions []sessionstore.SessionInfo
		Err      error
		Open     bool
	}

	historyLoadedMsg struct {
		SessionID string
		Records   []runtime.Record
		Err       error
		Announce  string
	}

	compactDoneMsg struct {
		Summary string
		Err     error
	}
)

// PermissionHooks decouples the TUI from the underlying permission/sandbox implementation.
// Hosts supply callbacks for live session grants and persistent rule writes.
type PermissionHooks struct {
	ConfigPath   string
	AllowSession func(scopeKey string)
	AllowAlways  func(scopeKey string) error
}

// Bridge connects synchronous Agent callbacks (EventSink / Approver / QuestionPrompter)
// to Bubble Tea messages.
type Bridge struct {
	mu             sync.Mutex
	prog           *tea.Program
	permission     PermissionHooks
	allowedSession map[string]bool // session-level cache & display tracking
	savedAlways    map[string]bool
	textBuf        string
	thoughtBuf     string
	flushTimer     *time.Timer
}

func NewBridge() *Bridge {
	return &Bridge{
		allowedSession: map[string]bool{},
		savedAlways:    map[string]bool{},
	}
}

// BindPermission connects host-supplied permission hooks so TUI [a] (session) and [p] (always)
// approvals update the live permission engine without coupling tui to a concrete backend.
func (b *Bridge) BindPermission(hooks PermissionHooks) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.permission = hooks
}

// PermissionSummary returns the active rules file path and rules granted during this session.
func (b *Bridge) PermissionSummary() (configPath string, saved, session []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	configPath = b.permission.ConfigPath
	for k := range b.savedAlways {
		saved = append(saved, k)
	}
	for k := range b.allowedSession {
		if !b.savedAlways[k] {
			session = append(session, k)
		}
	}
	sort.Strings(saved)
	sort.Strings(session)
	return configPath, saved, session
}

func (b *Bridge) Attach(p *tea.Program) {
	b.mu.Lock()
	b.prog = p
	b.mu.Unlock()
}

func (b *Bridge) Send(msg tea.Msg) {
	b.mu.Lock()
	p := b.prog
	b.mu.Unlock()
	if p != nil {
		p.Send(msg)
	}
}

func (b *Bridge) Sink() runtime.EventSink {
	return runtime.EventSinkFunc(func(ev runtime.Event) {
		switch ev.Type {
		case runtime.EventTextDelta:
			b.bufferDelta(false, ev)
		case runtime.EventThoughtDelta:
			b.bufferDelta(true, ev)
		default:
			b.flushDeltas()
			b.Send(agentEventMsg{Event: ev})
		}
	})
}

func (b *Bridge) bufferDelta(thought bool, ev runtime.Event) {
	b.mu.Lock()
	if thought {
		b.thoughtBuf += ev.Delta
	} else {
		b.textBuf += ev.Delta
	}
	if b.flushTimer == nil {
		b.flushTimer = time.AfterFunc(deltaFlushInterval, b.flushDeltas)
	}
	b.mu.Unlock()
}

func (b *Bridge) flushDeltas() {
	b.mu.Lock()
	if b.flushTimer != nil {
		b.flushTimer.Stop()
		b.flushTimer = nil
	}
	thought := b.thoughtBuf
	text := b.textBuf
	b.thoughtBuf = ""
	b.textBuf = ""
	p := b.prog
	b.mu.Unlock()
	if p == nil {
		return
	}
	if thought != "" {
		p.Send(agentEventMsg{Event: runtime.Event{Type: runtime.EventThoughtDelta, Delta: thought}})
	}
	if text != "" {
		p.Send(agentEventMsg{Event: runtime.Event{Type: runtime.EventTextDelta, Delta: text}})
	}
}

// resolveApprovalMeta extracts dangerousness and approval scopes once, outside any lock.
// When call carries typed Approval metadata (from permission.NewShellHooks), it trusts
// those pre-computed policy fields directly instead of re-parsing the formatted command.
func resolveApprovalMeta(call runtime.ToolCall) (dangerous bool, scopeKey, scopeLabel string, allKeys []string, subItems []string) {
	if call.Approval != nil {
		subItems = append([]string(nil), call.Approval.BatchItems...)
		dangerous = call.Approval.Dangerous || call.Destructive
		if !dangerous && len(call.Approval.Scopes) > 0 {
			allKeys = make([]string, len(call.Approval.Scopes))
			for i, sc := range call.Approval.Scopes {
				allKeys[i] = sc.Key
			}
			if len(call.Approval.Scopes) == 1 {
				scopeKey = call.Approval.Scopes[0].Key
				scopeLabel = call.Approval.Scopes[0].Label
			}
		}
		return dangerous, scopeKey, scopeLabel, allKeys, subItems
	}

	if permission.IsDangerousToolCall(call) {
		return true, "", "", nil, nil
	}
	if call.Name == "bash" {
		if scopes, ok := permission.BashApprovalScopesFromInput(call.Input); ok {
			allKeys = make([]string, len(scopes))
			for i, sc := range scopes {
				allKeys[i] = sc.Key
			}
			if len(scopes) == 1 {
				scopeKey, scopeLabel = scopes[0].Key, scopes[0].Label
			}
		}
		return false, scopeKey, scopeLabel, allKeys, nil
	}
	if call.Name != "" {
		return false, call.Name, call.Name, []string{call.Name}, nil
	}
	return false, "", "", nil, nil
}

func (b *Bridge) Approver() runtime.Approver {
	return runtime.ApproverFunc(func(ctx context.Context, call runtime.ToolCall, reason string) (bool, error) {
		// Compute policy/scope metadata before acquiring b.mu so streaming deltas never contend with parsing.
		dangerous, scopeKey, scopeLabel, allKeys, subItems := resolveApprovalMeta(call)
		hasScope := scopeKey != "" && scopeLabel != ""

		b.mu.Lock()
		if !dangerous {
			if hasScope && b.allowedSession[scopeKey] {
				b.mu.Unlock()
				return true, nil
			}
			if len(allKeys) > 1 {
				allAllowed := true
				for _, k := range allKeys {
					if !b.allowedSession[k] {
						allAllowed = false
						break
					}
				}
				if allAllowed {
					b.mu.Unlock()
					return true, nil
				}
			}
		}
		p := b.prog
		canPersist := b.permission.AllowAlways != nil && strings.HasPrefix(scopeKey, "bash:")
		b.mu.Unlock()
		if p == nil {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			return false, nil
		}

		b.flushDeltas()
		replyCh := make(chan approvalDecision, 1)
		p.Send(approvalReqMsg{
			Call:       call,
			Reason:     reason,
			ScopeKey:   scopeKey,
			ScopeLabel: scopeLabel,
			Dangerous:  dangerous,
			SubItems:   subItems,
			CanPersist: canPersist && hasScope && !dangerous,
			ReplyCh:    replyCh,
		})

		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case dec := <-replyCh:
			if dec.Allowed && hasScope && (dec.AllowAlways || dec.AllowSession) {
				b.mu.Lock()
				b.allowedSession[scopeKey] = true
				allowSessionFn := b.permission.AllowSession
				saveFn := b.permission.AllowAlways
				b.mu.Unlock()

				if allowSessionFn != nil {
					allowSessionFn(scopeKey)
				}

				if dec.AllowAlways && saveFn != nil {
					if err := saveFn(scopeKey); err != nil {
						b.Send(noticeMsg{
							Warning: true,
							Text:    "· allowed for session, but failed to update permissions.json: " + err.Error(),
						})
					} else {
						b.mu.Lock()
						b.savedAlways[scopeKey] = true
						b.mu.Unlock()
					}
				}
			}
			if !dec.Allowed && strings.TrimSpace(dec.RejectReason) != "" {
				return false, &runtime.UserRejectionError{Reason: dec.RejectReason}
			}
			return dec.Allowed, nil
		}
	})
}

// Prompter returns a builtin.QuestionPrompter that renders interactive ask_user cards in the TUI.
func (b *Bridge) Prompter() builtin.QuestionPrompter {
	return builtin.QuestionPrompterFunc(func(ctx context.Context, req builtin.QuestionRequest) (builtin.QuestionAnswer, error) {
		b.mu.Lock()
		p := b.prog
		b.mu.Unlock()
		if p == nil {
			if err := ctx.Err(); err != nil {
				return builtin.QuestionAnswer{Cancelled: true}, err
			}
			return builtin.QuestionAnswer{Cancelled: true}, nil
		}

		b.flushDeltas()
		replyCh := make(chan builtin.QuestionAnswer, 1)
		p.Send(questionReqMsg{
			Req:     req,
			ReplyCh: replyCh,
		})

		select {
		case <-ctx.Done():
			return builtin.QuestionAnswer{Cancelled: true}, ctx.Err()
		case ans := <-replyCh:
			return ans, nil
		}
	})
}
