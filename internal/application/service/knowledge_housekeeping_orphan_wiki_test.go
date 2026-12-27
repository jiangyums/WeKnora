package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// seedOrphanWikiDoc writes a knowledge row owned by tenant 1 / kb "kb" so the
// housekeeping join (id, tenant_id, knowledge_base_id) can find it.
func seedOrphanWikiDoc(t *testing.T, db *gorm.DB, id, status string) {
	t.Helper()
	require.NoError(t, db.Exec(
		`INSERT INTO knowledges (id, tenant_id, knowledge_base_id, parse_status, updated_at)
		 VALUES (?, 1, 'kb', ?, ?)`, id, status, time.Now().UTC()).Error)
}

// seedOrphanWikiOp inserts a wiki ingest pending op with the requested age.
// claimedAt nil leaves the op unclaimed.
func seedOrphanWikiOp(t *testing.T, db *gorm.DB, knowledgeID string, enqueuedAt time.Time, claimedAt *time.Time) int64 {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"op": "ingest", "knowledge_id": knowledgeID, "attempt": 1,
	})
	require.NoError(t, err)
	op := &types.TaskPendingOp{
		TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope,
		ScopeID: "kb", Op: WikiOpIngest, DedupKey: knowledgeID,
		Payload: payload, EnqueuedAt: enqueuedAt, ClaimedAt: claimedAt,
	}
	require.NoError(t, db.Create(op).Error)
	return op.ID
}

func TestHousekeepingReapsOrphanWikiOpsOnTerminalDocuments(t *testing.T) {
	ctx := context.Background()
	old := time.Now().UTC().Add(-3 * wikiClaimLifetime())
	fresh := time.Now().UTC().Add(-time.Minute)

	t.Run("stale claimed op on completed doc is archived and its result closed", func(t *testing.T) {
		db := setupHousekeepingDB(t)
		require.NoError(t, db.AutoMigrate(&types.TaskDeadLetter{}, &types.WikiIngestResult{}))
		seedOrphanWikiDoc(t, db, "done", types.ParseStatusCompleted)
		opID := seedOrphanWikiOp(t, db, "done", old, &old)
		require.NoError(t, db.Create(&types.WikiIngestResult{
			KnowledgeID: "done", TenantID: 1, KnowledgeBaseID: "kb",
			SourceAttempt: 1, PendingOpID: opID, Status: "running", Attempts: 1,
		}).Error)

		newHousekeepingSvcForTest(db).reapOrphanWikiOps(ctx)

		var ops int64
		require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id = ?", opID).Count(&ops).Error)
		assert.Zero(t, ops, "the unreachable op must be deleted from the queue")

		var letter types.TaskDeadLetter
		require.NoError(t, db.Where("related_id = ?", "done").Take(&letter).Error)
		assert.Equal(t, wikiTaskType, letter.TaskType)
		assert.Equal(t, wikiTaskScope, letter.Scope)
		assert.Equal(t, "kb", letter.ScopeID)
		assert.Equal(t, wikiOrphanReason, letter.LastError)

		var result types.WikiIngestResult
		require.NoError(t, db.Where("knowledge_id = ?", "done").Take(&result).Error)
		assert.Equal(t, "failed", result.Status)
		assert.Equal(t, wikiOrphanReason, result.LastError)
		require.NotNil(t, result.DeadLetterID)
		assert.Equal(t, letter.ID, *result.DeadLetterID)
	})

	t.Run("old unclaimed op on completed doc is reaped too", func(t *testing.T) {
		db := setupHousekeepingDB(t)
		require.NoError(t, db.AutoMigrate(&types.TaskDeadLetter{}, &types.WikiIngestResult{}))
		seedOrphanWikiDoc(t, db, "done", types.ParseStatusCompleted)
		opID := seedOrphanWikiOp(t, db, "done", old, nil)

		newHousekeepingSvcForTest(db).reapOrphanWikiOps(ctx)

		var ops int64
		require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id = ?", opID).Count(&ops).Error)
		assert.Zero(t, ops)
		var letters int64
		require.NoError(t, db.Model(&types.TaskDeadLetter{}).Where("related_id = ?", "done").Count(&letters).Error)
		assert.EqualValues(t, 1, letters)
	})

	t.Run("in-flight or fresh ops survive", func(t *testing.T) {
		db := setupHousekeepingDB(t)
		require.NoError(t, db.AutoMigrate(&types.TaskDeadLetter{}, &types.WikiIngestResult{}))
		// The document is still finalizing: a stale claim is reclaimable
		// work, not an orphan.
		seedOrphanWikiDoc(t, db, "building", types.ParseStatusFinalizing)
		buildingOp := seedOrphanWikiOp(t, db, "building", old, &old)
		// Completed doc, but a live worker holds a fresh claim.
		seedOrphanWikiDoc(t, db, "busy", types.ParseStatusCompleted)
		busyOp := seedOrphanWikiOp(t, db, "busy", fresh, &fresh)
		// Completed doc with a freshly queued op: the worker will settle it.
		seedOrphanWikiDoc(t, db, "queued", types.ParseStatusCompleted)
		queuedOp := seedOrphanWikiOp(t, db, "queued", fresh, nil)

		newHousekeepingSvcForTest(db).reapOrphanWikiOps(ctx)

		for _, id := range []int64{buildingOp, busyOp, queuedOp} {
			var count int64
			require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id = ?", id).Count(&count).Error)
			assert.EqualValues(t, 1, count, "op %d must not be reaped", id)
		}
	})

	t.Run("cancelled doc loses the op without a retryable dead letter", func(t *testing.T) {
		db := setupHousekeepingDB(t)
		require.NoError(t, db.AutoMigrate(&types.TaskDeadLetter{}, &types.WikiIngestResult{}))
		seedOrphanWikiDoc(t, db, "gone", types.ParseStatusCancelled)
		opID := seedOrphanWikiOp(t, db, "gone", old, &old)

		newHousekeepingSvcForTest(db).reapOrphanWikiOps(ctx)

		var ops int64
		require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id = ?", opID).Count(&ops).Error)
		assert.Zero(t, ops)
		var letters int64
		require.NoError(t, db.Model(&types.TaskDeadLetter{}).Where("related_id = ?", "gone").Count(&letters).Error)
		assert.Zero(t, letters, "a cancelled document cannot be wiki-retried")
	})
}
