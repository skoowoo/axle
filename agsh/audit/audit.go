// Package audit provides low-overhead structured JSONL audit logging for agsh.
package audit

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Kind identifies the type of runtime event recorded in the audit stream.
type Kind string

const (
	KindRunStart  Kind = "run_start"
	KindRunEnd    Kind = "run_end"
	KindExec      Kind = "exec"
	KindFileOpen  Kind = "file_open"
	KindFileStat  Kind = "file_stat"
	KindDirChange Kind = "dir_change"
	KindApproval  Kind = "approval"
)

// Event is a single structured audit record.
type Event struct {
	Time       time.Time `json:"ts"`
	SessionID  string    `json:"session_id,omitempty"`
	RunID      string    `json:"run_id,omitempty"`
	Kind       Kind      `json:"kind"`
	Cwd        string    `json:"cwd,omitempty"`
	Script     string    `json:"script,omitempty"`
	Argv       []string  `json:"argv,omitempty"`
	Path       string    `json:"path,omitempty"`
	Op         string    `json:"op,omitempty"`
	Action     string    `json:"action,omitempty"`
	Category   string    `json:"category,omitempty"`
	Rule       string    `json:"rule,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	ExitCode   *int      `json:"exit_code,omitempty"`
	DurationMs int64     `json:"duration_ms,omitempty"`
	Truncated  bool      `json:"truncated,omitempty"`
	Artifact   string    `json:"artifact,omitempty"`
	Sandbox    string    `json:"sandbox,omitempty"`
}

// Sink receives structured audit events. Implementations must be safe for
// concurrent use.
type Sink interface {
	Log(Event)
	Close() error
}

// NopSink discards all events with zero allocations.
type NopSink struct{}

func (NopSink) Log(Event)    {}
func (NopSink) Close() error { return nil }

// FuncSink wraps a callback as a Sink (useful in tests and embedded hosts).
type FuncSink func(Event)

func (f FuncSink) Log(e Event) {
	if f != nil {
		f(e)
	}
}
func (FuncSink) Close() error { return nil }

// MultiSink fans out audit events to multiple Sinks and closes all of them.
func MultiSink(sinks ...Sink) Sink {
	var list []Sink
	for _, s := range sinks {
		if s == nil {
			continue
		}
		if _, ok := s.(NopSink); ok {
			continue
		}
		list = append(list, s)
	}
	switch len(list) {
	case 0:
		return NopSink{}
	case 1:
		return list[0]
	default:
		return &multiSink{sinks: list}
	}
}

type multiSink struct {
	sinks []Sink
}

func (m *multiSink) Log(e Event) {
	for _, s := range m.sinks {
		s.Log(e)
	}
}

func (m *multiSink) Close() error {
	var errs []error
	for _, s := range m.sinks {
		if err := s.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// JSONLSink writes newline-delimited JSON events to an io.Writer or file.
type JSONLSink struct {
	mu     sync.Mutex
	bw     *bufio.Writer
	closer io.Closer
	enc    *json.Encoder
}

// NewJSONLSink creates a JSONLSink writing to w.
func NewJSONLSink(w io.Writer) *JSONLSink {
	bw := bufio.NewWriterSize(w, 16*1024)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	return &JSONLSink{bw: bw, enc: enc}
}

// OpenJSONLFile opens (or creates/appends) a JSONL audit log file.
func OpenJSONLFile(path string) (*JSONLSink, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	s := NewJSONLSink(f)
	s.closer = f
	return s, nil
}

// Log encodes and writes e as a single JSON line.
func (s *JSONLSink) Log(e Event) {
	if s == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	s.mu.Lock()
	_ = s.enc.Encode(e)
	_ = s.bw.Flush()
	s.mu.Unlock()
}

// Close flushes buffered records and closes the underlying file if owned.
func (s *JSONLSink) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.bw.Flush()
	if s.closer != nil {
		if cerr := s.closer.Close(); err == nil {
			err = cerr
		}
		s.closer = nil
	}
	return err
}
