package service

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/types"
)

// fakeSegmentBudget simulates a small-output pool model: any prompt carrying a
// <document_segment> larger than this truncates (finish_reason=length), smaller
// ones complete. The big test segment is chosen so a single 2-level split lands
// its quarters safely under the budget.
const fakeSegmentBudget = 4000

func summarySegmentBody(t *testing.T, prompt string) string {
	t.Helper()
	return extractPromptTagContent(prompt, "<document_segment", "</document_segment>")
}

// A segment whose full-length summary hits the completion budget must not fail
// the document: it is retried (pool rotates), then split into halves/quarters,
// which summarize cleanly.
func TestWikiSummarySegmentSplitsOnTruncation(t *testing.T) {
	ctx := tenantTestCtx(1)
	svc := &wikiIngestService{}
	batchCtx := &WikiBatchContext{}

	big := strings.Repeat("新疆女兵记录。", 1500) // ~10.5k runes; quarters ~2.6k < budget
	segments := []string{big, "第二段的简短内容。"}

	model := &longDocChatModel{
		respHandle: func(_ context.Context, purpose, prompt string) (*types.ChatResponse, error) {
			switch purpose {
			case "wiki_summary_segment":
				if utf8.RuneCountInString(summarySegmentBody(t, prompt)) > fakeSegmentBudget {
					return &types.ChatResponse{Content: "被截断的摘要", FinishReason: "length"}, nil
				}
				return &types.ChatResponse{Content: "PART: 完整摘要", FinishReason: "stop"}, nil
			case "wiki_summary_merge":
				return &types.ChatResponse{Content: "SUMMARY: 合并完成\n## 总览\nok", FinishReason: "stop"}, nil
			default:
				return nil, fmt.Errorf("unexpected purpose %q", purpose)
			}
		},
	}

	out, rounds, err := svc.generateDocumentSummary(ctx, model, segments, "Chinese", "", batchCtx, nil)
	require.NoError(t, err, "a truncated segment must be split, not fail the document")
	require.True(t, strings.HasPrefix(out, "SUMMARY:"))
	require.GreaterOrEqual(t, rounds, 1)

	// At least two sub-budget (half/quarter) calls prove the segment was split
	// rather than silently dropped.
	subBudget := 0
	for _, p := range model.promptsFor("wiki_summary_segment") {
		if utf8.RuneCountInString(summarySegmentBody(t, p)) <= fakeSegmentBudget {
			subBudget++
		}
	}
	require.GreaterOrEqual(t, subBudget, 2, "the oversized segment must be split into smaller pieces")
	require.Len(t, model.promptsFor("wiki_summary_merge"), 1)
}

// When even the split pieces cannot complete, the document fails loudly instead
// of dropping the segment's content: the merge must never run.
func TestWikiSummarySegmentFailsWhenEveryPieceTruncates(t *testing.T) {
	ctx := tenantTestCtx(1)
	svc := &wikiIngestService{}
	batchCtx := &WikiBatchContext{}

	big := strings.Repeat("新疆女兵记录。", 1500)
	segments := []string{big, "第二段"}

	model := &longDocChatModel{
		respHandle: func(_ context.Context, purpose, prompt string) (*types.ChatResponse, error) {
			switch purpose {
			case "wiki_summary_segment":
				return &types.ChatResponse{Content: "永远截断", FinishReason: "length"}, nil
			case "wiki_summary_merge":
				return &types.ChatResponse{Content: "SUMMARY", FinishReason: "stop"}, nil
			default:
				return nil, fmt.Errorf("unexpected purpose %q", purpose)
			}
		},
	}

	_, _, err := svc.generateDocumentSummary(ctx, model, segments, "Chinese", "", batchCtx, nil)
	require.Error(t, err, "all pieces truncated must surface an error, never a silent drop")
	require.Empty(t, model.promptsFor("wiki_summary_merge"),
		"a failed segment must not reach the final merge")
}
