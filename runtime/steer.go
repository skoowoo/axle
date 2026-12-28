package runtime

import "sync"

// SteerMode controls when a mid-run message is injected into an active session.
type SteerMode string

const (
	// SteerInterrupt injects the message at the next tool boundary (skipping any
	// unstarted tools in the current batch) so the model redirects immediately.
	SteerInterrupt SteerMode = "interrupt"
	// SteerFollowUp waits for the current assistant turn to finish before injecting
	// the message and continuing the loop.
	SteerFollowUp SteerMode = "follow_up"
)

type steerMessage struct {
	Mode   SteerMode
	Blocks []ContentBlock
}

// steerQueue is an atomic, race-free queue attached to one active Run per session.
// Once drainOrClose finds the queue empty and closes it, subsequent enqueue calls
// return false so callers never receive true for a message that won't be processed.
type steerQueue struct {
	mu        sync.Mutex
	closed    bool
	interrupt []steerMessage
	followUp  []steerMessage
}

func (q *steerQueue) enqueue(mode SteerMode, blocks []ContentBlock) bool {
	if len(blocks) == 0 {
		return false
	}
	cp := append([]ContentBlock(nil), blocks...)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	if mode == SteerFollowUp {
		q.followUp = append(q.followUp, steerMessage{Mode: SteerFollowUp, Blocks: cp})
	} else {
		q.interrupt = append(q.interrupt, steerMessage{Mode: SteerInterrupt, Blocks: cp})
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

func (q *steerQueue) drainInterrupt() []steerMessage {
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

// drainOrClose atomically pops any queued interrupt/follow-up messages, or marks the
// queue closed if empty so no message can race past the loop exit.
func (q *steerQueue) drainOrClose() []steerMessage {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.interrupt) == 0 && len(q.followUp) == 0 {
		q.closed = true
		return nil
	}
	out := make([]steerMessage, 0, len(q.interrupt)+len(q.followUp))
	out = append(out, q.interrupt...)
	out = append(out, q.followUp...)
	q.interrupt = nil
	q.followUp = nil
	return out
}

func (q *steerQueue) close() {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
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
	sq.close()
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

func (a *Agent) registerActiveRun(sessionID string) *steerQueue {
	return a.active.register(sessionID)
}

func (a *Agent) unregisterActiveRun(sessionID string, sq *steerQueue) {
	a.active.unregister(sessionID, sq)
}

// Steer injects an immediate steering message (SteerInterrupt) into a currently
// running session. Returns true if the session was active and accepted the message;
// returns false if no run is active (caller can start a new Run instead).
func (a *Agent) Steer(sessionID string, blocks ...ContentBlock) bool {
	return a.steerWithMode(sessionID, SteerInterrupt, blocks...)
}

// FollowUp queues a follow-up message (SteerFollowUp) to be processed immediately
// after the active assistant turn finishes. Returns false if no run is active.
func (a *Agent) FollowUp(sessionID string, blocks ...ContentBlock) bool {
	return a.steerWithMode(sessionID, SteerFollowUp, blocks...)
}

func (a *Agent) steerWithMode(sessionID string, mode SteerMode, blocks ...ContentBlock) bool {
	if sessionID == "" || len(blocks) == 0 {
		return false
	}
	sq := a.active.get(sessionID)
	if sq == nil {
		return false
	}
	return sq.enqueue(mode, blocks)
}

// IsRunning reports whether sessionID currently has an active Run accepting steering.
func (a *Agent) IsRunning(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	sq := a.active.get(sessionID)
	if sq == nil {
		return false
	}
	sq.mu.Lock()
	active := !sq.closed
	sq.mu.Unlock()
	return active
}
