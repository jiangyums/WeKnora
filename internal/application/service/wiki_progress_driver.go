package service

import (
	"context"
	"fmt"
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
