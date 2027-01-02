package session

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
)

const (
	defaultEpisodeSegmentMaxOutputTokens = 1024
	defaultAsyncMinReclaimOfLimit        = 0.20
	defaultManualMaxTailRatio            = 0.65
)

const defaultEpisodeSegmentPrompt = `<compaction-request>
[Internal runtime maintenance task — NOT a user message from the conversation.]
Context: You are analyzing the preceding conversation history above to guide context compaction by partitioning completed/parked chapters from ongoing active work.
Rules for this response only:
- Analyze ONLY the real user turns strictly BEFORE this <compaction-request> (excluding any leading "[Conversation checkpoint]" summary message and excluding this request message itself).
- Do NOT call any tools. Respond with ONLY valid JSON (no prose, no markdown explanation).

Partition the conversation's user turns into contiguous, non-overlapping chronological episodes (distinct tasks, topics, or story chapters).

Output exact JSON with this schema:
{
  "episodes": [
    {
      "title": "concise topic/task title",
      "status": "completed | parked | active",
      "start_turn": 1,
      "start_quote": "exact first 30-60 characters of the user message that opens this episode"
    }
  ]
}

Rules:
- "start_turn" is the 1-based index of the user message opening the episode (1 = first user message after any checkpoint).
- The first episode MUST start at start_turn 1. Episodes must be in strictly ascending order.
- "start_quote" MUST be copied verbatim from the beginning of that user message so it can be matched unambiguously.
- "status":
  - "completed": task/question is finished, resolved, or clearly moved past.
  - "parked": explicitly deferred, abandoned, or superseded by a later topic.
  - "active": currently in progress or still being actively discussed.
- Group related follow-ups, clarifications, and debugging iterations into the same episode (typically 1-8 episodes total); do not split every single turn into its own episode.
</compaction-request>`

const defaultEpisodeTranscriptPrompt = `Respond with ONLY valid JSON (no prose, no markdown explanation).

Analyze the numbered user-turn transcript below and partition the user turns into contiguous, non-overlapping chronological episodes (distinct tasks, topics, or story chapters).

Output exact JSON with this schema:
{
  "episodes": [
    {
      "title": "concise topic/task title",
      "status": "completed | parked | active",
      "start_turn": 1,
      "start_quote": "exact first 30-60 characters of the user message that opens this episode"
    }
  ]
}

Rules:
- "start_turn" is the 1-based turn number shown as [Turn N].
- The first episode MUST start at start_turn 1. Episodes must be in strictly ascending order.
- "start_quote" MUST be copied verbatim from the beginning of that user turn.
- "status" must be "completed", "parked", or "active".
- Group related follow-ups and iterations into the same episode (typically 1-8 episodes total).`

// ModelEpisodeSegmenter partitions the active conversation window into semantic
// episodes using cache-warm prefix reuse when eligible, falling back to a
// standalone numbered-turn transcript. Grounding maps model output back onto
// exact RoleUser record IDs and computes deterministic per-episode metrics.
type ModelEpisodeSegmenter struct {
	ModelClient     runtime.Model
	Model           string
	Prompt          string
	MaxInputChars   int
	MaxOutputTokens int
	TokenEstimator  TokenEstimator
}

