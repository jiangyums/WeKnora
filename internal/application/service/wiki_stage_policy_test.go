package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A service keeps the stage settings it was constructed with: later changes
// to the process environment must not silently re-tune a running worker.
func TestWikiStagePolicySnapshotsEnvironmentAtConstruction(t *testing.T) {
	t.Setenv(wikiStageMapTimeoutEnv, "11m")
	t.Setenv(wikiStageTaxonomyTimeoutEnv, "13m")
	t.Setenv(wikiStageReduceTimeoutEnv, "17m")
	t.Setenv(wikiStageHandoffEnv, "strict")
	t.Setenv(wikiTaxonomyParallelEnv, "5")
	t.Setenv("WEKNORA_WIKI_MAP_DEGRADE_FAIL_RATIO", "20")

	policy := NewWikiStagePolicyFromEnv()
	require.Equal(t, 11*time.Minute, policy.MapTimeout)
	require.Equal(t, 13*time.Minute, policy.TaxonomyTimeout)
	require.Equal(t, 17*time.Minute, policy.ReduceTimeout)
	require.True(t, policy.Handoff)
	require.Equal(t, 5, policy.TaxonomyParallel)
	require.Equal(t, 20.0, policy.MapDegradeFailRatio)

	t.Setenv(wikiStageMapTimeoutEnv, "1m")
	t.Setenv(wikiStageTaxonomyTimeoutEnv, "1m")
	t.Setenv(wikiStageReduceTimeoutEnv, "1m")
	t.Setenv(wikiStageHandoffEnv, "")
	t.Setenv(wikiTaxonomyParallelEnv, "1")
	t.Setenv("WEKNORA_WIKI_MAP_DEGRADE_FAIL_RATIO", "0")

	require.Equal(t, 11*time.Minute, policy.mapTimeout())
	require.Equal(t, 13*time.Minute, policy.taxonomyTimeout())
	require.Equal(t, 17*time.Minute, policy.reduceTimeout())
	require.True(t, policy.handoffEnabled())
	require.Equal(t, 5, policy.taxonomyParallelLimit())
	require.Equal(t, 20.0, policy.mapDegradeFailRatio())
}

// Services assembled as struct literals in tests carry no snapshot; they must
// keep resolving the stage settings from the environment per call.
func TestWikiStagePolicyNilFallsBackToEnvironment(t *testing.T) {
	t.Setenv(wikiStageHandoffEnv, "strict")
	t.Setenv(wikiStageMapTimeoutEnv, "9m")

	var policy *WikiStagePolicy
	require.True(t, policy.handoffEnabled())
	require.Equal(t, 9*time.Minute, policy.mapTimeout())

	svc := &wikiIngestService{}
	require.True(t, svc.stageHandoffEnabled())
	require.Equal(t, 9*time.Minute, svc.stageMapTimeout())
}
