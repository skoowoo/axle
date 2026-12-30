package store

// On-disk JSONL meta keys. Keep these stable; typed helpers below are the
// in-process accessors so callers do not scatter magic strings.
const (
	MetaKeySessionID = "sessionId"
	MetaKeyCwd       = "cwd"
	MetaKeyModel     = "model"
	MetaKeyTitle     = "title"
)

func metaString(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	v, _ := meta[key].(string)
	return v
}
