package tui

import (
	"context"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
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
	}

	approvalReqMsg struct {
		Call       runtime.ToolCall
		Reason     string
		ScopeKey   string
		ScopeLabel string
		ReplyCh    chan approvalDecision
	}

	modelsLoadedMsg struct {
		Models []runtime.ModelInfo
		Err    error
		Open   bool
	}

	sessionsLoadedMsg struct {
		Sessions []session.SessionSummary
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

// Bridge connects synchronous Agent callbacks (EventSink / Approver) to Bubble Tea messages.
type Bridge struct {
	mu             sync.Mutex
	prog           *tea.Program
	allowedSession map[string]bool
	textBuf        string
	thoughtBuf     string
	flushTimer     *time.Timer
}

func NewBridge() *Bridge {
	return &Bridge{allowedSession: map[string]bool{}}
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

func approvalScope(call runtime.ToolCall) (key, label string, ok bool) {
	if call.Name == "bash" {
		return permission.BashApprovalScopeFromInput(call.Input)
	}
	if call.Name == "" {
		return "", "", false
	}
	return call.Name, call.Name, true
}

func (b *Bridge) Approver() runtime.Approver {
	return runtime.ApproverFunc(func(ctx context.Context, call runtime.ToolCall, reason string) (bool, error) {
		scopeKey, scopeLabel, hasScope := approvalScope(call)

		b.mu.Lock()
		if hasScope && b.allowedSession[scopeKey] {
			b.mu.Unlock()
			return true, nil
		}
		p := b.prog
		b.mu.Unlock()
		if p == nil {
			return false, nil
		}

		replyCh := make(chan approvalDecision, 1)
		p.Send(approvalReqMsg{
			Call:       call,
			Reason:     reason,
			ScopeKey:   scopeKey,
			ScopeLabel: scopeLabel,
			ReplyCh:    replyCh,
		})

		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case dec := <-replyCh:
			if dec.AllowSession && hasScope {
				b.mu.Lock()
				b.allowedSession[scopeKey] = true
				b.mu.Unlock()
			}
			return dec.Allowed, nil
		}
	})
}
