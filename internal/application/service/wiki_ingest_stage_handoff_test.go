package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/types"
)

func TestWikiStageTimeoutFallsBackAndOverrides(t *testing.T) {
	t.Setenv(wikiStageMapTimeoutEnv, "")
	require.Equal(t, WikiIngestTimeout(), WikiStageTimeout(wikiStageMapTimeoutEnv),
		"an unset stage budget must fall back to the delivery timeout")

	t.Setenv(wikiStageTaxonomyTimeoutEnv, "37m")
	require.Equal(t, 37*time.Minute, WikiStageTimeout(wikiStageTaxonomyTimeoutEnv))

	t.Setenv(wikiStageReduceTimeoutEnv, "not-a-duration")
	require.Equal(t, WikiIngestTimeout(), WikiStageTimeout(wikiStageReduceTimeoutEnv),
		"an invalid stage budget must not change behaviour")

	t.Setenv(wikiStageReduceTimeoutEnv, "48h")
	require.Equal(t, WikiIngestTimeout(), WikiStageTimeout(wikiStageReduceTimeoutEnv),
		"a budget outside asynq's bounds must not be accepted")
}

func TestWikiStageHandoffDisabledByDefault(t *testing.T) {
	t.Setenv(wikiStageHandoffEnv, "")
	require.False(t, wikiStageHandoffEnabled())
	t.Setenv(wikiStageHandoffEnv, "chain")
	require.False(t, wikiStageHandoffEnabled())
	t.Setenv(wikiStageHandoffEnv, "strict")
	require.True(t, wikiStageHandoffEnabled())
}

// With handoff on, a delivery stops at every stage it actually ran: Map first,
// then Taxonomy, then Reduce. Each boundary releases the claim and leaves the
// durable checkpoints the next delivery resumes from, so the three stages are
// never handled by two overlapping deliveries.
func TestWikiStageHandoffRunsOneStagePerDelivery(t *testing.T) {
	t.Setenv(wikiStageHandoffEnv, "strict")
	s, db, _, m, _ := newMeteredWikiBatch(t, nil)
	task := seedWikiLookupTask(t, s, db, "kb-1", "k-1")
	ctx := t.Context()

	m.respond = func(_ context.Context, purpose, _ string, _ int) (string, error) {
		return wikiCostFixtureResponse(purpose, 2)
	}

	// Delivery 1: Map only. Pages are only materialized by Reduce, so a zero
	// page count and no planner call prove the delivery stopped at the Map
	// boundary.
	require.NoError(t, s.ProcessWikiIngest(ctx, task))
	require.Zero(t, m.count("wiki_taxonomy_plan"), "Map handoff must not run the planner")
	var resultAfterMap types.WikiIngestResult
	require.NoError(t, db.First(&resultAfterMap).Error)
	require.Zero(t, resultAfterMap.PagesDone, "Map handoff must not run Reduce")

	var plan types.WikiIngestPlan
	require.NoError(t, db.First(&plan).Error)
	var op types.TaskPendingOp
	require.NoError(t, db.Where("task_type = ? AND dedup_key = ?", wikiTaskType, "k-1").First(&op).Error)
	require.Nil(t, op.ClaimedAt, "the stage boundary must release the claim")

	// Delivery 2: Taxonomy only. The frozen plan lets it skip Map.
	extractions := m.count("wiki_candidate_slug")
	require.NoError(t, s.ProcessWikiIngest(ctx, task))
	require.Equal(t, extractions, m.count("wiki_candidate_slug"), "the next delivery must skip Map")
	require.Greater(t, m.count("wiki_taxonomy_plan"), 0, "the taxonomy stage must run")
	var resultAfterTaxonomy types.WikiIngestResult
	require.NoError(t, db.First(&resultAfterTaxonomy).Error)
	require.Zero(t, resultAfterTaxonomy.PagesDone, "Taxonomy handoff must not run Reduce")

	// Delivery 3: Reduce applies the frozen plan's mapping and completes.
	require.NoError(t, s.ProcessWikiIngest(ctx, task))
	var resultAfterReduce types.WikiIngestResult
	require.NoError(t, db.First(&resultAfterReduce).Error)
	require.Positive(t, resultAfterReduce.PagesDone, "the Reduce stage must apply pages")

	var result types.WikiIngestResult
	require.NoError(t, db.First(&result).Error)
	require.Equal(t, "completed", result.Status)

	var pending int64
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("task_type = ?", wikiTaskType).Count(&pending).Error)
	require.Zero(t, pending)
}
