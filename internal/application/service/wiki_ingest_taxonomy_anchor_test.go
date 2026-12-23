package service

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/types"
)

// The batch-level taxonomy cache is stored under one document's identity, so
// the anchor must depend only on the batch membership: the same documents must
// resolve to the same anchor regardless of which document triggered the
// delivery or in which order their pending ops were claimed.
func TestWikiTaxonomyCheckpointAnchorIsStableAcrossDeliveries(t *testing.T) {
	cpA, cpB := &wikiStageCheckpoint{}, &wikiStageCheckpoint{}

	first := &wikiProgressBatch{claims: map[int64]types.WikiProgressClaim{
		1: {PendingOpID: 1, KnowledgeID: "doc-b", Op: WikiOpIngest},
		2: {PendingOpID: 2, KnowledgeID: "doc-a", Op: WikiOpIngest},
	}}
	firstCtx := &WikiBatchContext{stageCheckpoints: map[int64]*wikiStageCheckpoint{1: cpA, 2: cpB}}
	require.Same(t, cpB, first.taxonomyCheckpoint(firstCtx))

	// Same documents, claimed in the opposite order with different row ids.
	second := &wikiProgressBatch{claims: map[int64]types.WikiProgressClaim{
		7: {PendingOpID: 7, KnowledgeID: "doc-a", Op: WikiOpIngest},
		9: {PendingOpID: 9, KnowledgeID: "doc-b", Op: WikiOpIngest},
	}}
	secondCtx := &WikiBatchContext{stageCheckpoints: map[int64]*wikiStageCheckpoint{7: cpB, 9: cpA}}
	require.Same(t, cpB, second.taxonomyCheckpoint(secondCtx))
}

// Only ingest ops own a directory plan; a retract-only batch has no anchor and
// plans nothing.
func TestWikiTaxonomyCheckpointIgnoresRetractOps(t *testing.T) {
	cp := &wikiStageCheckpoint{}
	b := &wikiProgressBatch{claims: map[int64]types.WikiProgressClaim{
		1: {PendingOpID: 1, KnowledgeID: "doc-a", Op: WikiOpRetract},
	}}
	ctx := &WikiBatchContext{stageCheckpoints: map[int64]*wikiStageCheckpoint{1: cp}}
	require.Nil(t, b.taxonomyCheckpoint(ctx))

	var nilBatch *wikiProgressBatch
	require.Nil(t, nilBatch.taxonomyCheckpoint(ctx))
	require.Nil(t, nilBatch.taxonomyCheckpoint(nil))
}
