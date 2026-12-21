package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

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
	require.Len(t, m2.promptsFor("wiki_chunk_citation"), 1,
		"only the missing batch may reach the model on a retry")
	require.Equal(t, []string{"chunk-one", "chunk-two"}, got2["entity/alpha"])
}

// Summary segments must be durable one segment at a time: a later segment
// failing must not cost the summaries already produced.
func TestWikiSummarySegmentCheckpointsFlushPerSegment(t *testing.T) {
	ctx := tenantTestCtx(1)
	repo := &stageCheckpointFakeRepo{}
	claim := stageCheckpointClaim()
	batchCtx := &WikiBatchContext{}
	segments := []string{"第一段内容", "第二段内容"}

	// First delivery: segment one completes and is flushed, segment two fails.
	m := &longDocChatModel{
		respHandle: func(_ context.Context, purpose, prompt string) (*types.ChatResponse, error) {
			switch purpose {
			case "wiki_summary_segment":
				if strings.Contains(prompt, "第二段内容") {
					return nil, errors.New("provider exploded")
				}
				return &types.ChatResponse{Content: "PART: 第一段摘要", FinishReason: "stop"}, nil
			case "wiki_summary_merge":
				return &types.ChatResponse{Content: "SUMMARY: 合并完成", FinishReason: "stop"}, nil
			default:
				return nil, errors.New("unexpected purpose " + purpose)
			}
		},
	}
	cp := newWikiStageCheckpoint(ctx, repo, claim)
	_, _, err := (&wikiIngestService{}).generateDocumentSummary(
		ctx, m, segments, "Chinese", "", batchCtx, cp)
	require.Error(t, err)
	require.Len(t, repo.stored, 1,
		"the completed segment must be durable before the failing segment runs")
	require.Empty(t, m.promptsFor("wiki_summary_merge"))

	// Second delivery: segment one is served from the cache and only the failed
	// segment runs again, then the merge.
	m2 := &longDocChatModel{
		respHandle: func(_ context.Context, purpose, _ string) (*types.ChatResponse, error) {
			switch purpose {
			case "wiki_summary_segment":
				return &types.ChatResponse{Content: "PART: 第二段摘要", FinishReason: "stop"}, nil
			case "wiki_summary_merge":
				return &types.ChatResponse{Content: "SUMMARY: 合并完成", FinishReason: "stop"}, nil
			default:
				return nil, errors.New("unexpected purpose " + purpose)
			}
		},
	}
	second := newWikiStageCheckpoint(ctx, repo, claim)
	out, _, err := (&wikiIngestService{}).generateDocumentSummary(
		ctx, m2, segments, "Chinese", "", batchCtx, second)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(out, "SUMMARY:"))
	require.Len(t, m2.promptsFor("wiki_summary_segment"), 1,
		"only the failed segment may reach the model on a retry")
	require.Len(t, m2.promptsFor("wiki_summary_merge"), 1)
	require.Len(t, repo.stored, 3, "two segments plus the merge must be cached")
}

// Pass 0 extraction must be durable one segment at a time as well.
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
	_, _, _, err := (&wikiIngestService{}).extractCandidateSlugs(
		ctx, m, "kb-1", segments, "Chinese", nil, batchCtx, cp)
	require.NoError(t, err, "a single failed sibling segment must not fail the document")
	require.Len(t, repo.stored, 1,
		"the extracted segment must be durable before the failing sibling runs")
	require.Len(t, m.promptsFor("wiki_candidate_slug"), 2)
}