func (s *ModelEpisodeSegmenter) Segment(ctx context.Context, state CompactState) ([]Episode, *runtime.Usage, error) {
	active := store.ActiveWindowRecords(state.Records)
	turns := collectActiveUserTurns(active)
	if len(turns) < 2 {
		return nil, nil, nil
	}

	mc := state.ModelClient
	if s.ModelClient != nil {
		mc = s.ModelClient
	}
	if mc == nil {
		return nil, nil, nil
	}
	model := s.Model
	if model == "" {
		model = state.Model
	}
	maxOut := s.MaxOutputTokens
	if maxOut <= 0 {
		maxOut = defaultEpisodeSegmentMaxOutputTokens
	}
	sameModel := s.ModelClient == nil && (s.Model == "" || s.Model == state.Model)
	est := s.TokenEstimator
	if est == nil {
		est = TokenEstimatorFunc(DefaultTokenEstimator)
	}

	var (
		totalUsage runtime.Usage
		lastErr    error
	)

	// Strategy 1: Cache-warm prefix reuse (byte-identical System + Tools + ProjectedMessages).
	if sameModel && len(state.ProjectedMessages) > 0 {
		prompt := strings.TrimSpace(s.Prompt)
		if prompt == "" {
			prompt = defaultEpisodeSegmentPrompt
		}
		warmMsgs := make([]runtime.Message, len(state.ProjectedMessages)+1)
		copy(warmMsgs, state.ProjectedMessages)
		warmMsgs[len(state.ProjectedMessages)] = runtime.Message{
			Role:      runtime.RoleUser,
			Blocks:    []runtime.ContentBlock{runtime.TextBlock(prompt)},
			Ephemeral: true,
		}
		resp, err := mc.Generate(ctx, runtime.ModelRequest{
			SessionID: state.SessionID,
			Model:     model,
			System:    state.System,
			Messages:  warmMsgs,
			Tools:     state.Tools,
			MaxTokens: maxOut,
			Silent:    true,
		})
		totalUsage.Add(resp.Usage)
		if err == nil {
			if eps := groundEpisodes(resp.Message.Text(), active, turns, est); len(eps) > 0 {
				return eps, usagePtrOrNil(totalUsage), nil
			}
		} else {
			if ctx.Err() != nil {
				return nil, usagePtrOrNil(totalUsage), ctx.Err()
			}
			lastErr = err
		}
	}

	// Strategy 2: Standalone numbered-turn transcript fallback.
	if ctx.Err() != nil {
		return nil, usagePtrOrNil(totalUsage), ctx.Err()
	}
	maxChars := s.resolveMaxChars(state.ContextWindow)
	transcript := fitTranscriptBudget(renderEpisodeTurnSections(active, turns), maxChars)
	prompt := strings.TrimSpace(s.Prompt)
	if prompt == "" {
		prompt = defaultEpisodeTranscriptPrompt
	}
	resp, err := mc.Generate(ctx, runtime.ModelRequest{
		SessionID: state.SessionID,
		Model:     model,
		System:    runtime.SystemPrompt{StaticPrefix: prompt},
		Messages: []runtime.Message{
			{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(transcript)}},
		},
		MaxTokens: maxOut,
		Silent:    true,
	})
	totalUsage.Add(resp.Usage)
	if err != nil {
		if ctx.Err() != nil {
			return nil, usagePtrOrNil(totalUsage), ctx.Err()
		}
		return nil, usagePtrOrNil(totalUsage), err
	}
	if eps := groundEpisodes(resp.Message.Text(), active, turns, est); len(eps) > 0 {
		return eps, usagePtrOrNil(totalUsage), nil
	}
	return nil, usagePtrOrNil(totalUsage), lastErr
}

func (s *ModelEpisodeSegmenter) resolveMaxChars(contextWindow int) int {
	if s.MaxInputChars > 0 {
		return s.MaxInputChars
	}
	maxChars := 80_000
	if contextWindow > 0 {
		maxChars = contextWindow
	}
	if maxChars < 16_000 {
		maxChars = 16_000
	}
	if maxChars > 200_000 {
		maxChars = 200_000
	}
	return maxChars
}

// --- Episode Grounding & Deterministic Metrics ---

type activeUserTurn struct {
	turnIndex int // 1-based index among active RoleUser messages
	recIndex  int // index inside active records slice
	recordID  string
	seq       int64
	text      string
	normText  string
}

func collectActiveUserTurns(active []runtime.Record) []activeUserTurn {
	var turns []activeUserTurn
	for i, r := range active {
		if r.Kind != runtime.RecordMessage || r.Message == nil || r.Message.Role != runtime.RoleUser {
			continue
		}
		txt := strings.TrimSpace(r.Message.Text())
		turns = append(turns, activeUserTurn{
			turnIndex: len(turns) + 1,
			recIndex:  i,
			recordID:  r.ID,
			seq:       r.Seq,
			text:      txt,
			normText:  normalizeQuote(txt),
		})
	}
	return turns
}

