package service

import (
	"context"
	"fmt"
	"time"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
)

// The helpers in this file keep the batch driver free of scattered
// "if progress != nil" guards around the durable-progress calls. Every helper
// is safe on a nil *wikiProgressBatch and reproduces the legacy (non-durable)
// behaviour: no restored plans, no taxonomy skip, no checkpoint and no
// persistence.

// mapRoundStatus reports whether this round ran Map for any op and which
// ingest ops were restored from a frozen plan.
func (b *wikiProgressBatch) mapRoundStatus(ops []WikiPendingOp) (bool, []WikiPendingOp) {
	if b == nil {
		return false, nil
	}
	ranMap := false
	var restored []WikiPendingOp
	for _, op := range ops {
		if !b.restored(op) {
			ranMap = true
			continue
		}
		if op.Op == WikiOpIngest {
			restored = append(restored, op)
		}
	}
	return ranMap, restored
}

// taxonomyWork reports whether this round ran Map for an ingest op and
// whether any ingest op still needs directory planning.
func (b *wikiProgressBatch) taxonomyWork(ops []WikiPendingOp) (bool, bool) {
	if b == nil {
		return false, false
	}
	ranIngestMap, needsTaxonomy := false, false
	for _, op := range ops {
		if op.Op != WikiOpIngest {
			continue
		}
		if !b.restored(op) {
			ranIngestMap = true
			needsTaxonomy = true
			continue
		}
		state := b.states[op.dbID]
		if state == nil || state.Plan == nil {
			needsTaxonomy = true
			continue
		}
		if plan, err := decodeWikiDurablePlan(state); err != nil || !plan.TaxonomyDone {
			needsTaxonomy = true
		}
	}
	return ranIngestMap, needsTaxonomy
}

// taxonomyDivisor returns how much of the remaining delivery budget the
// planner may use. A durable round that skipped Map hands the planner the
// whole remainder; otherwise the planner shares the delivery with Reduce.
func (b *wikiProgressBatch) taxonomyDivisor(roundRanMap bool, ops []WikiPendingOp) int {
	if b != nil && len(ops) > 0 && !roundRanMap {
		return 1
	}
	return 3
}

// deferredLock reports whether the batch deferred a busy slug lock, in which
// case the follow-up waits for the lock to clear.
func (b *wikiProgressBatch) deferredLock() bool {
	return b != nil && b.lockDeferred
}

// releaseForHandoff releases the round's claims at a stage boundary. With
// durable progress the claim generations are retried; the legacy path releases
// the peeked rows directly.
func (s *wikiIngestService) releaseForHandoff(
	ctx context.Context,
	stage string,
	progress *wikiProgressBatch,
	ops []WikiPendingOp,
	peekedIDs []int64,
) error {
	if progress != nil {
		if err := progress.retry(ctx, ops); err != nil {
			return fmt.Errorf("wiki ingest: %s stage handoff: %w", stage, err)
		}
		return nil
	}
	if err := s.pendingRepo.ReleaseByIDs(ctx, peekedIDs); err != nil {
		return fmt.Errorf("wiki ingest: %s stage handoff release: %w", stage, err)
	}
	return nil
}

// wikiHandoffState carries the batch-driver counters a stage handoff updates,
// so the handoff can live outside the 1200-line ProcessWikiIngest body.
type wikiHandoffState struct {
	exitStatus        *string
	claimsSettled     *bool
	followUpScheduled *bool
}

// handoffStage ends the delivery at a stage boundary: it releases the round's
// claims, schedules the follow-up that resumes the next stage from the durable
// checkpoints, and records the handoff exit status. Only called when the stage
// handoff switch is on; the default shares one delivery across stages.
func (s *wikiIngestService) handoffStage(
	ctx context.Context,
	stage string,
	payload *WikiIngestPayload,
	progress *wikiProgressBatch,
	pendingOps []WikiPendingOp,
	peekedIDs []int64,
	batchSize, maxInflight int,
	rateLimited bool,
	state wikiHandoffState,
) error {
	releaseCtx, cancelRelease := wikiIngestCleanupContext(ctx)
	defer cancelRelease()
	if err := s.releaseForHandoff(releaseCtx, stage, progress, pendingOps, peekedIDs); err != nil {
		*state.exitStatus = "stage_handoff_failed"
		return err
	}
	*state.claimsSettled = true
	followCtx, cancelFollow := wikiIngestCleanupContext(ctx)
	payload.KnowledgeID = ""
	*state.followUpScheduled = s.scheduleFollowUp(followCtx, *payload,
		resolveFollowUpDelay(progress, rateLimited), batchSize, maxInflight, rateLimited)
	cancelFollow()
	*state.exitStatus = "stage_" + stage + "_handoff"
	logger.Infof(ctx, "wiki ingest: finished %s stage for KB %s (rows=%d); handing off to the next delivery",
		stage, payload.KnowledgeBaseID, len(pendingOps))
	return nil
}

