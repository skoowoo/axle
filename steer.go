package axle

import (
	"sync"

	"github.com/skoowoo/axle/runtime"
)

// steerQueue is an atomic, race-free mid-run inbox attached to one active
// Harness run per session. It structurally implements runtime.Inbox.
type steerQueue struct {
	mu        sync.Mutex
	closed    bool
	interrupt []runtime.SteerMessage
	followUp  []runtime.SteerMessage
}

func (q *steerQueue) enqueue(mode runtime.SteerMode, blocks []runtime.ContentBlock) bool {
	if len(blocks) == 0 {
		return false
	}
	cp := append([]runtime.ContentBlock(nil), blocks...)
	sm := runtime.SteerMessage{
		Mode: mode,
		Message: runtime.Message{
			Role:   runtime.RoleUser,
			Blocks: cp,
		},
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	if mode == runtime.SteerFollowUp {
		q.followUp = append(q.followUp, sm)
	} else {
		q.interrupt = append(q.interrupt, sm)
	}
	return true
}

func (q *steerQueue) hasInterrupt() bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.interrupt) > 0
}

func (q *steerQueue) DrainInterrupt() []runtime.SteerMessage {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.interrupt) == 0 {
		return nil
	}
	out := q.interrupt
	q.interrupt = nil
	return out
}

// DrainOrClose atomically pops any queued interrupt/follow-up messages, or marks
// the queue closed if empty so no message can race past the loop exit.
func (q *steerQueue) DrainOrClose() []runtime.SteerMessage {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.interrupt) == 0 && len(q.followUp) == 0 {
		q.closed = true
		return nil
	}
	out := make([]runtime.SteerMessage, 0, len(q.interrupt)+len(q.followUp))
	out = append(out, q.interrupt...)
	out = append(out, q.followUp...)
	q.interrupt = nil
	q.followUp = nil
	return out
}

// Close atomically marks the queue closed and returns any remaining undelivered messages.
func (q *steerQueue) Close() []runtime.SteerMessage {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	if len(q.interrupt) == 0 && len(q.followUp) == 0 {
		return nil
	}
	out := make([]runtime.SteerMessage, 0, len(q.interrupt)+len(q.followUp))
	out = append(out, q.interrupt...)
	out = append(out, q.followUp...)
	q.interrupt = nil
	q.followUp = nil
	return out
}

type activeRunTable struct {
	mu   sync.Mutex
	runs map[string]*steerQueue
}

func (t *activeRunTable) register(sessionID string) *steerQueue {
	sq := &steerQueue{}
	t.mu.Lock()
	if t.runs == nil {
		t.runs = map[string]*steerQueue{}
	}
	t.runs[sessionID] = sq
	t.mu.Unlock()
	return sq
}

func (t *activeRunTable) unregister(sessionID string, sq *steerQueue) {
	sq.Close()
	t.mu.Lock()
	if cur, ok := t.runs[sessionID]; ok && cur == sq {
		delete(t.runs, sessionID)
	}
	t.mu.Unlock()
}

func (t *activeRunTable) get(sessionID string) *steerQueue {
	t.mu.Lock()
	sq := t.runs[sessionID]
	t.mu.Unlock()
	return sq
}