type rawEpisodeEnvelope struct {
	Episodes []rawEpisodeItem `json:"episodes"`
}

type rawEpisodeItem struct {
	Title      string `json:"title"`
	Status     string `json:"status"`
	StartTurn  int    `json:"start_turn"`
	StartQuote string `json:"start_quote"`
}

func parseRawEpisodes(raw string) []rawEpisodeItem {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	trimmed = stripJSONCodeFence(trimmed)

	var env rawEpisodeEnvelope
	if json.Unmarshal([]byte(trimmed), &env) == nil && len(env.Episodes) > 0 {
		return env.Episodes
	}
	var list []rawEpisodeItem
	if json.Unmarshal([]byte(trimmed), &list) == nil && len(list) > 0 {
		return list
	}
	if start := strings.IndexByte(trimmed, '{'); start >= 0 {
		if end := strings.LastIndexByte(trimmed, '}'); end > start {
			if json.Unmarshal([]byte(trimmed[start:end+1]), &env) == nil && len(env.Episodes) > 0 {
				return env.Episodes
			}
		}
	}
	if start := strings.IndexByte(trimmed, '['); start >= 0 {
		if end := strings.LastIndexByte(trimmed, ']'); end > start {
			if json.Unmarshal([]byte(trimmed[start:end+1]), &list) == nil && len(list) > 0 {
				return list
			}
		}
	}
	return nil
}

func stripJSONCodeFence(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	if nl := strings.IndexByte(s, '\n'); nl >= 0 {
		s = s[nl+1:]
	}
	if idx := strings.LastIndex(s, "```"); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(s)
}

func normalizeQuote(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func normalizeEpisodeStatus(raw string) EpisodeStatus {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(EpisodeCompleted), "done", "finished", "resolved":
		return EpisodeCompleted
	case string(EpisodeParked), "deferred", "paused", "superseded":
		return EpisodeParked
	default:
		return EpisodeActive
	}
}

func groundEpisodes(rawOutput string, active []runtime.Record, turns []activeUserTurn, est TokenEstimator) []Episode {
	if len(turns) == 0 {
		return nil
	}
	rawItems := parseRawEpisodes(rawOutput)
	if len(rawItems) == 0 {
		return nil
	}

	type grounded struct {
		startTurnIdx int // 0-based into turns
		title        string
		status       EpisodeStatus
	}

	var resolved []grounded
	for _, item := range rawItems {
		normQ := normalizeQuote(item.StartQuote)
		if strings.HasPrefix(normQ, "[conversation checkpoint]") || strings.HasPrefix(normQ, "<compaction-request>") {
			continue
		}
		idx := matchTurnIndex(item.StartTurn, normQ, turns)
		if idx < 0 {
			continue
		}
		title := strings.TrimSpace(item.Title)
		if title == "" {
			title = firstLinePreview(turns[idx].text, 64)
		}
		if title == "" {
			title = fmt.Sprintf("Episode %d", len(resolved)+1)
		}
		resolved = append(resolved, grounded{
			startTurnIdx: idx,
			title:        title,
			status:       normalizeEpisodeStatus(item.Status),
		})
	}
	if len(resolved) == 0 {
		return nil
	}

	sort.SliceStable(resolved, func(i, j int) bool {
		return resolved[i].startTurnIdx < resolved[j].startTurnIdx
	})

	// Deduplicate identical start indices, keeping the first entry.
	dedup := make([]grounded, 0, len(resolved))
	for _, g := range resolved {
		if len(dedup) > 0 && dedup[len(dedup)-1].startTurnIdx == g.startTurnIdx {
			continue
		}
		dedup = append(dedup, g)
	}
	// Guarantee full coverage from turn 0 without inventing unverified completed statuses.
	if dedup[0].startTurnIdx > 0 {
		dedup[0].startTurnIdx = 0
	}

	episodes := make([]Episode, 0, len(dedup))
	for i, g := range dedup {
		recStart := turns[g.startTurnIdx].recIndex
		recEnd := len(active)
		if i+1 < len(dedup) {
			recEnd = turns[dedup[i+1].startTurnIdx].recIndex
		}
		if recEnd <= recStart {
			continue
		}
		ep := measureEpisode(active[recStart:recEnd], g.title, g.status, est)
		episodes = append(episodes, ep)
	}
	return episodes
}

