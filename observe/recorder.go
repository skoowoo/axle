package observe

import (
	"context"
	"maps"
	"sync"

	"github.com/skoowoo/axle/runtime"
)

// ContextSnapshot is an atomic point-in-time capture of the latest outgoing
// ModelRequest paired with its assembled assistant response (when completed).
type ContextSnapshot struct {
	Request        runtime.ModelRequest
	Response       *runtime.Message
	Step           int
	PrevPrefixHash string
}

const maxTrackedSessions = 256

type sessionTracker struct {
	steps map[string]int
	hash  map[string]string
	order []string
}

func (t *sessionTracker) next(sessionID, curHash string) (step int, prevHash string) {
	if t.steps == nil {
		t.steps = map[string]int{}
		t.hash = map[string]string{}
	}
	if _, exists := t.steps[sessionID]; !exists {
		if len(t.order) >= maxTrackedSessions {
			evict := t.order[0]
			t.order = t.order[1:]
			delete(t.steps, evict)
			delete(t.hash, evict)
		}
		t.order = append(t.order, sessionID)
	}
	step = t.steps[sessionID] + 1
	t.steps[sessionID] = step
	prevHash = t.hash[sessionID]
	t.hash[sessionID] = curHash
	return step, prevHash
}

func (t *sessionTracker) reset() {
	t.steps = map[string]int{}
	t.hash = map[string]string{}
	t.order = nil
}

// ContextRecorder captures the most recent ModelRequest (and its assistant
// response) via a thin runtime.ModelMiddleware—no stream re-assembly needed.
type ContextRecorder struct {
	mu       sync.Mutex
	gen      uint64
	hasLast  bool
	lastReq  runtime.ModelRequest
	lastResp *runtime.Message
	lastStep int
	prevHash string
	tracker  sessionTracker
}

// NewContextRecorder returns an empty concurrency-safe ContextRecorder.
func NewContextRecorder() *ContextRecorder {
	return &ContextRecorder{}
}

// Middleware returns a runtime.ModelMiddleware that records every outgoing
// ModelRequest and its completed assistant Message.
func (r *ContextRecorder) Middleware() runtime.ModelMiddleware {
	return func(next runtime.Model) runtime.Model {
		return runtime.ModelFunc(func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelResponse, error) {
			var gen uint64
			if r != nil {
				gen = r.record(req)
			}
			resp, err := next.Generate(ctx, req)
			if err == nil && r != nil && len(resp.Message.Blocks) > 0 {
				msg := resp.Message
				r.setResponse(gen, &msg)
			}
			return resp, err
		})
	}
}

// Last returns the most recently recorded ModelRequest along with its step number
// and the previous step's prefix hash for cache-stability comparison.
func (r *ContextRecorder) Last() (req runtime.ModelRequest, step int, prevHash string, ok bool) {
	snap, ok := r.LastSnapshot()
	if !ok {
		return runtime.ModelRequest{}, 0, "", false
	}
	return snap.Request, snap.Step, snap.PrevPrefixHash, true
}

