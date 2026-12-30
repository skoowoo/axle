package session_test

import (
	"context"
	"strings"
	"testing"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
)

func TestRecallCueReminderPrecisionAndArchiveScope(t *testing.T) {
	ctx := context.Background()
	rem := session.NewRecallCueReminder()

	// 1. Fresh uncompacted session must stay silent.
	freshRecs := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("check cmd/gateway/retry.go")}}},
	}
	got, err := rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("update cmd/gateway/retry.go")},
		Records:   freshRecs,
	})
	if err != nil || got != "" {
		t.Fatalf("expected silent cue on uncompacted session, got %q err=%v", got, err)
	}

	// 2. Compacted session: compacted prefix has retry.go & SECRET_PORT=9876 & 数据库分片;
	// active KeepFrom tail has active_visible_file.go.
	compactedRecs := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("We fixed backoff bugs in cmd/gateway/retry.go and set SECRET_PORT=9876.")}}},
		{ID: "u2", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("另外关于数据库分片策略，我们决定先按租户路由。")}}},
		{ID: "u3", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Now editing active_visible_file.go in the live tail.")}}},
		{ID: "cp1", Seq: 4, Kind: runtime.RecordCompact, Summary: "Earlier work compacted.", KeepFrom: "u3"},
	}

	// Mentioning something ONLY in the verbatim active tail must stay silent.
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("change active_visible_file.go")},
		Records:   compactedRecs,
	})
	if err != nil || got != "" {
		t.Fatalf("expected silent cue for active-window-only term, got %q err=%v", got, err)
	}

	// Generic chatter must stay silent.
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("please check this and continue")},
		Records:   compactedRecs,
	})
	if err != nil || got != "" {
		t.Fatalf("expected silent cue for generic prompt, got %q err=%v", got, err)
	}

	// Mentioning compacted file path must surface exact record_id=u1 cue.
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("revisit cmd/gateway/retry.go backoff")},
		Records:   compactedRecs,
	})
	if err != nil || !strings.Contains(got, "record_id=u1") || !strings.Contains(got, "cmd/gateway/retry.go") {
		t.Fatalf("expected compacted path cue for u1, got %q err=%v", got, err)
	}

	// Mentioning compacted CJK topic must surface record_id=u2 cue.
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("回头再确认一下数据库分片的方案")},
		Records:   compactedRecs,
	})
	if err != nil || !strings.Contains(got, "record_id=u2") || !strings.Contains(got, "数据库分片") {
		t.Fatalf("expected compacted CJK cue for u2, got %q err=%v", got, err)
	}

	// Compacted tool outputs with BlobRef must match inline previews without reading disk blobs.
	blobRecs := []runtime.Record{
		{
			ID:   "t-blob",
			Seq:  1,
			Kind: runtime.RecordMessage,
			Message: &runtime.Message{
				Role: runtime.RoleTool,
				Blocks: []runtime.ContentBlock{{
					Type: runtime.BlockToolResult,
					ToolResult: &runtime.ToolResult{
						ToolCallID: "c1",
						Name:       "bash",
						Content:    "build failed in cmd/worker/scheduler.go: missing lock",
						BlobRef:    "deadbeef-nonexistent-disk-blob",
					},
				}},
			},
		},
		{ID: "cp1", Seq: 2, Kind: runtime.RecordCompact, Summary: "Compacted."},
	}
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("check cmd/worker/scheduler.go")},
		Records:   blobRecs,
	})
	if err != nil || !strings.Contains(got, "record_id=t-blob") {
		t.Fatalf("expected inline preview match without blob IO, got %q err=%v", got, err)
	}
}

