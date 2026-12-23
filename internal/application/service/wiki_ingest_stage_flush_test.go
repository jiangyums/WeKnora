package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/agent"
	"github.com/Tencent/WeKnora/internal/types"
)

// Citation batches must be durable one batch at a time: a failure in a later
// batch may not discard the batches already completed, so a re-delivery only
// pays for the missing ones instead of re-running the whole citation pass.
func TestWikiCitationBatchCheckpointsFlushPerBatch(t *testing.T) {
	ctx := t.Context()
	repo := &stageCheckpointFakeRepo{}
	claim := stageCheckpointClaim()

	entities := []extractedItem{{Name: "alpha", Slug: "entity/alpha"}}
	chunks := []*types.Chunk{
		{ID: "chunk-one", ChunkIndex: 0, Content: "alpha 的材料"},
		{ID: "chunk-two", ChunkIndex: 1, Content: "alpha 的更多材料"},
	}
	// One chunk per batch, one batch in flight at a time: the assertions below
	// are deterministic.
	batchCtx := &WikiBatchContext{CitationParallel: 1, CitationBatchRunes: 1}

	// First delivery: batch one completes and is flushed, batch two fails hard.
	m := newWikiPageRetryModel()
	m.respond = func(_ context.Context, purpose, prompt string, _ int) (string, error) {
		if purpose != "wiki_chunk_citation" {
			return "", errors.New("unexpected purpose " + purpose)
		}
		switch {
		case strings.Contains(prompt, "的材料"):
			return `{"citations":{"entity/alpha":["c000"]}}`, nil
		case strings.Contains(prompt, "更多材料"):
			return "", errors.New("provider exploded")
		default:
			return "", errors.New("unknown batch")
		}
	}
	cp := newWikiStageCheckpoint(ctx, repo, claim)
	got, _, called := (&wikiIngestService{}).classifyChunkCitations(
		ctx, m, entities, nil, chunks, "Chinese", batchCtx, cp)
	require.Equal(t, 2, called)
	require.Len(t, repo.stored, 1,
		"the completed batch must be durable before the failing batch runs")
	require.Equal(t, []string{"chunk-one"}, got["entity/alpha"])

	// Second delivery: the completed batch is served from the cache, so only the
	// batch that failed reaches the model, and both citations are present.
	m2 := newWikiPageRetryModel()
	m2.respond = func(_ context.Context, purpose, _ string, _ int) (string, error) {
		if purpose != "wiki_chunk_citation" {
			return "", errors.New("unexpected purpose " + purpose)
		}
		return `{"citations":{"entity/alpha":["c000"]}}`, nil
	}
	second := newWikiStageCheckpoint(ctx, repo, claim)
	got2, _, called2 := (&wikiIngestService{}).classifyChunkCitations(
		ctx, m2, entities, nil, chunks, "Chinese", batchCtx, second)
	require.Equal(t, 2, called2)
	require.Len(t, m2.captured("wiki_chunk_citation"), 1,
		"only the missing batch may reach the model on a retry")
	require.Equal(t, []string{"chunk-one", "chunk-two"}, got2["entity/alpha"])
}

// Summary units must be durable one call at a time: a failure in a later unit
// must not cost the summaries already produced, and a fresh handle for the same
// document reuses them.
func TestWikiSummaryCallCheckpointsFlushPerUnit(t *testing.T) {
	ctx := tenantTestCtx(1)
	repo := &stageCheckpointFakeRepo{}
	claim := stageCheckpointClaim()
	svc := &wikiIngestService{}
	cp := newWikiStageCheckpoint(ctx, repo, claim)

	segmentParams := func(content string) map[string]string {
		return map[string]string{
			"Content": content, "PartIndex": "1", "TotalParts": "2",
			"Language": "Chinese", "ExtractedSlugs": "",
			"CustomInstructions": "", "InstructionScope": "wiki_content",
		}
	}

	okModel := &longDocChatModel{
		respHandle: func(_ context.Context, purpose, _ string) (*types.ChatResponse, error) {
			if purpose != "wiki_summary_segment" {
				return nil, errors.New("unexpected purpose " + purpose)
			}
			return &types.ChatResponse{Content: "PART: 第一段摘要", FinishReason: "stop"}, nil
		},
	}
	out, err := svc.generateSummaryCall(ctx, okModel, agent.WikiSummarySegmentPrompt,
		segmentParams("第一段内容"), types.WikiStageSummarySegment, "segment 1/2", cp)
	require.NoError(t, err)
	require.Equal(t, "PART: 第一段摘要", out)
	require.Len(t, repo.stored, 1,
		"a completed summary unit must be durable immediately")

	// A later unit failing must not discard the completed one.
	badModel := &longDocChatModel{
		respHandle: func(_ context.Context, purpose, _ string) (*types.ChatResponse, error) {
			if purpose != "wiki_summary_segment" {
				return nil, errors.New("unexpected purpose " + purpose)
			}
			return nil, errors.New("provider exploded")
		},
	}
	_, err = svc.generateSummaryCall(ctx, badModel, agent.WikiSummarySegmentPrompt,
		segmentParams("第二段内容"), types.WikiStageSummarySegment, "segment 2/2", cp)
	require.Error(t, err)
	require.Len(t, repo.stored, 1)

	// A fresh handle for the same document (restart/retry) reuses the unit.
	calls := 0
	cachedModel := &longDocChatModel{
		respHandle: func(_ context.Context, purpose, _ string) (*types.ChatResponse, error) {
			if purpose != "wiki_summary_segment" {
				return nil, errors.New("unexpected purpose " + purpose)
			}
			calls++
			return &types.ChatResponse{Content: "PART: 第一段摘要", FinishReason: "stop"}, nil
		},
	}
	second := newWikiStageCheckpoint(ctx, repo, claim)
	out2, err := svc.generateSummaryCall(ctx, cachedModel, agent.WikiSummarySegmentPrompt,
		segmentParams("第一段内容"), types.WikiStageSummarySegment, "segment 1/2", second)
	require.NoError(t, err)
	require.Equal(t, "PART: 第一段摘要", out2)
	require.Zero(t, calls, "the cached unit must not reach the model again")
}

