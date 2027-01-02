package session

import (
	"context"
	"testing"

	"github.com/skoowoo/axle/runtime"
)

func TestPlanEpisodeCompactionEdgeCases(t *testing.T) {
	records := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("ep1 turn 1")}}},
		{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ep1 reply 1")}}},
		{ID: "u2", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("ep2 turn 1")}}},
		{ID: "a2", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ep2 reply 1")}}},
		{ID: "u3", Seq: 5, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("ep3 turn 1")}}},
		{ID: "a3", Seq: 6, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ep3 reply 1")}}},
	}

	t.Run("async_skips_when_no_completed_episodes", func(t *testing.T) {
		eps := []Episode{
			{Title: "Active all", Status: EpisodeActive, StartRecordID: "u1", EndRecordID: "a3", Tokens: 6000, UserTurns: 3},
		}
		plan := planEpisodeCompaction(records, eps, 10_000, episodePlanAsync, nil)
		if plan.ShouldCompact || plan.SkipReason != "no_completed_episodes" {
			t.Fatalf("expected skip no_completed_episodes, got %+v", plan)
		}
	})

	t.Run("async_skips_insufficient_reclaim_anti_thrashing", func(t *testing.T) {
		// effWindow=10_000 -> minReclaim=1200; completed ep1 is only 400 tokens.
		eps := []Episode{
			{Title: "Tiny done", Status: EpisodeCompleted, StartRecordID: "u1", EndRecordID: "a1", Tokens: 400, UserTurns: 1},
			{Title: "Big active", Status: EpisodeActive, StartRecordID: "u2", EndRecordID: "a3", Tokens: 5600, UserTurns: 2},
		}
		plan := planEpisodeCompaction(records, eps, 10_000, episodePlanAsync, nil)
		if plan.ShouldCompact || plan.SkipReason != "insufficient_reclaim" {
			t.Fatalf("expected skip insufficient_reclaim, got %+v", plan)
		}
	})

	t.Run("async_compacts_completed_and_parked_prefix_preserving_active", func(t *testing.T) {
		eps := []Episode{
			{Title: "Done 1", Status: EpisodeCompleted, StartRecordID: "u1", EndRecordID: "a1", Tokens: 1000, UserTurns: 1},
			{Title: "Parked 2", Status: EpisodeParked, StartRecordID: "u2", EndRecordID: "a2", Tokens: 1000, UserTurns: 1},
			{Title: "Active 3", Status: EpisodeActive, StartRecordID: "u3", EndRecordID: "a3", Tokens: 3500, UserTurns: 1},
		}
		plan := planEpisodeCompaction(records, eps, 10_000, episodePlanAsync, nil)
		if !plan.ShouldCompact || plan.KeepFrom != "u3" || len(plan.CompactedEpisodes) != 2 || len(plan.PreservedEpisodes) != 1 {
			t.Fatalf("unexpected plan: %+v", plan)
		}
	})

	t.Run("all_completed_still_preserves_non_empty_keepFrom", func(t *testing.T) {
		eps := []Episode{
			{Title: "Done 1", Status: EpisodeCompleted, StartRecordID: "u1", EndRecordID: "a1", Tokens: 2000, UserTurns: 1},
			{Title: "Done 2", Status: EpisodeCompleted, StartRecordID: "u2", EndRecordID: "a2", Tokens: 2000, UserTurns: 1},
			{Title: "Done 3", Status: EpisodeCompleted, StartRecordID: "u3", EndRecordID: "a3", Tokens: 1500, UserTurns: 1},
		}
		plan := planEpisodeCompaction(records, eps, 10_000, episodePlanAsync, nil)
		if !plan.ShouldCompact || plan.KeepFrom != "u3" {
			t.Fatalf("expected non-empty KeepFrom=u3 preserving final episode, got %+v", plan)
		}
	})

	t.Run("manual_signals_fallback_when_active_tail_exceeds_cap", func(t *testing.T) {
		eps := []Episode{
			{Title: "Done 1", Status: EpisodeCompleted, StartRecordID: "u1", EndRecordID: "a1", Tokens: 2000, UserTurns: 1},
			{Title: "Huge active", Status: EpisodeActive, StartRecordID: "u2", EndRecordID: "a3", Tokens: 7500, UserTurns: 2},
		}
		plan := planEpisodeCompaction(records, eps, 10_000, episodePlanManual, nil)
		if plan.ShouldCompact || plan.SkipReason != "tail_too_large" {
			t.Fatalf("expected tail_too_large fallback signal, got %+v", plan)
		}
	})

	t.Run("async_reclaim_scales_with_adaptive_limit_on_1M_window", func(t *testing.T) {
		// On a 1M effective window, async limit is 30% (300k) -> minReclaim is 20% of 300k = 60k.
		// A 70k completed chapter should qualify cleanly without waiting for 120k.
		eps := []Episode{
			{Title: "Done 70k", Status: EpisodeCompleted, StartRecordID: "u1", EndRecordID: "a1", Tokens: 70_000, UserTurns: 1},
			{Title: "Active 240k", Status: EpisodeActive, StartRecordID: "u2", EndRecordID: "a3", Tokens: 240_000, UserTurns: 2},
		}
		plan := planEpisodeCompaction(records, eps, 1_000_000, episodePlanAsync, nil)
		if !plan.ShouldCompact || plan.KeepFrom != "u2" {
			t.Fatalf("expected 70k completed chapter to qualify on 1M window, got %+v", plan)
		}
	})
}

