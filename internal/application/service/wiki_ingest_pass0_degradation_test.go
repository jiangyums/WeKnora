package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/types"
)

// A Pass 0 segment that never extracts must be recorded in the frozen plan as a
// degradation instead of vanishing: the plan carries degraded/degradation so a
// resumed build (and the UI) can report the loss, and /wiki/retry can remap.
func TestWikiPass0DegradationIsRecordedInThePlan(t *testing.T) {
	repo := &stageCheckpointFakeRepo{}
	claim := stageCheckpointClaim()
	ctx := context.Background()
	m := newWikiPageRetryModel()
	segs := 0
	m.respond = func(_ context.Context, purpose, _ string, _ int) (string, error) {
		if purpose == "wiki_candidate_slug" {
			segs++
			if segs == 2 {
				return "", errors.New("segment two is unextractable")
			}
			return `{"entities":[{"name":"Topic","slug":"entity/topic","description":"facts"}],"concepts":[]}`, nil
		}
		if purpose == "wiki_knowledge_extract" {
			return "", errors.New("segment two is unextractable")
		}
		return wikiCostFixtureResponse(purpose, 2)
	}
	batchCtx := (&wikiIngestService{}).newWikiBatchContext("kb-1", nil)

	entities, _, _, failed, total, err := (&wikiIngestService{}).extractCandidateSlugs(
		ctx, m, "kb-1", []string{"first segment content", "second segment content"},
		"Chinese (Simplified)", nil, batchCtx, newWikiStageCheckpoint(ctx, repo, claim),
	)
	require.NoError(t, err)
	require.Len(t, entities, 1)
	require.Equal(t, 1, failed, "the segment that exhausted every path is charged")
	require.Equal(t, 2, total)

	// The frozen plan carries the degradation so a resumed build reports it.
	raw, _, err := buildWikiPlanPayload("k-1", nil, []SlugUpdate{{Slug: "entity/topic"}}, nil, nil, false, true, degradationDetail(failed, total), false)
	require.NoError(t, err)
	var durable wikiDurablePlan
	require.NoError(t, json.Unmarshal(raw, &durable))
	require.True(t, durable.Degraded)
	require.Equal(t, "pass0: 1/2 segments failed", durable.Degradation)
	require.False(t, durable.NeedsRemap, "a fresh build does not ask for a remap")
}

// needs_remap lets the next delivery re-run Map even though a plan exists:
// successful segments are checkpoint hits, so only the failed segment would be
// re-extracted. restored() is the gate the Map-skip path consults.
func TestWikiNeedsRemapDisablesMapSkip(t *testing.T) {
	raw, _, err := buildWikiPlanPayload("k-1", nil, nil, nil, nil, true, true, "pass0: 1/2 segments failed", true)
	require.NoError(t, err)
	state := &types.WikiIngestPlanState{Plan: &types.WikiIngestPlan{Payload: raw}}
	b := &wikiProgressBatch{states: map[int64]*types.WikiIngestPlanState{1: state}}

	require.False(t, b.restored(WikiPendingOp{dbID: 1, KnowledgeID: "k-1"}),
		"a needs_remap plan must re-run Map")

	var durable wikiDurablePlan
	require.NoError(t, json.Unmarshal(raw, &durable))
	durable.NeedsRemap = false
	fixed, err := json.Marshal(durable)
	require.NoError(t, err)
	state.Plan.Payload = fixed
	require.True(t, b.restored(WikiPendingOp{dbID: 1, KnowledgeID: "k-1"}),
		"clearing the flag restores the Map-skip fast path")
}