func matchTurnIndex(startTurn int, normQuote string, turns []activeUserTurn) int {
	// 1. Prefer verbatim quote match (prefix match first, then substring match),
	// disambiguating repeated quotes by proximity to startTurn.
	if len(normQuote) >= 4 {
		var prefixMatches []int
		var subMatches []int
		for i, t := range turns {
			if t.normText == "" {
				continue
			}
			if strings.HasPrefix(t.normText, normQuote) || (len(t.normText) >= 4 && strings.HasPrefix(normQuote, t.normText)) {
				prefixMatches = append(prefixMatches, i)
			} else if strings.Contains(t.normText, normQuote) {
				subMatches = append(subMatches, i)
			}
		}
		if len(prefixMatches) > 0 {
			return closestTurn(prefixMatches, startTurn)
		}
		if len(subMatches) > 0 {
			return closestTurn(subMatches, startTurn)
		}
	}

	// 2. Fallback to 1-based start_turn when quote is unavailable or empty (e.g. image-only turn).
	if startTurn >= 1 && startTurn <= len(turns) {
		return startTurn - 1
	}
	return -1
}

func closestTurn(candidates []int, startTurn int) int {
	if len(candidates) == 1 || startTurn < 1 {
		return candidates[0]
	}
	target := startTurn - 1
	best := candidates[0]
	bestDist := absInt(best - target)
	for _, c := range candidates[1:] {
		if d := absInt(c - target); d < bestDist {
			best = c
			bestDist = d
		}
	}
	return best
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func measureEpisode(span []runtime.Record, title string, status EpisodeStatus, est TokenEstimator) Episode {
	ep := Episode{
		Title:         title,
		Status:        status,
		StartRecordID: span[0].ID,
		EndRecordID:   span[len(span)-1].ID,
		StartSeq:      span[0].Seq,
		EndSeq:        span[len(span)-1].Seq,
	}
	for _, r := range span {
		if !r.CreatedAt.IsZero() {
			if ep.StartedAt.IsZero() || r.CreatedAt.Before(ep.StartedAt) {
				ep.StartedAt = r.CreatedAt
			}
			if ep.EndedAt.IsZero() || r.CreatedAt.After(ep.EndedAt) {
				ep.EndedAt = r.CreatedAt
			}
		}
		if r.Kind != runtime.RecordMessage || r.Message == nil {
			continue
		}
		ep.MessageCount++
		switch r.Message.Role {
		case runtime.RoleUser:
			ep.UserTurns++
		case runtime.RoleAssistant:
			ep.ToolCalls += len(r.Message.ToolCalls())
		}
		ep.Tokens += est.Estimate(runtime.SystemPrompt{}, []runtime.Message{*r.Message}, runtime.Usage{})
	}
	return ep
}

func renderEpisodeTurnSections(active []runtime.Record, turns []activeUserTurn) []string {
	var sections []string
	if len(active) > 0 && active[0].Kind == runtime.RecordCompact && strings.TrimSpace(active[0].Summary) != "" {
		sections = append(sections, "[Previous checkpoint]\n"+firstLinePreview(active[0].Summary, 400)+"\n")
	}
	for i, t := range turns {
		end := len(active)
		if i+1 < len(turns) {
			end = turns[i+1].recIndex
		}
		var sb strings.Builder
		userText := t.text
		if len(userText) > 800 {
			userText = userText[:runtime.AlignUTF8End(userText, 800)] + "...[truncated]"
		}
		fmt.Fprintf(&sb, "[Turn %d] [user]\n%s\n", t.turnIndex, userText)
		var toolCount int
		var lastReply string
		for j := t.recIndex + 1; j < end; j++ {
			r := active[j]
			if r.Kind != runtime.RecordMessage || r.Message == nil {
				continue
			}
			switch r.Message.Role {
			case runtime.RoleAssistant:
				toolCount += len(r.Message.ToolCalls())
				if txt := strings.TrimSpace(r.Message.Text()); txt != "" {
					lastReply = txt
				}
			}
		}
		if toolCount > 0 {
			fmt.Fprintf(&sb, "(%d tool call(s))\n", toolCount)
		}
		if lastReply != "" {
			if len(lastReply) > 400 {
				lastReply = lastReply[:runtime.AlignUTF8End(lastReply, 400)] + "...[truncated]"
			}
			fmt.Fprintf(&sb, "[assistant] %s\n", lastReply)
		}
		sections = append(sections, sb.String())
	}
	return sections
}

// --- Deterministic Episode Compaction Planner ---

type episodePlanMode int

const (
	episodePlanAsync episodePlanMode = iota
	episodePlanManual
)

type episodePlan struct {
	ShouldCompact     bool
	SkipReason        string
	KeepFrom          string
	KeepFromRole      runtime.Role
	KeepFromPreview   string
	Prefix            []runtime.Record
	CompactedEpisodes []Episode
	PreservedEpisodes []Episode
	ReclaimTokens     int
	TailTokens        int
}

func planEpisodeCompaction(
	records []runtime.Record,
	episodes []Episode,
	effWindow int,
	mode episodePlanMode,
	est TokenEstimator,
) episodePlan {
	if len(episodes) == 0 {
		return episodePlan{SkipReason: "no_episodes"}
	}
	active := store.ActiveWindowRecords(records)
	if len(active) == 0 {
		return episodePlan{SkipReason: "empty_active"}
	}
	if est == nil {
		est = TokenEstimatorFunc(DefaultTokenEstimator)
	}

	// Count leading contiguous finished (completed or parked) episodes.
	finishedEnd := 0
	for finishedEnd < len(episodes) && episodes[finishedEnd].Status != EpisodeActive {
		finishedEnd++
	}
	if finishedEnd == 0 {
		return episodePlan{SkipReason: "no_completed_episodes"}
	}

	minReclaim := 1
	if mode == episodePlanAsync && effWindow > 0 {
		minReclaim = asyncMinReclaimTokens(effWindow)
	}

	// Case 1: Leading completed/parked episodes followed by one or more active episodes.
	if finishedEnd < len(episodes) {
		cutEp := finishedEnd
		reclaimTokens := sumEpisodeTokens(episodes[:cutEp])
		tailTokens := sumEpisodeTokens(episodes[cutEp:])

		if mode == episodePlanManual && effWindow > 0 {
			maxTail := int(float64(effWindow) * defaultManualMaxTailRatio)
			for cutEp+1 < len(episodes) && tailTokens > maxTail {
				cutEp++
				reclaimTokens = sumEpisodeTokens(episodes[:cutEp])
				tailTokens = sumEpisodeTokens(episodes[cutEp:])
			}
			if tailTokens > maxTail {
				return episodePlan{
					SkipReason:    "tail_too_large",
					ReclaimTokens: reclaimTokens,
					TailTokens:    tailTokens,
				}
			}
		}

		if mode == episodePlanAsync && reclaimTokens < minReclaim {
			return episodePlan{
				SkipReason:    "insufficient_reclaim",
				ReclaimTokens: reclaimTokens,
				TailTokens:    tailTokens,
			}
		}

		keepFrom := episodes[cutEp].StartRecordID
		prefix := compactPrefixRecords(records, keepFrom)
		if keepFrom == "" || len(prefix) == 0 {
			return episodePlan{SkipReason: "empty_prefix"}
		}
		keepRole, keepPreview := recordRoleAndPreview(active, keepFrom, 80)
		return episodePlan{
			ShouldCompact:     true,
			KeepFrom:          keepFrom,
			KeepFromRole:      keepRole,
			KeepFromPreview:   keepPreview,
			Prefix:            prefix,
			CompactedEpisodes: append([]Episode(nil), episodes[:cutEp]...),
			PreservedEpisodes: append([]Episode(nil), episodes[cutEp:]...),
			ReclaimTokens:     reclaimTokens,
			TailTokens:        tailTokens,
		}
	}

	// Case 2: All episodes are marked completed or parked. Always preserve a
	// non-empty KeepFrom tail so parallel chat never swallows new messages and
	// immediate continuity stays intact.
	if len(episodes) >= 2 {
		cutEp := len(episodes) - 1
		reclaimTokens := sumEpisodeTokens(episodes[:cutEp])
		tailTokens := sumEpisodeTokens(episodes[cutEp:])
		keepFrom := episodes[cutEp].StartRecordID
		if mode != episodePlanAsync || reclaimTokens >= minReclaim {
			prefix := compactPrefixRecords(records, keepFrom)
			if keepFrom != "" && len(prefix) > 0 {
				keepRole, keepPreview := recordRoleAndPreview(active, keepFrom, 80)
				return episodePlan{
					ShouldCompact:     true,
					KeepFrom:          keepFrom,
					KeepFromRole:      keepRole,
					KeepFromPreview:   keepPreview,
					Prefix:            prefix,
					CompactedEpisodes: append([]Episode(nil), episodes[:cutEp]...),
					PreservedEpisodes: append([]Episode(nil), episodes[cutEp:]...),
					ReclaimTokens:     reclaimTokens,
					TailTokens:        tailTokens,
				}
			}
		}
	}

	// Fallback when all episodes are completed (single episode or final episode
	// holds most of the tokens): preserve just the latest user turn verbatim.
	turns := collectActiveUserTurns(active)
	if len(turns) < 2 {
		return episodePlan{SkipReason: "single_turn"}
	}
	keepFrom := turns[len(turns)-1].recordID
	prefix := compactPrefixRecords(records, keepFrom)
	if keepFrom == "" || len(prefix) == 0 {
		return episodePlan{SkipReason: "empty_prefix"}
	}
	reclaimTokens := estimateMessageRecordTokens(prefix, est)
	tailTokens := estimateMessageRecordTokens(active[turns[len(turns)-1].recIndex:], est)
	if mode == episodePlanAsync && reclaimTokens < minReclaim {
		return episodePlan{
			SkipReason:    "insufficient_reclaim",
			ReclaimTokens: reclaimTokens,
			TailTokens:    tailTokens,
		}
	}
	keepRole, keepPreview := recordRoleAndPreview(active, keepFrom, 80)
	return episodePlan{
		ShouldCompact:     true,
		KeepFrom:          keepFrom,
		KeepFromRole:      keepRole,
		KeepFromPreview:   keepPreview,
		Prefix:            prefix,
		CompactedEpisodes: append([]Episode(nil), episodes...),
		ReclaimTokens:     reclaimTokens,
		TailTokens:        tailTokens,
	}
}

func asyncMinReclaimTokens(effWindow int) int {
	if effWindow <= 0 {
		return 1
	}
	asyncLimit := float64(effWindow) * AdaptiveAsyncRatio(effWindow)
	return max(int(asyncLimit*defaultAsyncMinReclaimOfLimit), 1)
}

func sumEpisodeTokens(eps []Episode) int {
	total := 0
	for _, ep := range eps {
		total += ep.Tokens
	}
	return total
}

func estimateMessageRecordTokens(records []runtime.Record, est TokenEstimator) int {
	total := 0
	for _, r := range records {
		if r.Kind == runtime.RecordMessage && r.Message != nil {
			total += est.Estimate(runtime.SystemPrompt{}, []runtime.Message{*r.Message}, runtime.Usage{})
		}
	}
	return total
}

func recordRoleAndPreview(records []runtime.Record, recordID string, maxLen int) (runtime.Role, string) {
	for _, r := range records {
		if r.ID == recordID && r.Kind == runtime.RecordMessage && r.Message != nil {
			return r.Message.Role, firstLinePreview(r.Message.Text(), maxLen)
		}
	}
	return "", ""
}
