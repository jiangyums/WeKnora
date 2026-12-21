package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/types"
)

// A round that dies after Map (here: every page rewrite fails) must leave the
// frozen Map artifact behind, so the next delivery skips Map entirely instead of
// walking Pass 0 / citations / summaries again.
func TestWikiEarlyPlanPersistsSoTheNextDeliverySkipsMap(t *testing.T) {
	s, db, _, m, _ := newMeteredWikiBatch(t, nil)
	task := seedWikiLookupTask(t, s, db, "kb-1", "k-1")
	ctx := t.Context()

	// First delivery: Map succeeds, every page rewrite fails, so the round ends
	// incomplete with no plan written by prepare().
	m.respond = func(_ context.Context, purpose, _ string, _ int) (string, error) {
		if purpose == "wiki_page_modify" {
			return "", errors.New("editor unavailable")
		}
		return wikiCostFixtureResponse(purpose, 2)
	}
	require.NoError(t, s.ProcessWikiIngest(ctx, task))

	var plans int64
	require.NoError(t, db.Model(&types.WikiIngestPlan{}).Count(&plans).Error)
	require.EqualValues(t, 1, plans, "the Map artifact must survive a Reduce failure")
	var receipts int64
	require.NoError(t, db.Model(&types.WikiIngestPageProgress{}).Count(&receipts).Error)
	require.Positive(t, receipts, "the frozen plan must carry its page receipts")

	// Second delivery: the frozen plan lets the batch skip Map AND the planner
	// (the plan already carries its folder mapping), so neither extraction nor
	// taxonomy may reach the model again.
	extractions := m.count("wiki_candidate_slug")
	taxonomy := m.count("wiki_taxonomy_plan")
	m.respond = func(_ context.Context, purpose, _ string, _ int) (string, error) {
		return wikiCostFixtureResponse(purpose, 2)
	}
	require.NoError(t, s.ProcessWikiIngest(ctx, task))
	require.Equal(t, extractions, m.count("wiki_candidate_slug"),
		"a frozen plan must let the next delivery skip Map")
	require.Equal(t, taxonomy, m.count("wiki_taxonomy_plan"),
		"a plan that already carries its mapping must skip the planner")

	var result types.WikiIngestResult
	require.NoError(t, db.First(&result).Error)
	require.Equal(t, "completed", result.Status)
}