// LastSnapshot returns an atomic snapshot of the most recently recorded request,
// its assistant response (nil if not yet completed), step number, and previous
// prefix hash under a single lock acquisition.
func (r *ContextRecorder) LastSnapshot() (ContextSnapshot, bool) {
	if r == nil {
		return ContextSnapshot{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.hasLast {
		return ContextSnapshot{}, false
	}
	return ContextSnapshot{
		Request:        cloneModelRequest(r.lastReq),
		Response:       cloneMessage(r.lastResp),
		Step:           r.lastStep,
		PrevPrefixHash: r.prevHash,
	}, true
}

// LastResponse returns the assistant message produced by the most recently
// recorded ModelRequest, or nil if unavailable.
func (r *ContextRecorder) LastResponse() *runtime.Message {
	snap, ok := r.LastSnapshot()
	if !ok {
		return nil
	}
	return snap.Response
}

// Reset clears all captured snapshots and per-session step/hash tracking.
func (r *ContextRecorder) Reset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gen++
	r.hasLast = false
	r.lastReq = runtime.ModelRequest{}
	r.lastResp = nil
	r.lastStep = 0
	r.prevHash = ""
	r.tracker.reset()
}

func (r *ContextRecorder) record(req runtime.ModelRequest) uint64 {
	curHash := prefixHash(req)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gen++
	gen := r.gen
	step, prev := r.tracker.next(req.SessionID, curHash)

	r.lastReq = cloneModelRequest(req)
	r.lastResp = nil
	r.lastStep = step
	r.prevHash = prev
	r.hasLast = true
	return gen
}

func (r *ContextRecorder) setResponse(gen uint64, msg *runtime.Message) {
	if r == nil || msg == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gen != gen {
		return
	}
	r.lastResp = cloneMessage(msg)
}

func cloneModelRequest(req runtime.ModelRequest) runtime.ModelRequest {
	cp := req
	if len(req.Tools) > 0 {
		cp.Tools = make([]runtime.ToolSpec, len(req.Tools))
		for i, ts := range req.Tools {
			cp.Tools[i] = cloneToolSpec(ts)
		}
	}
	if len(req.Messages) > 0 {
		cp.Messages = make([]runtime.Message, len(req.Messages))
		for i, m := range req.Messages {
			cp.Messages[i] = *cloneMessage(&m)
		}
	}
	if req.ResponseFormat != nil {
		rf := *req.ResponseFormat
		if len(rf.Schema) > 0 {
			rf.Schema = append([]byte(nil), rf.Schema...)
		}
		cp.ResponseFormat = &rf
	}
	cp.Meta = cloneAnyMap(req.Meta)
	return cp
}

func cloneMessage(msg *runtime.Message) *runtime.Message {
	if msg == nil {
		return nil
	}
	cp := *msg
	if msg.Usage != nil {
		u := *msg.Usage
		cp.Usage = &u
	}
	cp.Meta = cloneAnyMap(msg.Meta)
	if len(msg.Blocks) > 0 {
		cp.Blocks = make([]runtime.ContentBlock, len(msg.Blocks))
		for i, b := range msg.Blocks {
			cp.Blocks[i] = cloneContentBlock(b)
		}
	}
	return &cp
}

func cloneContentBlock(b runtime.ContentBlock) runtime.ContentBlock {
	if b.ToolCall != nil {
		tc := *b.ToolCall
		if len(tc.Input) > 0 {
			tc.Input = append([]byte(nil), tc.Input...)
		}
		if len(tc.Resources) > 0 {
			tc.Resources = append([]runtime.ResourceAccess(nil), tc.Resources...)
		}
		if tc.Approval != nil {
			ap := *tc.Approval
			if len(ap.Scopes) > 0 {
				ap.Scopes = append([]runtime.ApprovalScope(nil), ap.Scopes...)
			}
			if len(ap.BatchItems) > 0 {
				ap.BatchItems = append([]string(nil), ap.BatchItems...)
			}
			tc.Approval = &ap
		}
		tc.Meta = cloneAnyMap(tc.Meta)
		b.ToolCall = &tc
	}
	if b.ToolResult != nil {
		tr := *b.ToolResult
		if len(tr.Blocks) > 0 {
			tr.Blocks = make([]runtime.ContentBlock, len(tr.Blocks))
			for i, sb := range b.ToolResult.Blocks {
				tr.Blocks[i] = cloneContentBlock(sb)
			}
		}
		if len(tr.Locations) > 0 {
			tr.Locations = append([]runtime.Location(nil), tr.Locations...)
		}
		if tr.Usage != nil {
			u := *tr.Usage
			tr.Usage = &u
		}
		tr.Meta = cloneAnyMap(tr.Meta)
		b.ToolResult = &tr
	}
	return b
}

func cloneToolSpec(ts runtime.ToolSpec) runtime.ToolSpec {
	if len(ts.InputSchema) > 0 {
		ts.InputSchema = append([]byte(nil), ts.InputSchema...)
	}
	ts.Meta = cloneAnyMap(ts.Meta)
	return ts
}

func cloneAnyMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	maps.Copy(dst, src)
	return dst
}
