package repository

import (
	"context"
	"strconv"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFinalizeSubtaskSlotReleasesEachSlotOnce is the regression guard for the
// "document completed while a sibling subtask was still running" incident: a
// subtask whose handler returned success during a graceful shutdown drained
// its slot, then asynq redelivered the task and the same handler drained a
// second time, stealing the slot of a still-running sibling (the Wiki build).
// With a named slot, the duplicate release must be a no-op.
func TestFinalizeSubtaskSlotReleasesEachSlotOnce(t *testing.T) {
	db := setupKnowledgeTestDB(t)
	require.NoError(t, db.AutoMigrate(&types.KnowledgeSubtaskSlot{}))
	repo := NewKnowledgeRepository(db)
	ctx := context.Background()

	id := insertProcessingKnowledge(t, db)
	seeded, err := repo.SetFinalizing(ctx, id, 3, 0)
	require.NoError(t, err)
	require.True(t, seeded)

	release := func(slot string) (int, bool) {
		count, promoted, err := repo.(interface {
			FinalizeSubtaskSlot(context.Context, string, int, string) (int, bool, error)
		}).FinalizeSubtaskSlot(ctx, id, 0, slot)
		require.NoError(t, err)
		return count, promoted
	}

	count, promoted := release("graph_batch[0]")
	assert.Equal(t, 2, count)
	assert.False(t, promoted)

	// Same slot again: a redelivered task must not steal another slot.
	count, promoted = release("graph_batch[0]")
	assert.Equal(t, 2, count)
	assert.False(t, promoted)

	count, promoted = release("graph_batch[1]")
	assert.Equal(t, 1, count)
	assert.False(t, promoted)

	// The last named slot promotes only once every slot has drained.
	count, promoted = release("wiki:9")
	assert.Equal(t, 0, count)
	assert.True(t, promoted)
	status, got := reloadKnowledgeRow(t, db, id)
	assert.Equal(t, types.ParseStatusCompleted, status)
	assert.Equal(t, 0, got)
}

// TestFinalizeSubtaskKeepsUnkeyedSemantics: callers that do not name a slot
// (older payloads, repository tests, the unclaimed drain) keep the original
// decrement-every-call behaviour.
func TestFinalizeSubtaskKeepsUnkeyedSemantics(t *testing.T) {
	db := setupKnowledgeTestDB(t)
	require.NoError(t, db.AutoMigrate(&types.KnowledgeSubtaskSlot{}))
	repo := NewKnowledgeRepository(db)
	ctx := context.Background()

	id := insertProcessingKnowledge(t, db)
	seeded, err := repo.SetFinalizing(ctx, id, 2, 0)
	require.NoError(t, err)
	require.True(t, seeded)

	count, promoted, err := repo.FinalizeSubtask(ctx, id, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	assert.False(t, promoted)

	count, promoted, err = repo.FinalizeSubtask(ctx, id, 0)
	require.NoError(t, err)
	assert.Equal(t, 0, count)
	assert.True(t, promoted)

	var slots int64
	require.NoError(t, db.Model(&types.KnowledgeSubtaskSlot{}).Where("knowledge_id = ?", id).Count(&slots).Error)
	assert.Zero(t, slots, "the unkeyed path never writes slot receipts")
}

// TestSetFinalizingClearsPreviousAttemptSlots: slot receipts belong to one
// attempt. A reparse seeds a fresh counter, and stale rows from the previous
// attempt must not keep a same-named slot from draining in the new attempt.
func TestSetFinalizingClearsPreviousAttemptSlots(t *testing.T) {
	db := setupKnowledgeTestDB(t)
	require.NoError(t, db.AutoMigrate(&types.KnowledgeSubtaskSlot{}, &types.TaskPendingOp{}))
	repo := NewKnowledgeRepository(db)
	ctx := context.Background()
	seedAttempt := func(id string, attempt int) {
		require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
			KnowledgeID: id, Attempt: attempt, SpanID: "span-" + strconv.Itoa(attempt),
			Name: "knowledge_processing", Kind: types.SpanKindRoot, Status: types.SpanStatusRunning,
		}).Error)
	}

	id := insertProcessingKnowledge(t, db)
	seedAttempt(id, 1)
	seeded, err := repo.SetFinalizing(ctx, id, 1, 1)
	require.NoError(t, err)
	require.True(t, seeded)
	require.NoError(t, db.Create(&types.KnowledgeSubtaskSlot{
		KnowledgeID: id, Attempt: 1, SlotKey: "summary",
	}).Error)
	require.NoError(t, db.Model(&types.Knowledge{}).Where("id = ?", id).
		Update("parse_status", types.ParseStatusProcessing).Error)

	seedAttempt(id, 2)
	seeded, err = repo.SetFinalizing(ctx, id, 1, 2)
	require.NoError(t, err)
	require.True(t, seeded)

	var remaining int64
	require.NoError(t, db.Model(&types.KnowledgeSubtaskSlot{}).
		Where("knowledge_id = ? AND attempt = ?", id, 1).Count(&remaining).Error)
	assert.Zero(t, remaining, "old attempt receipts are dropped when a new attempt seeds")

	release, ok := repo.(interface {
		FinalizeSubtaskSlot(context.Context, string, int, string) (int, bool, error)
	})
	require.True(t, ok)
	count, promoted, err := release.FinalizeSubtaskSlot(ctx, id, 2, "summary")
	require.NoError(t, err)
	assert.Equal(t, 0, count)
	assert.True(t, promoted)
}