func TestRecallCueReminderMixedCJKCamelCaseAndWordBoundaries(t *testing.T) {
	ctx := context.Background()
	rem := session.NewRecallCueReminder()

	records := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("We chose PostgreSQL with read replicas for billing.")}}},
		{ID: "u2", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("关于数据库分片策略，我们决定先按租户路由。")}}},
		{ID: "u3", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Fixed nil panic in runtime/compact.go CompactState handling.")}}},
		{ID: "u4", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("import fmt; report export support status code 200")}}},
		{ID: "cp1", Seq: 5, Kind: runtime.RecordCompact, Summary: "Earlier turns compacted."},
	}

	// 1. Mixed CJK+ASCII without spaces must still extract paths & camelCase identifiers cleanly.
	got, err := rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s-mix",
		Input:     []runtime.ContentBlock{runtime.TextBlock("看一下runtime/compact.go的报错")},
		Records:   records,
	})
	if err != nil || !strings.Contains(got, "record_id=u3") {
		t.Fatalf("expected mixed CJK+path without spaces to cue u3, got %q err=%v", got, err)
	}

	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s-mix",
		Input:     []runtime.ContentBlock{runtime.TextBlock("修改CompactState逻辑")},
		Records:   records,
	})
	if err != nil || !strings.Contains(got, "record_id=u3") {
		t.Fatalf("expected mixed CJK+camelCase without spaces to cue u3, got %q err=%v", got, err)
	}

	// 2. CJK 2-gram matching must hit partial/rephrased Chinese phrases (e.g. "数据库分片策略怎么改").
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s-mix",
		Input:     []runtime.ContentBlock{runtime.TextBlock("之前说的数据库分片策略怎么改")},
		Records:   records,
	})
	if err != nil || !strings.Contains(got, "record_id=u2") {
		t.Fatalf("expected CJK 2-gram to match rephrased phrase on u2, got %q err=%v", got, err)
	}

	// 3. CamelCase sub-token matching: "SQL" matches "PostgreSQL".
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s-mix",
		Input:     []runtime.ContentBlock{runtime.TextBlock("check SQL billing setup")},
		Records:   records,
	})
	if err != nil || !strings.Contains(got, "record_id=u1") {
		t.Fatalf("expected SQL to match PostgreSQL via camelCase sub-token on u1, got %q err=%v", got, err)
	}

	// 4. ASCII word boundaries: "port" must NOT false-match "import"/"report"/"export"/"support".
	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s-mix",
		Input:     []runtime.ContentBlock{runtime.TextBlock("check port 200")},
		Records:   records,
	})
	if err != nil || got != "" {
		t.Fatalf("expected zero false positive for 'port 200' against import/report/200, got %q err=%v", got, err)
	}

	// 5. Japanese (Katakana + Kanji + Hiragana) and Korean (Hangul) recall cues & stopword suppression.
	panCJKRecords := []runtime.Record{
		{ID: "jp1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("データベースのキャッシュ戦略とエラーハンドリングを見直した。")}}},
		{ID: "kr1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("데이터베이스 샤딩 전략을 테넌트 기준으로 결정했다.")}}},
		{ID: "cp1", Seq: 3, Kind: runtime.RecordCompact, Summary: "Archived."},
	}

	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s-cjk",
		Input:     []runtime.ContentBlock{runtime.TextBlock("キャッシュ設定はどうなった？")},
		Records:   panCJKRecords,
	})
	if err != nil || !strings.Contains(got, "record_id=jp1") {
		t.Fatalf("expected Japanese Katakana cue for jp1, got %q err=%v", got, err)
	}

	got, err = rem.Remind(ctx, runtime.ReminderState{
		SessionID: "s-cjk",
		Input:     []runtime.ContentBlock{runtime.TextBlock("샤딩 전략 어떻게 바꿀까?")},
		Records:   panCJKRecords,
	})
	if err != nil || !strings.Contains(got, "record_id=kr1") {
		t.Fatalf("expected Korean Hangul cue for kr1, got %q err=%v", got, err)
	}

	for _, casual := range []string{"これを確認してください", "이것을 다시 확인해 주세요"} {
		got, err = rem.Remind(ctx, runtime.ReminderState{
			SessionID: "s-cjk",
			Input:     []runtime.ContentBlock{runtime.TextBlock(casual)},
			Records:   panCJKRecords,
		})
		if err != nil || got != "" {
			t.Fatalf("expected zero false positive for casual CJK prompt %q, got %q err=%v", casual, got, err)
		}
	}
}
