package audit_test

import (
	"sync/atomic"
	"testing"

	"github.com/skoowoo/axle/agsh/audit"
)

func TestMultiSinkFansOutEvents(t *testing.T) {
	var a, b atomic.Int32
	sink := audit.MultiSink(
		nil,
		audit.NopSink{},
		audit.FuncSink(func(audit.Event) { a.Add(1) }),
		audit.FuncSink(func(audit.Event) { b.Add(1) }),
	)
	sink.Log(audit.Event{Kind: audit.KindExec})
	sink.Log(audit.Event{Kind: audit.KindRunEnd})
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if a.Load() != 2 || b.Load() != 2 {
		t.Fatalf("expected both sinks to receive 2 events, got a=%d b=%d", a.Load(), b.Load())
	}
}
