package tui

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/tool"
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
		Req     tool.QuestionRequest
		ReplyCh chan tool.QuestionAnswer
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
		Sessions []session.Summary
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

// PolicyHooks decouples the TUI from the underlying permission/sandbox implementation.
// Hosts supply callbacks for live session grants, persistent rule writes, and read-only classification.
type PolicyHooks struct {
	ConfigPath     string
	AllowSession   func(scopeKey string)
	AllowAlways    func(scopeKey string) error
	IsReadOnlyTool func(name string, raw json.RawMessage) bool
}

// Bridge connects synchronous Agent callbacks (EventSink / Approver / QuestionPrompter)
// to Bubble Tea messages.
type Bridge struct {
	mu             sync.Mutex
	prog           *tea.Program
	policy         PolicyHooks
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

// BindPolicy connects host-supplied policy hooks so TUI [a] (session) and [p] (always)
// approvals update the live policy engine without coupling tui to a concrete backend.
func (b *Bridge) BindPolicy(hooks PolicyHooks) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.policy = hooks
}

// IsReadOnlyTool reports whether a tool call should be grouped as read-only exploration.
func (b *Bridge) IsReadOnlyTool(name string, raw json.RawMessage) bool {
	if b != nil {
		b.mu.Lock()
		fn := b.policy.IsReadOnlyTool
		b.mu.Unlock()
		if fn != nil {
			return fn(name, raw)
		}
	}
	return permission.IsReadOnlyToolCall(name, raw)
}

// PermissionSummary returns the active policy config path and rules granted during this session.
func (b *Bridge) PermissionSummary() (configPath string, saved, session []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	configPath = b.policy.ConfigPath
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

func extractStringSliceMeta(meta map[string]any, key string) []string {
	if meta == nil {
		return nil
	}
	switch v := meta[key].(type) {
	case []string:
		return append([]string(nil), v...)
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// resolveApprovalMeta extracts dangerousness and approval scopes once, outside any lock.
// When call carries structured metadata from agsh (agsh_structured=true), it trusts those
// pre-computed policy fields directly instead of re-parsing the formatted display command.
func resolveApprovalMeta(call runtime.ToolCall, reason string) (dangerous bool, scopeKey, scopeLabel string, allKeys []string, subItems []string) {
	subItems = extractStringSliceMeta(call.Meta, "batch_items")

	if call.Meta != nil {
		if structured, ok := call.Meta["agsh_structured"].(bool); ok && structured {
			dangerous, _ = call.Meta["dangerous"].(bool)
			if !dangerous {
				scopeKey, _ = call.Meta["scope_key"].(string)
				scopeLabel, _ = call.Meta["scope_label"].(string)
				allKeys = extractStringSliceMeta(call.Meta, "scope_keys")
			}
			return dangerous, scopeKey, scopeLabel, allKeys, subItems
		}
	}

	dangerous = permission.IsDangerousToolCall(call) || strings.Contains(strings.ToLower(reason), "destructive")
	if dangerous {
		return true, "", "", nil, subItems
	}
	if call.Name == "bash" {
		keys, labels, ok := permission.BashApprovalScopesFromInput(call.Input)
		if ok {
			allKeys = keys
			if len(keys) == 1 {
				scopeKey, scopeLabel = keys[0], labels[0]
			}
		}
		return false, scopeKey, scopeLabel, allKeys, subItems
	}
	if call.Name != "" {
		return false, call.Name, call.Name, []string{call.Name}, subItems
	}
	return false, "", "", nil, subItems
}

func (b *Bridge) Approver() runtime.Approver {
	return runtime.ApproverFunc(func(ctx context.Context, call runtime.ToolCall, reason string) (bool, error) {
		// Compute policy/scope metadata before acquiring b.mu so streaming deltas never contend with parsing.
		dangerous, scopeKey, scopeLabel, allKeys, subItems := resolveApprovalMeta(call, reason)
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
		canPersist := b.policy.AllowAlways != nil && (strings.HasPrefix(scopeKey, "bash:") || scopeKey == "edit" || scopeKey == "write")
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
				allowSessionFn := b.policy.AllowSession
				saveFn := b.policy.AllowAlways
				b.mu.Unlock()

				if allowSessionFn != nil {
					allowSessionFn(scopeKey)
				}

				if dec.AllowAlways && saveFn != nil {
					if err := saveFn(scopeKey); err != nil {
						b.Send(noticeMsg{
							Warning: true,
							Text:    "· allowed for session, but failed to update agsh.json: " + err.Error(),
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

// Prompter returns a tool.QuestionPrompter that renders interactive ask_user cards in the TUI.
func (b *Bridge) Prompter() tool.QuestionPrompter {
	return tool.QuestionPrompterFunc(func(ctx context.Context, req tool.QuestionRequest) (tool.QuestionAnswer, error) {
		b.mu.Lock()
		p := b.prog
		b.mu.Unlock()
		if p == nil {
			if err := ctx.Err(); err != nil {
				return tool.QuestionAnswer{Cancelled: true}, err
			}
			return tool.QuestionAnswer{Cancelled: true}, nil
		}

		b.flushDeltas()
		replyCh := make(chan tool.QuestionAnswer, 1)
		p.Send(questionReqMsg{
			Req:     req,
			ReplyCh: replyCh,
		})

		select {
		case <-ctx.Done():
			return tool.QuestionAnswer{Cancelled: true}, ctx.Err()
		case ans := <-replyCh:
			return ans, nil
		}
	})
}
