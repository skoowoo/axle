package store

import (
	"strings"

	"github.com/skoowoo/axle/runtime"
)

func hasCompactedRecords(records []runtime.Record) bool {
	for _, r := range records {
		if r.Kind == runtime.RecordCompact && strings.TrimSpace(r.Summary) != "" {
			return true
		}
	}
	return false
}
