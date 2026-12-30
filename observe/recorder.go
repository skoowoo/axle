package observe

import (
	"context"
	"io"
	"strings"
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

// ContextRecorder captures the most recent ModelRequest (and its assembled assistant
// response once streamed) so hosts (such as TUI /context-inspect and /context-dump)
// can inspect or export assembled context on demand.
type ContextRecorder struct {
	mu           sync.Mutex
	gen          uint64
	hasLast      bool
	lastReq      runtime.ModelRequest
	lastResp     *runtime.Message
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

// Interceptor returns a runtime.ModelInterceptor that records every outgoing ModelRequest
// and captures the corresponding streamed assistant response.
func (r *ContextRecorder) Interceptor() runtime.ModelInterceptor {
	return func(next runtime.StreamFunc) runtime.StreamFunc {
		return func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
			var gen uint64
			if r != nil {
				gen = r.record(req)
			}
			stream, err := next(ctx, req)
			if err != nil || stream == nil || r == nil {
				return stream, err
			}
			return newCaptureStream(stream, func(msg *runtime.Message) {
				r.setResponse(gen, msg)
			}), nil
		}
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
// its assembled assistant response (nil if not yet completed), step number, and
// previous prefix hash under a single lock acquisition.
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

// LastResponse returns the assembled assistant message produced by the most recently
// recorded ModelRequest, or nil if the call has not produced output yet.
func (r *ContextRecorder) LastResponse() *runtime.Message {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.hasLast || r.lastResp == nil {
		return nil
	}
	return cloneMessage(r.lastResp)
}

// Reset clears recorded history (for example when starting a new session).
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
	r.sessionSteps = map[string]int{}
	r.sessionHash = map[string]string{}
}

// --- Internal Recording & Stream Capture ---

func (r *ContextRecorder) record(req runtime.ModelRequest) uint64 {
	hash := prefixHash(req)
	key := req.SessionID
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gen++
	step := r.sessionSteps[key] + 1
	r.sessionSteps[key] = step
	r.prevHash = r.sessionHash[key]
	r.sessionHash[key] = hash
	r.lastReq = cloneModelRequest(req)
	r.lastResp = nil
	r.lastStep = step
	r.hasLast = true
	return r.gen
}

func (r *ContextRecorder) setResponse(gen uint64, msg *runtime.Message) {
	if r == nil || msg == nil || len(msg.Blocks) == 0 {
		return
	}
	cloned := cloneMessage(msg)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gen != gen {
		return
	}
	r.lastResp = cloned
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

func cloneMessage(m *runtime.Message) *runtime.Message {
	if m == nil {
		return nil
	}
	cp := *m
	if len(m.Blocks) > 0 {
		cp.Blocks = make([]runtime.ContentBlock, len(m.Blocks))
		for i, b := range m.Blocks {
			bc := b
			if b.ToolCall != nil {
				tc := *b.ToolCall
				if len(tc.Input) > 0 {
					tc.Input = append([]byte(nil), tc.Input...)
				}
				bc.ToolCall = &tc
			}
			cp.Blocks[i] = bc
		}
	}
	if m.Usage != nil {
		u := *m.Usage
		cp.Usage = &u
	}
	return &cp
}

type captureStream struct {
	inner    runtime.ModelStream
	onFinish func(*runtime.Message)
	once     sync.Once

	mu         sync.Mutex
	thoughtBuf strings.Builder
	thoughtSig string
	textBuf    strings.Builder
	toolCalls  []runtime.ToolCall
	usage      *runtime.Usage
}

func newCaptureStream(inner runtime.ModelStream, onFinish func(*runtime.Message)) *captureStream {
	return &captureStream{
		inner:    inner,
		onFinish: onFinish,
	}
}

func (s *captureStream) Next() (runtime.ModelEvent, error) {
	ev, err := s.inner.Next()
	if err != nil {
		if err == io.EOF {
			s.finish()
		}
		return ev, err
	}

	s.mu.Lock()
	switch ev.Type {
	case runtime.ModelEventThoughtDelta:
		s.thoughtBuf.WriteString(ev.Delta)
		if ev.Signature != "" {
			s.thoughtSig = ev.Signature
		}
	case runtime.ModelEventTextDelta:
		s.textBuf.WriteString(ev.Delta)
	case runtime.ModelEventToolCall:
		if ev.ToolCall != nil {
			tc := *ev.ToolCall
			if len(tc.Input) > 0 {
				tc.Input = append([]byte(nil), tc.Input...)
			}
			s.toolCalls = append(s.toolCalls, tc)
		}
	case runtime.ModelEventUsage:
		if ev.Usage != nil {
			u := *ev.Usage
			s.usage = &u
		}
	}
	s.mu.Unlock()
	return ev, nil
}

func (s *captureStream) Close() error {
	s.finish()
	return s.inner.Close()
}

func (s *captureStream) finish() {
	s.once.Do(func() {
		if s.onFinish == nil {
			return
		}
		msg := s.buildMessage()
		if msg != nil {
			s.onFinish(msg)
		}
	})
}

func (s *captureStream) buildMessage() *runtime.Message {
	s.mu.Lock()
	defer s.mu.Unlock()

	var blocks []runtime.ContentBlock
	if s.thoughtBuf.Len() > 0 {
		blocks = append(blocks, runtime.ContentBlock{
			Type:      runtime.BlockThought,
			Thought:   s.thoughtBuf.String(),
			Signature: s.thoughtSig,
		})
	}
	if s.textBuf.Len() > 0 {
		blocks = append(blocks, runtime.TextBlock(s.textBuf.String()))
	}
	for i := range s.toolCalls {
		tc := s.toolCalls[i]
		blocks = append(blocks, runtime.ContentBlock{
			Type:     runtime.BlockToolCall,
			ToolCall: &tc,
		})
	}
	if len(blocks) == 0 {
		return nil
	}
	msg := &runtime.Message{
		Role:   runtime.RoleAssistant,
		Blocks: blocks,
	}
	if s.usage != nil {
		u := *s.usage
		msg.Usage = &u
	}
	return msg
}