// resolveFollowUpDelay picks the pacing delay for the next follow-up: the
// normal delay, a shorter one when a slug lock was deferred (the busy page
// becomes claimable again quickly), and the long rate-limit backoff when an
// upstream 429 tripped.
func resolveFollowUpDelay(progress *wikiProgressBatch, rateLimited bool) time.Duration {
	if rateLimited {
		return wikiRateLimitBackoff
	}
	if progress.deferredLock() {
		return 30 * time.Second
	}
	return wikiFollowUpDelay
}

// runTaxonomyStage plans the directory tree once for the whole batch before
// Reduce and freezes the mapping into the durable plan. Each chunk is
// checkpointed and gets its own call allowance, so a batch too large for one
// delivery accumulates planned folders across retries instead of restarting at
// chunk 1. When a round ran no Map and every document's plan already carries
// its folder mapping, the whole pass is skipped: Reduce reads the mapping from
// the plan instead.
func (s *wikiIngestService) runTaxonomyStage(
	ctx context.Context,
	payload WikiIngestPayload,
	progress *wikiProgressBatch,
	kb *types.KnowledgeBase,
	chatModel chat.Chat,
	lang string,
	batchCtx *WikiBatchContext,
	pendingOps, restoredIngestOps []WikiPendingOp,
	docResults []*docIngestResult,
	slugUpdates map[string][]SlugUpdate,
	roundRanMap bool,
) {
	taxonomyCtx := ctx
	if progress != nil {
		var contributors []types.WikiProgressClaim
		for _, doc := range docResults {
			contributors = append(contributors, progress.claims[progress.canonical[doc.KnowledgeID].dbID])
		}
		taxonomyCtx = progress.meter(ctx, contributors...)
		progress.stage = "saving the document plan"
	}
	// Directory suggestions are optional. Otherwise the planner shares this
	// delivery with Reduce and is capped to a share of the remaining time, so a
	// stalled planner can never prevent the Map outputs already produced from
	// being committed as pages.
	skipTaxonomy := !roundRanMap && progress.taxonomyDoneEverywhere(pendingOps)
	if !skipTaxonomy {
		var stopTaxonomy context.CancelFunc
		if s.stageHandoffEnabled() {
			// A handoff delivery owns its stage: give Taxonomy its own budget so
			// the planner cannot eat the delivery Reduce later needs (Reduce runs
			// in its own delivery).
			taxonomyCtx, stopTaxonomy = wikiPhaseContext(taxonomyCtx, s.stageTaxonomyTimeout(), 1)
		} else {
			taxonomyDivisor := progress.taxonomyDivisor(roundRanMap, pendingOps)
			taxonomyCtx, stopTaxonomy = wikiPhaseContext(taxonomyCtx, wikiTaxonomyPhaseMax, taxonomyDivisor)
		}
		taxonomyCp := progress.taxonomyCheckpoint(batchCtx)
		taxonomyUpdates := progress.taxonomyUpdates(ctx, restoredIngestOps, slugUpdates)
		plan, taxonomyComplete := s.planBatchTaxonomy(taxonomyCtx, chatModel, kb, taxonomyUpdates, lang, taxonomyCp)
		taxonomyCp.Flush()
		stopTaxonomy()
		batchCtx.PlannedFolderID = s.resolvePlannedFolders(ctx, kb, plan)
		progress.persistPlannedTaxonomy(ctx, pendingOps, batchCtx.PlannedFolderID, taxonomyComplete)
	} else {
		logger.Infof(ctx, "wiki ingest: directory plan already complete for KB %s; skipping taxonomy", payload.KnowledgeBaseID)
	}
}