func TestCanCommitStagedRelaxedCAS(t *testing.T) {
	base := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("t1")}}},
		{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("r1")}}},
		{ID: "u2", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("t2")}}},
		{ID: "a2", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("r2")}}},
	}
	staged := stagedCompact{
		baseCompactID: "",
		keepFrom:      "u2",
		summary:       "summary of ep1",
	}

	// Parallel chat appends u3, a3 -> relaxed CAS MUST ALLOW commit!
	withNewChat := append(append([]runtime.Record(nil), base...),
		runtime.Record{ID: "u3", Seq: 5, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("t3")}}},
		runtime.Record{ID: "a3", Seq: 6, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("r3")}}},
	)
	if !canCommitStaged(withNewChat, staged) {
		t.Fatal("expected relaxed CAS to allow commit when only new chat messages were appended")
	}

	// Intervening compaction wrote cp1 -> relaxed CAS MUST REJECT stale staged commit!
	withNewCompact := append(append([]runtime.Record(nil), base...),
		runtime.Record{ID: "cp1", Seq: 5, Kind: runtime.RecordCompact, Summary: "newer", KeepFrom: "u2"},
	)
	if canCommitStaged(withNewCompact, staged) {
		t.Fatal("expected relaxed CAS to reject staged commit after intervening RecordCompact")
	}

	// Empty KeepFrom MUST ALWAYS be rejected so parallel messages can never be swallowed!
	badStaged := staged
	badStaged.keepFrom = ""
	if canCommitStaged(withNewChat, badStaged) {
		t.Fatal("expected empty KeepFrom to be rejected")
	}

	// Missing KeepFrom record MUST be rejected!
	missingKeep := staged
	missingKeep.keepFrom = "nonexistent"
	if canCommitStaged(withNewChat, missingKeep) {
		t.Fatal("expected missing KeepFrom to be rejected")
	}
}

func TestAsyncCoordinatorGenerationGuardAndBoundedCooldowns(t *testing.T) {
	var coord asyncCoordinator

	// 1. After invalidate, an older generation can neither stage nor set cooldown.
	started := make(chan struct{})
	release := make(chan struct{})
	var stagedAfterInvalidate bool
	job := coord.startIfIdle("s-gen", nil, func(_ context.Context, j *asyncJob) {
		close(started)
		<-release
		stagedAfterInvalidate = coord.stage("s-gen", j.gen, stagedCompact{keepFrom: "u2", summary: "late"})
		coord.setCooldown("s-gen", j.gen, asyncCooldown{userTurns: 2, estimatedTokens: 5000})
	})
	<-started
	coord.invalidate("s-gen")
	close(release)
	<-job.done

	if stagedAfterInvalidate || coord.hasStaged("s-gen") {
		t.Fatal("expected invalidated generation not to stage a result")
	}
	if coord.inCooldown("s-gen", "", 2, 5000, 10_000) {
		t.Fatal("expected invalidated generation not to record cooldown")
	}

	// 2. Cooldown table stays bounded to maxAsyncCooldowns across many sessions.
	for i := 0; i < maxAsyncCooldowns+20; i++ {
		sid := "sess-" + string(rune('A'+(i%26))) + "-" + string(rune('0'+(i/26)%10)) + "-" + string(rune('0'+(i/260)%10))
		j := coord.startIfIdle(sid, nil, func(_ context.Context, j *asyncJob) {
			coord.setCooldown(sid, j.gen, asyncCooldown{userTurns: 1, estimatedTokens: 1000})
		})
		if j != nil {
			<-j.done
		}
	}
	coord.mu.Lock()
	nCooldowns := len(coord.cooldowns)
	nOrder := len(coord.cooldownOrder)
	coord.mu.Unlock()
	if nCooldowns > maxAsyncCooldowns || nOrder > maxAsyncCooldowns {
		t.Fatalf("expected cooldowns bounded to %d, got map=%d order=%d", maxAsyncCooldowns, nCooldowns, nOrder)
	}
	coord.close()
}
