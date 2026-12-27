package types

import (
	"strconv"
	"time"
)

// KnowledgeSubtaskSlot records that one post-process subtask slot of a
// knowledge attempt has already been released. It is the durable identity of a
// drain: the parent's pending_subtasks_count is only decremented when the
// (knowledge_id, attempt, slot_key) row is inserted in the same transaction,
// so a handler that runs twice for the same slot (an asynq redelivery, or a
// cancellation misread as success) cannot release another subtask's slot and
// promote the document while real work is still unfinished.
type KnowledgeSubtaskSlot struct {
	KnowledgeID string    `gorm:"column:knowledge_id;primaryKey;type:varchar(128)"`
	Attempt     int       `gorm:"column:attempt;primaryKey"`
	SlotKey     string    `gorm:"column:slot_key;primaryKey;type:varchar(128)"`
	CreatedAt   time.Time `gorm:"column:created_at"`
}

// TableName binds KnowledgeSubtaskSlot to the knowledge_subtask_slots table.
func (KnowledgeSubtaskSlot) TableName() string { return "knowledge_subtask_slots" }

// WikiSubtaskSlotKey is the finalizing-slot identity of one Wiki ingest
// operation. The key is per pending-op row, not per attempt: a manual
// /wiki/retry keeps the attempt but enqueues a fresh op that owns a fresh
// slot, so the retried settlement must not collide with the archived one.
func WikiSubtaskSlotKey(pendingOpID int64) string {
	return "wiki:" + strconv.FormatInt(pendingOpID, 10)
}
