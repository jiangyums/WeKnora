package repository

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// prepareWikiFinalSlot 保存已完成的页面回执，计数用于区分最后一个子任务和并行子任务。
func prepareWikiFinalSlot(t *testing.T, db *gorm.DB, count int) types.WikiProgressClaim {
	t.Helper()
	claim := seedWikiProgressClaim(t, db, "final-slot-doc")
	require.NoError(t, db.Table("knowledges").Where("id = ?", claim.KnowledgeID).
		Update("pending_subtasks_count", count).Error)
	saveWikiProgressPlan(t, db, claim, "entity/final-slot")
	require.NoError(t, wikiProgressRepo(t, db).CompleteWikiPageNoop(
		context.Background(), wikiProgressCommit(claim, "entity/final-slot"),
	))
	return claim
}

func assertWikiFinalSlot(
	t *testing.T, db *gorm.DB, claim types.WikiProgressClaim, count int, status string, queued int64,
) {
	t.Helper()
	var state struct {
		ParseStatus          string
		PendingSubtasksCount int
	}
	require.NoError(t, db.Table("knowledges").Where("id = ?", claim.KnowledgeID).Take(&state).Error)
	require.Equal(t, count, state.PendingSubtasksCount)
	require.Equal(t, status, state.ParseStatus)
	var rows int64
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id = ?", claim.PendingOpID).Count(&rows).Error)
	require.Equal(t, queued, rows)
}

// TestWikiProgressSettlementPromotesFinalSlot 同时检查计数和终态，不能把队列清空视为文档成功。
func TestWikiProgressSettlementPromotesFinalSlot(t *testing.T) {
	for _, discard := range []bool{false, true} {
		name := "completed_pages"
		if discard {
			name = "terminal_discard"
		}
		t.Run(name, func(t *testing.T) {
			forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
				claim := prepareWikiFinalSlot(t, db, 1)
				settled, err := wikiProgressRepo(t, db).SettleWikiIngestClaim(
					context.Background(), claim, true, discard,
				)
				require.NoError(t, err)
				require.True(t, settled)
				assertWikiFinalSlot(t, db, claim, 0, types.ParseStatusCompleted, 0)
			})
		})
	}
}

// TestWikiProgressRetryNewOpOwnsFreshSlot: a manual /wiki/retry keeps the
// parse attempt and pending_subtasks_count+1 but enqueues a fresh op. The slot
// identity therefore names the op (wiki:<id>), not the attempt: the retried
// claim must be able to drain its own slot instead of colliding with the
// archived one and leaving the document stuck in "finalizing".
func TestWikiProgressRetryNewOpOwnsFreshSlot(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := prepareWikiFinalSlot(t, db, 2)
		repo := wikiProgressRepo(t, db)
		settled, err := repo.SettleWikiIngestClaim(context.Background(), claim, true, false)
		require.NoError(t, err)
		require.True(t, settled)
		assertWikiFinalSlot(t, db, claim, 1, types.ParseStatusFinalizing, 0)

		retry := &types.TaskPendingOp{
			TenantID: claim.TenantID, TaskType: types.TypeWikiIngest,
			Scope: types.TaskScopeKnowledgeBase, ScopeID: claim.KnowledgeBaseID,
			DedupKey: claim.KnowledgeID, Op: "ingest",
			Payload: json.RawMessage(`{"attempt":3}`), EnqueuedAt: time.Now(),
		}
		queue := NewTaskPendingOpsRepository(db)
		require.NoError(t, queue.Enqueue(context.Background(), retry))
		rows, err := queue.ClaimBatch(
			context.Background(), types.TypeWikiIngest, types.TaskScopeKnowledgeBase,
			claim.KnowledgeBaseID, 1, time.Now().Add(-time.Hour),
		)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		next := types.WikiProgressClaim{
			PendingOpID: retry.ID, Epoch: rows[0].ClaimEpoch,
			TenantID: claim.TenantID, KnowledgeBaseID: claim.KnowledgeBaseID,
			KnowledgeID: claim.KnowledgeID, Op: "ingest", Attempt: 3, SourceAttempt: 3,
		}
		saveWikiProgressPlan(t, db, next, "entity/final-slot")
		require.NoError(t, wikiProgressRepo(t, db).CompleteWikiPageNoop(
			context.Background(), wikiProgressCommit(next, "entity/final-slot"),
		))

		settled, err = repo.SettleWikiIngestClaim(context.Background(), next, true, false)
		require.NoError(t, err)
		require.True(t, settled)
		assertWikiFinalSlot(t, db, next, 0, types.ParseStatusCompleted, 0)
	})
}

func TestWikiProgressSettlementPreservesOtherSubtasks(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := prepareWikiFinalSlot(t, db, 2)
		settled, err := wikiProgressRepo(t, db).SettleWikiIngestClaim(context.Background(), claim, true, false)
		require.NoError(t, err)
		require.True(t, settled)
		assertWikiFinalSlot(t, db, claim, 1, types.ParseStatusFinalizing, 0)
	})
}

