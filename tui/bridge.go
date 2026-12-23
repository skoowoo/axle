package tui

import (
	"context"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/session"
)

const deltaFlushInterval = 30 * time.Millisecond

type (
	cursorSyncMsg struct{}

	agentEventMsg struct {
		Event agent.Event
	}

	runDoneMsg struct {
		Result *agent.RunResult
		Err    error
	}

	approvalDecision struct {
		Allowed      bool
		AllowSession bool
	}

	approvalReqMsg struct {
		Call    agent.ToolCall
		Reason  string
		ReplyCh chan approvalDecision
	}

	modelsLoadedMsg struct {
		Models []agent.ModelInfo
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
		Records   []agent.Record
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

func (b *Bridge) Sink() agent.EventSink {
	return agent.EventSinkFunc(func(ev agent.Event) {
		switch ev.Type {
		case agent.EventTextDelta:
			b.bufferDelta(false, ev)
		case agent.EventThoughtDelta:
			b.bufferDelta(true, ev)
		default:
			b.flushDeltas()
			b.Send(agentEventMsg{Event: ev})
		}
	})
}

func (b *Bridge) bufferDelta(thought bool, ev agent.Event) {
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
		p.Send(agentEventMsg{Event: agent.Event{Type: agent.EventThoughtDelta, Delta: thought}})
	}
	if text != "" {
		p.Send(agentEventMsg{Event: agent.Event{Type: agent.EventTextDelta, Delta: text}})
	}
}

func (b *Bridge) Approver() agent.Approver {
	return agent.ApproverFunc(func(ctx context.Context, call agent.ToolCall, reason string) (bool, error) {
		b.mu.Lock()
		if b.allowedSession[call.Name] {
			b.mu.Unlock()
			return true, nil
		}
		p := b.prog
		b.mu.Unlock()
		if p == nil {
			return false, nil
		}

		replyCh := make(chan approvalDecision, 1)
		p.Send(approvalReqMsg{Call: call, Reason: reason, ReplyCh: replyCh})

		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case dec := <-replyCh:
			if dec.AllowSession {
				b.mu.Lock()
				b.allowedSession[call.Name] = true
				b.mu.Unlock()
			}
			return dec.Allowed, nil
		}
	})
}
