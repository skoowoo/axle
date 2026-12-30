package dispatch

import (
	"fmt"

	"github.com/skoowoo/axle/runtime"
)

// defaultMaxToolOutputChars leaves headroom above agsh's default 32 KiB output budget
// so agsh-truncated outputs (32 KiB + omission marker + optional [cwd: ...] trailer)
// are not double-truncated by dispatch's fallback truncator.
const defaultMaxToolOutputChars = 36 * 1024

// OutputTruncator caps oversized tool outputs before they enter session history
// and the model's context window.
type OutputTruncator interface {
	Truncate(toolName, output string) string
}

// OutputTruncatorFunc adapts a function to OutputTruncator.
type OutputTruncatorFunc func(toolName, output string) string

func (f OutputTruncatorFunc) Truncate(toolName, output string) string { return f(toolName, output) }

// DefaultOutputTruncator trims oversized tool output along UTF-8 rune boundaries,
// preserving 2/3 head and 1/3 tail with an explicit omission marker.
func DefaultOutputTruncator(_ string, output string) string {
	if len(output) <= defaultMaxToolOutputChars {
		return output
	}
	head := runtime.AlignUTF8End(output, defaultMaxToolOutputChars*2/3)
	tailStart := runtime.AlignUTF8Start(output, len(output)-defaultMaxToolOutputChars/3)
	dropped := tailStart - head
	if dropped <= 0 {
		return output
	}
	return output[:head] + fmt.Sprintf("\n\n... [%d bytes truncated] ...\n\n", dropped) + output[tailStart:]
}