func TestWikiProgressSettlementConcurrentFinalSlotOnce(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := prepareWikiFinalSlot(t, db, 1)
		repo := wikiProgressRepo(t, db)
		type result struct {
			settled bool
			err     error
		}
		const workers = 8
		results := make(chan result, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				settled, err := repo.SettleWikiIngestClaim(context.Background(), claim, true, false)
				results <- result{settled: settled, err: err}
			}()
		}
		close(start)
		wg.Wait()
		close(results)
		winners := 0
		for got := range results {
			require.NoError(t, got.err)
			if got.settled {
				winners++
			}
		}
		require.Equal(t, 1, winners)
		assertWikiFinalSlot(t, db, claim, 0, types.ParseStatusCompleted, 0)
		settled, err := repo.SettleWikiIngestClaim(context.Background(), claim, true, false)
		require.NoError(t, err)
		require.False(t, settled)
		assertWikiFinalSlot(t, db, claim, 0, types.ParseStatusCompleted, 0)
	})
}

// TestWikiProgressSettlementPromotionFailureRollsBack 在第二条 UPDATE 注入故障，验证扣减与消费一起回滚。
func TestWikiProgressSettlementPromotionFailureRollsBack(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := prepareWikiFinalSlot(t, db, 1)
		repo := wikiProgressRepo(t, db)
		const callback = "wiki_final_slot_promotion_failure"
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
			values, ok := tx.Statement.Dest.(map[string]interface{})
			// The promotion UPDATE is the one that stamps processed_at; the
			// decrement-only UPDATE leaves it out. Detect on that (parse_status
			// is now a CASE expression, not a literal Completed constant).
			if ok {
				if _, isPromotion := values["processed_at"]; isPromotion {
					_ = tx.AddError(errors.New("synthetic promotion failure"))
				}
			}
		}))
		t.Cleanup(func() { _ = db.Callback().Update().Remove(callback) })
		settled, err := repo.SettleWikiIngestClaim(context.Background(), claim, true, false)
		require.ErrorContains(t, err, "synthetic promotion failure")
		require.False(t, settled)
		assertWikiFinalSlot(t, db, claim, 1, types.ParseStatusFinalizing, 1)
		state, err := repo.LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		require.Len(t, state.Pages, 1)
		require.True(t, state.Pages[0].Applied && state.Pages[0].EffectsDone)

		require.NoError(t, db.Callback().Update().Remove(callback))
		settled, err = repo.SettleWikiIngestClaim(context.Background(), claim, true, false)
		require.NoError(t, err)
		require.True(t, settled)
		assertWikiFinalSlot(t, db, claim, 0, types.ParseStatusCompleted, 0)
	})
}

// TestWikiProgressTerminalFailureMarksDocumentFailed 终态失败不能显示为已完成：
// 死信结算必须把刚晋升的文档改回 failed 并带上失败原因。
func TestWikiProgressTerminalFailureMarksDocumentFailed(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := prepareWikiFinalSlot(t, db, 1)
		require.NoError(t, db.Create(&types.WikiIngestResult{
			KnowledgeID: claim.KnowledgeID, TenantID: claim.TenantID,
			KnowledgeBaseID: claim.KnowledgeBaseID, SourceAttempt: claim.SourceAttempt,
			PendingOpID: claim.PendingOpID, Status: "running", Attempts: 1,
		}).Error)
		settled, err := wikiProgressRepo(t, db).FailWikiIngestClaim(
			context.Background(), claim, "Wiki retry limit reached during planning", nil,
		)
		require.NoError(t, err)
		require.True(t, settled)
		var state struct {
			ParseStatus  string
			ErrorMessage string
			Count        int
		}
		require.NoError(t, db.Table("knowledges").
			Select("parse_status, error_message, pending_subtasks_count AS count").
			Where("id = ?", claim.KnowledgeID).Take(&state).Error)
		require.Equal(t, types.ParseStatusFailed, state.ParseStatus)
		require.Contains(t, state.ErrorMessage, "Wiki retry limit")
		require.Equal(t, 0, state.Count)
	})
}

// TestEnrichmentFailureMarkerPromotesFailedDialects 在 SQLite 与真实 PostgreSQL
// 上跑同一事务语义：带 EnrichmentFailurePrefix 的失败标记在最后一次晋升时把
// 文档改为 failed 并保留原因；晋升后计数归零。
func TestEnrichmentFailureMarkerPromotesFailedDialects(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		ctx := context.Background()
		const id = "doc-enrich"
		require.NoError(t, db.Exec("INSERT INTO knowledges (id, tenant_id, knowledge_base_id, "+
			"parse_status, pending_subtasks_count) VALUES (?, 1, 'kb', 'processing', 0)", id).Error)
		repo := NewKnowledgeRepository(db).(*knowledgeRepository)
		// Marker is written while the row is still processing (e.g. multimodal
		// failing before the finalizing handoff).
		require.True(t, repo.RecordSubtaskFailure(ctx, id, "summary: model returned empty output"))
		transitioned, err := repo.SetFinalizing(ctx, id, 0, 0)
		require.NoError(t, err)
		require.True(t, transitioned)
		_, promoted, err := repo.FinalizeSubtask(ctx, id, 0)
		require.NoError(t, err)
		require.True(t, promoted)

		var got struct {
			ParseStatus  string
			ErrorMessage string
			Count        int
		}
		require.NoError(t, db.Raw("SELECT parse_status, error_message, "+
			"pending_subtasks_count AS count FROM knowledges WHERE id = ?", id).Scan(&got).Error)
		require.Equal(t, types.ParseStatusFailed, got.ParseStatus)
		require.Equal(t,
			types.EnrichmentFailurePrefix+"summary: model returned empty output", got.ErrorMessage)
		require.Equal(t, 0, got.Count)
	})
}
