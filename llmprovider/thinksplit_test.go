package llmprovider

import "testing"

func collectSplit(enabled bool, chunks ...string) (thought, text string) {
	s := thinkSplitter{enabled: enabled}
	var pieces []thinkPiece
	for _, c := range chunks {
		pieces = append(pieces, s.Push(c)...)
	}
	pieces = append(pieces, s.Flush()...)
	for _, p := range pieces {
		if p.thought {
			thought += p.text
		} else {
			text += p.text
		}
	}
	return thought, text
}

func TestThinkSplitterWrappedAndBareClose(t *testing.T) {
	thought, text := collectSplit(true, "<think>plan</think>Hello")
	if thought != "plan" || text != "Hello" {
		t.Fatalf("wrapped: thought=%q text=%q", thought, text)
	}

	thought, text = collectSplit(true, "plan first</think>Hello")
	if thought != "plan first" || text != "Hello" {
		t.Fatalf("bare close: thought=%q text=%q", thought, text)
	}
}

func TestThinkSplitterAcrossChunks(t *testing.T) {
	thought, text := collectSplit(true, "<thi", "nk>pla", "n</thi", "nk>Hel", "lo")
	if thought != "plan" || text != "Hello" {
		t.Fatalf("chunked: thought=%q text=%q", thought, text)
	}
}

func TestThinkSplitterDisabledPassthrough(t *testing.T) {
	thought, text := collectSplit(false, "<think>plan</think>Hello")
	if thought != "" || text != "<think>plan</think>Hello" {
		t.Fatalf("disabled: thought=%q text=%q", thought, text)
	}
}
