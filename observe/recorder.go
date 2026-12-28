package observe

import (
	"context"
	"sync"

	"github.com/skoowoo/axle/runtime"
)

// ContextRecorder captures the most recent ModelRequest sent to the LLM so hosts
// (such as TUI /context and /context dump) can inspect or export assembled context on demand.
type ContextRecorder struct {
	mu           sync.Mutex
	hasLast      bool
	lastReq      runtime.ModelRequest
	lastStep     int
	prevHash     string
	sessionSteps map[string]int
	sessionHash  map[string]string
}

// NewContextRecorder returns an empty concurrency-safe ContextRecorder.
func NewContextRecorder() *ContextRecorder {
	return &ContextRecorder{
		sessionSteps: map[string]int{},
		sessionHash:  map[string]string{},
	}
}

// Interceptor returns a runtime.ModelInterceptor that records every outgoing ModelRequest.
func (r *ContextRecorder) Interceptor() runtime.ModelInterceptor {
	return func(next runtime.StreamFunc) runtime.StreamFunc {
		return func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
			if r != nil {
				r.record(req)
			}
			return next(ctx, req)
		}
	}
}

func (r *ContextRecorder) record(req runtime.ModelRequest) {
	hash := prefixHash(req)
	key := req.SessionID
	r.mu.Lock()
	defer r.mu.Unlock()
	step := r.sessionSteps[key] + 1
	r.sessionSteps[key] = step
	r.prevHash = r.sessionHash[key]
	r.sessionHash[key] = hash
	r.lastReq = cloneModelRequest(req)
	r.lastStep = step
	r.hasLast = true
}

// Last returns the most recently recorded ModelRequest along with its step number
// and the previous step's prefix hash for cache-stability comparison.
func (r *ContextRecorder) Last() (req runtime.ModelRequest, step int, prevHash string, ok bool) {
	if r == nil {
		return runtime.ModelRequest{}, 0, "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.hasLast {
		return runtime.ModelRequest{}, 0, "", false
	}
	return cloneModelRequest(r.lastReq), r.lastStep, r.prevHash, true
}

// Reset clears recorded history (for example when starting a new session).
func (r *ContextRecorder) Reset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hasLast = false
	r.lastReq = runtime.ModelRequest{}
	r.lastStep = 0
	r.prevHash = ""
	r.sessionSteps = map[string]int{}
	r.sessionHash = map[string]string{}
}

func cloneModelRequest(req runtime.ModelRequest) runtime.ModelRequest {
	cp := req
	if len(req.Tools) > 0 {
		cp.Tools = append([]runtime.ToolSpec(nil), req.Tools...)
	}
	if len(req.Messages) > 0 {
		cp.Messages = append([]runtime.Message(nil), req.Messages...)
	}
	return cp
}