// The checkpoint key is content-addressed over the whole call input, including
// advisory context. Pass 0 carries the document's already-written slugs
// (PreviousSlugs) in its params, so after Reduce writes pages the same segment
// hashes to a different key: a re-ingest of an already-materialized document
// cannot reuse its Pass 0 rows. This documents the current behaviour (and is the
// test to update if the hash inputs are ever decoupled from the prompt inputs).
func TestWikiStageInputHashChangesWithPreviousSlugs(t *testing.T) {
	const prompt = "candidate slug prompt"
	content := map[string]string{"Content": "同一段正文", "Language": "Chinese"}
	withPrev := map[string]string{
		"Content": "同一段正文", "Language": "Chinese",
		"PreviousSlugs": "- entity/a\n- entity/b\n",
	}
	require.NotEqual(t, wikiStageInputHash(prompt, content), wikiStageInputHash(prompt, withPrev),
		"adding previously-written slugs must change the checkpoint key")
}

func TestWikiDedupCheckpointsReuseTheMergeDecision(t *testing.T) {
	s, _, _, m, _ := newMeteredWikiBatch(t, nil)
	ctx := t.Context()
	repo := &stageCheckpointFakeRepo{}
	claim := stageCheckpointClaim()
	cp := newWikiStageCheckpoint(ctx, repo, claim)

	m.respond = func(_ context.Context, purpose, _ string, _ int) (string, error) {
		if purpose != "wiki_deduplication" {
			return "", errors.New("unexpected purpose " + purpose)
		}
		return `{"merges":{"entity/alpha-doc":"entity/alpha"}}`, nil
	}
	entities := []extractedItem{{Name: "Alpha 资料", Slug: "entity/alpha-doc"}}
	got, _ := s.deduplicateExtractedBatch(ctx, m, "kb-1", entities, nil, nil, cp)
	require.Equal(t, 1, m.count("wiki_deduplication"))
	require.Len(t, repo.stored, 1, "the merge decision must be durable right away")

	// Second delivery: a fresh handle over the same inputs reuses the decision.
	m2 := newWikiPageRetryModel()
	m2.respond = m.respond
	second := newWikiStageCheckpoint(ctx, repo, claim)
	got2, _ := s.deduplicateExtractedBatch(ctx, m2, "kb-1", entities, nil, nil, second)
	require.Zero(t, m2.count("wiki_deduplication"),
		"the merge decision must not be re-asked when the input is unchanged")
	require.Equal(t, got, got2)
}

func TestWikiPass0SegmentCheckpointsFlushPerSegment(t *testing.T) {
	ctx := t.Context()
	repo := &stageCheckpointFakeRepo{}
	claim := stageCheckpointClaim()

	m := newWikiPageRetryModel()
	segments := []string{"第一段的正文", "第二段的正文"}
	batchCtx := &WikiBatchContext{SegmentParallel: 1}
	m.respond = func(_ context.Context, purpose, prompt string, _ int) (string, error) {
		switch purpose {
		case "wiki_candidate_slug":
			if strings.Contains(prompt, "第二段的正文") {
				return "", errors.New("provider exploded")
			}
			return `{"entities":[{"name":"alpha","slug":"entity/alpha","description":"a"}],"concepts":[]}`, nil
		default:
			// Pass 0's fallback retry for the failed segment; also fails.
			return "", errors.New("provider exploded")
		}
	}

	cp := newWikiStageCheckpoint(ctx, repo, claim)
	_, _, _, _, _, err := (&wikiIngestService{}).extractCandidateSlugs(
		ctx, m, "kb-1", segments, "Chinese", nil, batchCtx, cp)
	require.NoError(t, err, "a single failed sibling segment must not fail the document")
	require.Len(t, repo.stored, 1,
		"the extracted segment must be durable before the failing sibling runs")
	require.Len(t, m.captured("wiki_candidate_slug"), 2)
}
