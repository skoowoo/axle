package audit

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestJSONLSinkFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "audit.jsonl")
	sink, err := OpenJSONLFile(p)
	if err != nil {
		t.Fatalf("OpenJSONLFile: %v", err)
	}

	code := 0
	sink.Log(Event{SessionID: "s1", RunID: "r1", Kind: KindRunStart, Script: "ls -la"})
	sink.Log(Event{SessionID: "s1", RunID: "r1", Kind: KindExec, Argv: []string{"ls", "-la"}, Action: "allow", ExitCode: &code})
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()

	var events []Event
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var ev Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		events = append(events, ev)
	}
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}
	if events[0].Kind != KindRunStart || events[1].Kind != KindExec {
		t.Fatalf("unexpected event kinds: %+v", events)
	}
	if events[0].Time.IsZero() {
		t.Fatalf("expected timestamp to be populated")
	}
}
