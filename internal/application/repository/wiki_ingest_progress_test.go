package repository

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// wikiProgressTestDB 涓烘瘡涓満鏅垱寤洪殧绂绘暟鎹簱/妯″紡锛屼笉璇诲彇搴旂敤鎴栧叕鍙哥殑鏁版嵁搴撻厤缃€?func wikiProgressTestDB(t *testing.T, dialect string) *gorm.DB {
	t.Helper()
	config := &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)}
	var db *gorm.DB
	var err error
	if dialect == "postgres" {
		dsn := os.Getenv("WEKNORA_REPOSITORY_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("set WEKNORA_REPOSITORY_TEST_POSTGRES_DSN for isolated PostgreSQL tests")
		}
		admin, openErr := gorm.Open(postgres.Open(dsn), config)
		require.NoError(t, openErr)
		adminSQL, openErr := admin.DB()
		require.NoError(t, openErr)
		schema := "wiki_progress_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		require.NoError(t, admin.Exec("CREATE SCHEMA "+schema).Error)
		t.Cleanup(func() {
			require.NoError(t, admin.Exec("DROP SCHEMA "+schema+" CASCADE").Error)
			require.NoError(t, adminSQL.Close())
		})
		separator := " "
		if strings.Contains(dsn, "://") {
			separator = "?"
			if strings.Contains(dsn, "?") {
				separator = "&"
			}
		}
		db, err = gorm.Open(postgres.Open(dsn+separator+"search_path="+schema), config)
	} else {
		dsn := filepath.Join(t.TempDir(), "progress.db") + "?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=on"
		db, err = gorm.Open(sqlite.Open(dsn), config)
	}
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	if dialect == "sqlite" {
		sqlDB.SetMaxOpenConns(1)
	}
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(
		&types.WikiIngestStageCheckpoint{},
		&types.WikiIngestResult{}, &types.TaskDeadLetter{},
		&types.WikiPage{}, &types.WikiPageRevision{},
	))
	require.NoError(t, db.Exec(
		"CREATE TABLE knowledge_processing_spans (knowledge_id VARCHAR(128), attempt INTEGER)",
	).Error)
	if dialect == "postgres" {
		fence, readErr := os.ReadFile(filepath.Join("..", "..", "..", "migrations", "versioned",
			"000140_wiki_source_attempt_fence.up.sql"))
		require.NoError(t, readErr)
		require.NoError(t, db.Exec(string(fence)).Error)
	}
	// 鐢ㄦ渶灏忓綊灞炶〃淇濈暀涓庣湡瀹炴煡璇竴鑷寸殑杞垹闄ゅ瓧娈碉紱鏈す鍏锋病鏈夋ā鍨嬩緵搴斿晢鎴栦笟鍔℃暟鎹€?	timestamp := "TIMESTAMP"
	require.NoError(t, db.Exec("CREATE TABLE tenants (id BIGINT PRIMARY KEY, deleted_at "+timestamp+")").Error)
	require.NoError(t, db.Exec("CREATE TABLE knowledge_bases (id VARCHAR(64) PRIMARY KEY, tenant_id "+
		"BIGINT NOT NULL, deleted_at "+timestamp+")").Error)
	require.NoError(t, db.Exec("CREATE TABLE knowledges (id VARCHAR(128) PRIMARY KEY, tenant_id BIGINT "+
		"NOT NULL, knowledge_base_id VARCHAR(64) NOT NULL, title VARCHAR(255) DEFAULT '', "+
		"file_name VARCHAR(255) DEFAULT '', parse_status VARCHAR(32), "+
		"pending_subtasks_count INTEGER NOT NULL DEFAULT 0, "+
		"error_message TEXT, processed_at "+timestamp+", updated_at "+timestamp+", deleted_at "+timestamp+")").Error)
	require.NoError(t, db.Exec("INSERT INTO tenants (id) VALUES (1), (2)").Error)
	require.NoError(t, db.Exec("INSERT INTO knowledge_bases (id, tenant_id) VALUES ('kb', 1), "+
		"('other-kb', 2)").Error)
	return db
}

// forWikiProgressDialects 瀵圭浉鍚屼簨鍔¤涔夎繍琛?SQLite 涓庢樉寮忓惎鐢ㄧ殑鐪熷疄 PostgreSQL銆?func forWikiProgressDialects(t *testing.T, run func(*testing.T, *gorm.DB)) {
	t.Helper()
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) { run(t, wikiProgressTestDB(t, dialect)) })
	}
}

func seedWikiProgressClaim(t *testing.T, db *gorm.DB, knowledgeID string) types.WikiProgressClaim {
	t.Helper()
	require.NoError(t, db.Exec("INSERT INTO knowledges (id, tenant_id, knowledge_base_id, parse_status, "+
		"pending_subtasks_count) VALUES (?, 1, 'kb', 'finalizing', 2)", knowledgeID).Error)
	op := &types.TaskPendingOp{
		TenantID: 1, TaskType: types.TypeWikiIngest, Scope: types.TaskScopeKnowledgeBase,
		ScopeID: "kb", DedupKey: knowledgeID, Op: "ingest", Payload: json.RawMessage(`{"attempt":3}`),
		EnqueuedAt: time.Now(),
	}
	queue := NewTaskPendingOpsRepository(db)
	require.NoError(t, queue.Enqueue(context.Background(), op))
	rows, err := queue.ClaimBatch(
		context.Background(),
		types.TypeWikiIngest,
		types.TaskScopeKnowledgeBase,
		"kb",
		1,
		time.Now().Add(-time.Hour),
	)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, op.ID, rows[0].ID)
	require.Greater(t, rows[0].ClaimEpoch, int64(0))
	return types.WikiProgressClaim{
		PendingOpID: op.ID, Epoch: rows[0].ClaimEpoch,
		TenantID: 1, KnowledgeBaseID: "kb", KnowledgeID: knowledgeID, Op: "ingest", Attempt: 3, SourceAttempt: 3,
	}
}

func wikiProgressRepo(t *testing.T, db *gorm.DB) interfaces.WikiIngestProgressRepository {
	t.Helper()
	repo, ok := NewTaskPendingOpsRepository(db).(interfaces.WikiIngestProgressRepository)
	require.True(t, ok)
	return repo
}

func saveWikiProgressPlan(t *testing.T, db *gorm.DB, claim types.WikiProgressClaim, slugs ...string) {
	t.Helper()
	state, err := wikiProgressRepo(t, db).SaveWikiIngestPlan(
		context.Background(),
		claim,
		json.RawMessage(`{"version":1,"summary":"synthetic"}`),
		slugs,
	)
	require.NoError(t, err)
	require.Len(t, state.Pages, len(slugs))
}

func wikiProgressCommit(claim types.WikiProgressClaim, slug string) types.WikiPageProgressCommit {
	return types.WikiPageProgressCommit{Claims: []types.WikiProgressClaim{claim}, Slug: slug}
}

func wikiProgressPage(slug string) *types.WikiPage {
	return &types.WikiPage{
		ID: uuid.NewString(), TenantID: 1, KnowledgeBaseID: "kb", Slug: slug,
		Content: "synthetic body", Title: "synthetic", PageType: types.WikiPageTypeEntity,
		Version: 1, OutLinks: types.StringArray{"entity/next"},
	}
}

func TestWikiProgressPlanFreezesFirstPayloadAndSlugs(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		repo := wikiProgressRepo(t, db)
		state, err := repo.LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		require.Nil(t, state.Plan)
		first := json.RawMessage(`{"version":1,"title":"first"}`)
		state, err = repo.SaveWikiIngestPlan(
			context.Background(),
			claim,
			first,
			[]string{"entity/a", "entity/a", "entity/b"},
		)
		require.NoError(t, err)
		require.JSONEq(t, string(first), string(state.Plan.Payload))
		require.Len(t, state.Pages, 2)
		state, err = repo.SaveWikiIngestPlan(
			context.Background(),
			claim,
			json.RawMessage(`{"version":1,"title":"later"}`),
			[]string{"entity/c"},
		)
		require.NoError(t, err)
		require.JSONEq(t, string(first), string(state.Plan.Payload))
		require.Equal(t, []string{"entity/a", "entity/b"}, []string{state.Pages[0].Slug, state.Pages[1].Slug})
		_, err = repo.SaveWikiIngestPlan(context.Background(), claim, json.RawMessage("invalid-json"), nil)
		require.Error(t, err)
	})
}

func TestWikiProgressCreateAndReceiptCommitTogether(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, claim, "entity/a")
		commit := wikiProgressCommit(claim, "entity/a")
		page := wikiProgressPage(commit.Slug)
		ctx := types.WithWikiPageProgressCommit(context.Background(), &commit)
		require.NoError(t, NewWikiPageRepository(db).Create(ctx, page))
		state, err := wikiProgressRepo(t, db).LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		require.True(t, state.Pages[0].Applied)
		require.False(t, state.Pages[0].EffectsDone)
		require.True(t, state.Pages[0].Changed)
		require.Equal(t, page.ID, state.Pages[0].PageID)
		require.Equal(t, 1, state.Pages[0].PageVersion)
		require.Empty(t, state.Pages[0].OldOutLinks)
		require.Equal(t, page.OutLinks, state.Pages[0].NewOutLinks)
		require.ErrorIs(
			t,
			NewWikiPageRepository(db).Create(ctx, wikiProgressPage(commit.Slug)),
			types.ErrWikiProgressAlreadyApplied,
		)
		require.NoError(t, wikiProgressRepo(t, db).FinishWikiPageEffects(context.Background(), commit))
	})
}

func TestWikiProgressReceiptFailureRollsBackPageAndRevision(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		for _, operation := range []string{"create", "revision", "metadata"} {
			t.Run(operation, func(t *testing.T) {
				claim := seedWikiProgressClaim(t, db, "doc-"+operation)
				slug := "entity/" + operation
				saveWikiProgressPlan(t, db, claim, slug)
				page := wikiProgressPage(slug)
				repo := NewWikiPageRepository(db)
				if operation != "create" {
					require.NoError(t, repo.Create(context.Background(), page))
					page.OutLinks = types.StringArray{"entity/replacement"}
					page.Content = "changed body"
				}
				callback := "wiki_progress_receipt_failure"
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
					if tx.Statement.Table == "wiki_ingest_page_progress" {
						_ = tx.AddError(errors.New("injected progress persistence failure"))
					}
				}))
				defer func() { require.NoError(t, db.Callback().Update().Remove(callback)) }()
				commit := wikiProgressCommit(claim, slug)
				ctx := types.WithWikiPageProgressCommit(context.Background(), &commit)
				var err error
				switch operation {
				case "create":
					err = repo.Create(ctx, page)
				case "revision":
					rev := &types.WikiPageRevision{
						ID: uuid.NewString(), PageID: page.ID, Version: 1, Content: "old body",
					}
					err = repo.UpdateWithRevision(ctx, page, rev)
				case "metadata":
					err = repo.UpdateMeta(ctx, page)
				}
				require.ErrorContains(t, err, "injected progress")
				require.Equal(t, 1, page.Version, "浜嬪姟澶辫触涓嶈兘鎶婂唴瀛樼増鏈暀鍦ㄦ湭鎻愪氦鍊?)
				var count int64
				require.NoError(
					t,
					db.Model(&types.WikiPageRevision{}).Where("page_id = ?", page.ID).Count(&count).Error,
				)
				require.Zero(t, count)
				stored, loadErr := repo.GetByID(context.Background(), page.ID)
				if operation == "create" {
					require.ErrorIs(t, loadErr, ErrWikiPageNotFound)
				} else {
					require.NoError(t, loadErr)
					require.Equal(t, "synthetic body", stored.Content)
					require.Equal(t, types.StringArray{"entity/next"}, stored.OutLinks)
					require.Equal(t, 1, stored.Version)
				}
				state, loadErr := wikiProgressRepo(t, db).LoadWikiIngestPlan(context.Background(), claim)
				require.NoError(t, loadErr)
				require.False(t, state.Pages[0].Applied)
			})
		}
	})
}

func TestWikiProgressUpdateRecordsLockedOldLinks(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		for _, operation := range []string{"revision", "metadata"} {
			t.Run(operation, func(t *testing.T) {
				claim := seedWikiProgressClaim(t, db, "doc-"+operation)
				slug := "entity/" + operation
				saveWikiProgressPlan(t, db, claim, slug)
				page := wikiProgressPage(slug)
				repo := NewWikiPageRepository(db)
				require.NoError(t, repo.Create(context.Background(), page))
				page.OutLinks = types.StringArray{"entity/new"}
				commit := wikiProgressCommit(claim, slug)
				ctx := types.WithWikiPageProgressCommit(context.Background(), &commit)
				if operation == "revision" {
					page.Content = "new content"
					require.NoError(
						t,
						repo.UpdateWithRevision(
							ctx,
							page,
							&types.WikiPageRevision{ID: uuid.NewString(), PageID: page.ID, Version: 1},
						),
					)
				} else {
					require.NoError(t, repo.UpdateMeta(ctx, page))
				}
				state, err := wikiProgressRepo(t, db).LoadWikiIngestPlan(context.Background(), claim)
				require.NoError(t, err)
				require.Equal(t, types.StringArray{"entity/next"}, state.Pages[0].OldOutLinks)
				require.Equal(t, types.StringArray{"entity/new"}, state.Pages[0].NewOutLinks)
				require.Equal(t, page.Version, state.Pages[0].PageVersion)
			})
		}
	})
}

func TestWikiProgressReclaimFencesEveryOldWorkerMutation(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		old := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, old, "entity/a")
		queue := NewTaskPendingOpsRepository(db)
		require.NoError(
			t,
			db.Model(&types.TaskPendingOp{}).Where("id = ?", old.PendingOpID).Update(
				"claimed_at",
				time.Now().UTC().Add(-2*time.Hour),
			).Error,
		)
		rows, err := queue.ClaimBatch(
			context.Background(),
			types.TypeWikiIngest,
			types.TaskScopeKnowledgeBase,
			"kb",
			1,
			time.Now().Add(-time.Hour),
		)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		fresh := old
		fresh.Epoch = rows[0].ClaimEpoch
		require.Equal(t, old.Epoch+1, fresh.Epoch)
		progress := wikiProgressRepo(t, db)
		_, err = progress.LoadWikiIngestPlan(context.Background(), old)
		require.ErrorIs(t, err, types.ErrWikiProgressClaimLost)
		_, err = progress.SaveWikiIngestPlan(context.Background(), old, json.RawMessage("{}"), nil)
		require.ErrorIs(t, err, types.ErrWikiProgressClaimLost)
		require.ErrorIs(
			t,
			progress.CompleteWikiPageNoop(context.Background(), wikiProgressCommit(old, "entity/a")),
			types.ErrWikiProgressClaimLost,
		)
		require.ErrorIs(
			t,
			progress.FinishWikiPageEffects(context.Background(), wikiProgressCommit(old, "entity/a")),
			types.ErrWikiProgressClaimLost,
		)
		_, err = progress.IncrWikiIngestFailCount(context.Background(), old)
		require.ErrorIs(t, err, types.ErrWikiProgressClaimLost)
		require.NoError(t, progress.ReleaseWikiIngestClaims(context.Background(), []types.WikiProgressClaim{old}))
		settled, err := progress.SettleWikiIngestClaim(context.Background(), old, true, true)
		require.NoError(t, err)
		require.False(t, settled)
		commit := wikiProgressCommit(old, "entity/a")
		require.ErrorIs(
			t,
			NewWikiPageRepository(db).Create(
				types.WithWikiPageProgressCommit(context.Background(), &commit),
				wikiProgressPage("entity/a"),
			),
			types.ErrWikiProgressClaimLost,
		)
		var row types.TaskPendingOp
		require.NoError(t, db.First(&row, old.PendingOpID).Error)
		require.NotNil(t, row.ClaimedAt)
		require.Equal(t, fresh.Epoch, row.ClaimEpoch)
		require.Zero(t, row.FailCount)
		_, err = progress.LoadWikiIngestPlan(context.Background(), fresh)
		require.NoError(t, err)
	})
}

func TestWikiProgressRejectsWrongScopeAndMissingPlan(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		progress := wikiProgressRepo(t, db)
		for _, mutate := range []func(*types.WikiProgressClaim){
			func(c *types.WikiProgressClaim) { c.TenantID++ },
			func(c *types.WikiProgressClaim) { c.KnowledgeBaseID = "other-kb" },
			func(c *types.WikiProgressClaim) { c.KnowledgeID = "other-doc" },
			func(c *types.WikiProgressClaim) { c.Op = "retract" },
			func(c *types.WikiProgressClaim) { c.Attempt++ },
			func(c *types.WikiProgressClaim) { c.Epoch = 0 },
		} {
			wrong := claim
			mutate(&wrong)
			_, err := progress.LoadWikiIngestPlan(context.Background(), wrong)
			require.ErrorIs(t, err, types.ErrWikiProgressClaimLost)
		}
		commit := wikiProgressCommit(claim, "entity/a")
		require.ErrorIs(
			t,
			progress.CompleteWikiPageNoop(context.Background(), commit),
			types.ErrWikiProgressPlanMissing,
		)
		require.ErrorIs(
			t,
			NewWikiPageRepository(db).Create(
				types.WithWikiPageProgressCommit(context.Background(), &commit),
				wikiProgressPage(commit.Slug),
			),
			types.ErrWikiProgressPlanMissing,
		)
		saveWikiProgressPlan(t, db, claim, commit.Slug)
		commit.Slug = "entity/unplanned"
		require.ErrorIs(
			t,
			progress.CompleteWikiPageNoop(context.Background(), commit),
			types.ErrWikiProgressPlanMissing,
		)
	})
}

func TestWikiProgressDeletionCascadesAndFencesRebuild(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		old := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, old, "entity/a")
		require.NoError(
			t,
			NewTaskPendingOpsRepository(db).DeleteByDedupKey(
				context.Background(),
				types.TypeWikiIngest,
				types.TaskScopeKnowledgeBase,
				"kb",
				"doc",
				"ingest",
			),
		)
		for _, model := range []interface{}{&types.WikiIngestPlan{}, &types.WikiIngestPageProgress{}} {
			var count int64
			require.NoError(t, db.Model(model).Where("pending_op_id = ?", old.PendingOpID).Count(&count).Error)
			require.Zero(t, count)
		}
		_, err := wikiProgressRepo(t, db).SaveWikiIngestPlan(
			context.Background(),
			old,
			json.RawMessage("{}"),
			[]string{"entity/a"},
		)
		require.ErrorIs(t, err, types.ErrWikiProgressClaimLost)
		commit := wikiProgressCommit(old, "entity/a")
		require.ErrorIs(
			t,
			NewWikiPageRepository(db).Create(
				types.WithWikiPageProgressCommit(context.Background(), &commit),
				wikiProgressPage(commit.Slug),
			),
			types.ErrWikiProgressClaimLost,
		)
		// 妯℃嫙閲嶅缓鍐嶆鎺掑叆鍚屾枃妗ｏ細鏂颁换鍔?ID 涓嶅緱缁ф壙鏃ч〉闈㈠畬鎴愮姸鎬併€?		op := &types.TaskPendingOp{
			TenantID: 1, TaskType: types.TypeWikiIngest, Scope: types.TaskScopeKnowledgeBase,
			ScopeID: "kb", DedupKey: "doc", Op: "ingest", Payload: json.RawMessage(`{"attempt":4}`),
		}
		queue := NewTaskPendingOpsRepository(db)
		require.NoError(t, queue.Enqueue(context.Background(), op))
		require.NotEqual(t, old.PendingOpID, op.ID)
		rows, err := queue.ClaimBatch(
			context.Background(),
			types.TypeWikiIngest,
			types.TaskScopeKnowledgeBase,
			"kb",
			1,
			time.Now().Add(-time.Hour),
		)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		fresh := old
		fresh.PendingOpID, fresh.Epoch, fresh.Attempt = op.ID, rows[0].ClaimEpoch, 4
		state, err := wikiProgressRepo(t, db).LoadWikiIngestPlan(context.Background(), fresh)
		require.NoError(t, err)
		require.Nil(t, state.Plan)
	})
}

func TestWikiProgressSoftDeletedOwnersBlockCommit(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		for _, table := range []string{"knowledges", "knowledge_bases", "tenants"} {
			t.Run(table, func(t *testing.T) {
				claim := seedWikiProgressClaim(t, db, "doc-"+table)
				slug := "entity/" + table
				saveWikiProgressPlan(t, db, claim, slug)
				where, id := "id = ?", interface{}(claim.KnowledgeID)
				if table == "knowledge_bases" {
					id = "kb"
				}
				if table == "tenants" {
					id = uint64(1)
				}
				require.NoError(t, db.Table(table).Where(where, id).Update("deleted_at", time.Now()).Error)
				commit := wikiProgressCommit(claim, slug)
				require.ErrorIs(
					t,
					NewWikiPageRepository(db).Create(
						types.WithWikiPageProgressCommit(context.Background(), &commit),
						wikiProgressPage(slug),
					),
					types.ErrWikiProgressOwnerGone,
				)
				progress := wikiProgressRepo(t, db)
				_, err := progress.LoadWikiIngestPlan(context.Background(), claim)
				require.ErrorIs(t, err, types.ErrWikiProgressOwnerGone)
				ok, err := progress.SettleWikiIngestClaim(context.Background(), claim, false, true)
				require.NoError(t, err)
				require.True(t, ok, "褰撳墠棰嗗彇鍙互娓呯悊澶辨晥褰掑睘鐣欎笅鐨勬棫浠诲姟")
				var count int
				require.NoError(
					t,
					db.Table("knowledges").Select("pending_subtasks_count").Where(
						"id = ?",
						claim.KnowledgeID,
					).Scan(&count).Error,
				)
				require.Equal(t, 2, count, "娓呯悊涓嶈兘閲婃斁鏂颁竴杞垨宸插垹闄ゆ枃妗ｇ殑璁℃暟")
				for _, model := range []interface{}{&types.WikiIngestPlan{}, &types.WikiIngestPageProgress{}} {
					var retained int64
					require.NoError(
						t,
						db.Model(model).Where("pending_op_id = ?", claim.PendingOpID).Count(&retained).Error,
					)
					require.Zero(t, retained)
				}
				require.NoError(t, db.Table(table).Where(where, id).Update("deleted_at", nil).Error)
			})
		}
	})
}

func TestWikiProgressNoopAndSettlementAreIdempotent(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, claim, "entity/a")
		progress := wikiProgressRepo(t, db)
		ok, err := progress.SettleWikiIngestClaim(context.Background(), claim, true, false)
		require.ErrorIs(t, err, types.ErrWikiProgressIncomplete)
		require.False(t, ok)
		commit := wikiProgressCommit(claim, "entity/a")
		require.ErrorIs(
			t,
			progress.FinishWikiPageEffects(context.Background(), commit),
			types.ErrWikiProgressIncomplete,
		)
		require.NoError(t, progress.CompleteWikiPageNoop(context.Background(), commit))
		state, err := progress.LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		require.True(t, state.Pages[0].Applied)
		require.True(t, state.Pages[0].EffectsDone)
		require.False(t, state.Pages[0].Changed)
		require.ErrorIs(
			t,
			progress.CompleteWikiPageNoop(context.Background(), commit),
			types.ErrWikiProgressAlreadyApplied,
		)
		ok, err = progress.SettleWikiIngestClaim(context.Background(), claim, true, false)
		require.NoError(t, err)
		require.True(t, ok)
		ok, err = progress.SettleWikiIngestClaim(context.Background(), claim, true, false)
		require.NoError(t, err)
		require.False(t, ok)
		var count int
		require.NoError(
			t,
			db.Table("knowledges").Select("pending_subtasks_count").Where("id = ?", "doc").Scan(&count).Error,
		)
		require.Equal(t, 1, count, "閲嶅娑堣垂涓嶈兘鍐嶆閲婃斁鍚屼竴涓瓙浠诲姟璁℃暟")
	})
}

func TestWikiProgressSettlementFailureRollsBackCounterAndQueue(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, claim, "entity/a")
		progress := wikiProgressRepo(t, db)
		require.NoError(t, progress.CompleteWikiPageNoop(
			context.Background(), wikiProgressCommit(claim, "entity/a"),
		))
		const callback = "wiki_progress_settle_failure"
		require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register(callback, func(tx *gorm.DB) {
			if tx.Statement.Table == "task_pending_ops" {
				_ = tx.AddError(errors.New("injected delete failure"))
			}
		}))
		defer func() { require.NoError(t, db.Callback().Delete().Remove(callback)) }()
		ok, err := progress.SettleWikiIngestClaim(context.Background(), claim, true, false)
		require.ErrorContains(t, err, "injected delete")
		require.False(t, ok)
		var count int
		require.NoError(
			t,
			db.Table("knowledges").Select("pending_subtasks_count").Where("id = ?", "doc").Scan(&count).Error,
		)
		require.Equal(t, 2, count)
		state, err := progress.LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		require.True(t, state.Pages[0].Applied)
	})
}

func TestWikiProgressSharedPageCommitsEveryContributionOnce(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		first := seedWikiProgressClaim(t, db, "first")
		second := seedWikiProgressClaim(t, db, "second")
		for _, claim := range []types.WikiProgressClaim{first, second} {
			saveWikiProgressPlan(t, db, claim, "entity/shared")
		}
		commit := types.WikiPageProgressCommit{Claims: []types.WikiProgressClaim{second, first}, Slug: "entity/shared"}
		ctx := types.WithWikiPageProgressCommit(context.Background(), &commit)
		require.NoError(t, NewWikiPageRepository(db).Create(ctx, wikiProgressPage(commit.Slug)))
		for _, claim := range commit.Claims {
			state, err := wikiProgressRepo(t, db).LoadWikiIngestPlan(context.Background(), claim)
			require.NoError(t, err)
			require.True(t, state.Pages[0].Applied)
		}
		third := seedWikiProgressClaim(t, db, "third")
		saveWikiProgressPlan(t, db, third, commit.Slug)
		commit.Claims = []types.WikiProgressClaim{first, third}
		require.ErrorIs(
			t,
			NewWikiPageRepository(db).Create(
				types.WithWikiPageProgressCommit(context.Background(), &commit),
				wikiProgressPage(commit.Slug),
			),
			types.ErrWikiProgressAlreadyApplied,
		)
		state, err := wikiProgressRepo(t, db).LoadWikiIngestPlan(context.Background(), third)
		require.NoError(t, err)
		require.False(t, state.Pages[0].Applied, "閮ㄥ垎宸插簲鐢ㄦ椂锛屼笉鑳借鏍囧叾浣欒础鐚?)
	})
}

func TestWikiProgressConcurrentDuplicateCommitHasOneWinner(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, claim, "entity/a")
		commit := wikiProgressCommit(claim, "entity/a")
		start := make(chan struct{})
		results := make(chan error, 2)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				page := wikiProgressPage(commit.Slug)
				results <- NewWikiPageRepository(db).Create(
					types.WithWikiPageProgressCommit(context.Background(), &commit),
					page,
				)
			}()
		}
		close(start)
		wg.Wait()
		close(results)
		success, already := 0, 0
		for err := range results {
			if err == nil {
				success++
			} else if errors.Is(err, types.ErrWikiProgressAlreadyApplied) {
				already++
			} else {
				require.NoError(t, err)
			}
		}
		require.Equal(t, 1, success)
		require.Equal(t, 1, already)
	})
}

func TestWikiProgressCanceledCommitLeavesPending(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, claim, "entity/a")
		commit := wikiProgressCommit(claim, "entity/a")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		require.Error(
			t,
			NewWikiPageRepository(db).Create(
				types.WithWikiPageProgressCommit(ctx, &commit),
				wikiProgressPage(commit.Slug),
			),
		)
		state, err := wikiProgressRepo(t, db).LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		require.False(t, state.Pages[0].Applied)
	})
}

func TestWikiProgressConcurrentPlanKeepsOneCompleteWinner(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		progress := wikiProgressRepo(t, db)
		start := make(chan struct{})
		type result struct {
			state *types.WikiIngestPlanState
			err   error
		}
		results := make(chan result, 2)
		for _, label := range []string{"first", "second"} {
			go func(label string) {
				<-start
				payload, _ := json.Marshal(map[string]string{"winner": label})
				state, err := progress.SaveWikiIngestPlan(
					context.Background(),
					claim,
					payload,
					[]string{"entity/" + label},
				)
				results <- result{state: state, err: err}
			}(label)
		}
		close(start)
		a, b := <-results, <-results
		require.NoError(t, a.err)
		require.NoError(t, b.err)
		require.JSONEq(t, string(a.state.Plan.Payload), string(b.state.Plan.Payload))
		require.Len(t, a.state.Pages, 1)
		require.Len(t, b.state.Pages, 1)
		require.Equal(t, a.state.Pages[0].Slug, b.state.Pages[0].Slug)
		var payload map[string]string
		require.NoError(t, json.Unmarshal(a.state.Plan.Payload, &payload))
		require.Equal(t, "entity/"+payload["winner"], a.state.Pages[0].Slug, "璁″垝涓庨〉闈㈤泦鍚堝繀椤绘潵鑷悓涓€涓?winner")
	})
}

func TestWikiProgressConcurrentSettlementReleasesOneSlot(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, claim, "entity/a")
		progress := wikiProgressRepo(t, db)
		require.NoError(t, progress.CompleteWikiPageNoop(
			context.Background(), wikiProgressCommit(claim, "entity/a"),
		))
		start := make(chan struct{})
		type result struct {
			settled bool
			err     error
		}
		results := make(chan result, 2)
		for i := 0; i < 2; i++ {
			go func() {
				<-start
				ok, err := progress.SettleWikiIngestClaim(context.Background(), claim, true, false)
				results <- result{settled: ok, err: err}
			}()
		}
		close(start)
		a, b := <-results, <-results
		require.NoError(t, a.err)
		require.NoError(t, b.err)
		require.NotEqual(t, a.settled, b.settled, "鍙湁涓€涓秷璐硅€呰兘娑堣垂鍚屼竴浠诲姟")
		var count int
		require.NoError(
			t,
			db.Table("knowledges").Select("pending_subtasks_count").Where("id = ?", "doc").Scan(&count).Error,
		)
		require.Equal(t, 1, count)
	})
}

func TestWikiProgressPlanFailureLeavesNoPartialSlugs(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		const callback = "wiki_progress_plan_failure"
		require.NoError(t, db.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
			if tx.Statement.Table == "wiki_ingest_page_progress" {
				if page, ok := tx.Statement.Dest.(*types.WikiIngestPageProgress); ok && page.Slug == "entity/b" {
					_ = tx.AddError(errors.New("injected second slug failure"))
				}
			}
		}))
		defer func() { require.NoError(t, db.Callback().Create().Remove(callback)) }()
		progress := wikiProgressRepo(t, db)
		_, err := progress.SaveWikiIngestPlan(
			context.Background(),
			claim,
			json.RawMessage("{}"),
			[]string{"entity/a", "entity/b"},
		)
		require.ErrorContains(t, err, "injected second")
		state, err := progress.LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		require.Nil(t, state.Plan)
		require.Empty(t, state.Pages)
		var count int64
		require.NoError(t, db.Model(&types.WikiIngestPageProgress{}).Count(&count).Error)
		require.Zero(t, count)
	})
}

func TestWikiProgressReleasePreservesCompletedPages(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, claim, "entity/a", "entity/b")
		progress := wikiProgressRepo(t, db)
		require.NoError(t, progress.CompleteWikiPageNoop(
			context.Background(), wikiProgressCommit(claim, "entity/a"),
		))
		count, err := progress.IncrWikiIngestFailCount(context.Background(), claim)
		require.NoError(t, err)
		require.Equal(t, 1, count)
		require.NoError(t, progress.ReleaseWikiIngestClaims(context.Background(), []types.WikiProgressClaim{claim}))
		rows, err := NewTaskPendingOpsRepository(db).ClaimBatch(
			context.Background(),
			types.TypeWikiIngest,
			types.TaskScopeKnowledgeBase,
			"kb",
			1,
			time.Now().Add(-time.Hour),
		)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, claim.PendingOpID, rows[0].ID)
		claim.Epoch = rows[0].ClaimEpoch
		state, err := progress.LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		require.True(t, state.Pages[0].Applied)
		require.False(t, state.Pages[1].Applied)
	})
}

func TestWikiProgressMigrationUpgradeDowngradeAndCascade(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		// 浠庣湡瀹炴棫缁撴瀯鍗囩骇锛岃€屼笉鏄敤 AutoMigrate 鏇夸唬鍙戝竷杩佺Щ銆?		require.NoError(t, db.Exec("DROP TABLE wiki_ingest_page_progress").Error)
		require.NoError(t, db.Exec("DROP TABLE wiki_ingest_plans").Error)
		require.NoError(t, db.Exec("ALTER TABLE task_pending_ops DROP COLUMN claim_epoch").Error)
		dialect, name := "sqlite", "000054_wiki_ingest_progress"
		if db.Name() == "postgres" {
			dialect, name = "versioned", "000139_wiki_ingest_progress"
		}
		up, err := os.ReadFile(filepath.Join("..", "..", "..", "migrations", dialect, name+".up.sql"))
		require.NoError(t, err)
		down, err := os.ReadFile(filepath.Join("..", "..", "..", "migrations", dialect, name+".down.sql"))
		require.NoError(t, err)
		budget := "000055_wiki_ingest_budget"
		if dialect == "versioned" {
			budget = "000142_wiki_ingest_budget"
		}
		migrate := func(direction string) {
			sql, err := os.ReadFile(filepath.Join("..", "..", "..", "migrations", dialect, budget+"."+direction+".sql"))
			require.NoError(t, err)
			require.NoError(t, db.Exec(string(sql)).Error)
		}
		require.NoError(t, db.Migrator().DropTable(&types.WikiIngestResult{}))
		require.NoError(t, db.Exec(string(up)).Error)
		migrate("up")
		require.True(t, db.Migrator().HasColumn(&types.TaskPendingOp{}, "claim_epoch"))
		claim := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, claim, "entity/a")
		// 浣跨敤鐩存帴鍒犻櫎楠岃瘉鎭㈠/housekeeping 绛夌粫杩?repository 鐨勬竻鐞嗗悓鏍风骇鑱斻€?		require.NoError(t, db.Where("id = ?", claim.PendingOpID).Delete(&types.TaskPendingOp{}).Error)
		for _, model := range []interface{}{&types.WikiIngestPlan{}, &types.WikiIngestPageProgress{}} {
			var count int64
			require.NoError(t, db.Model(model).Count(&count).Error)
			require.Zero(t, count)
		}
		migrate("down")
		require.NoError(t, db.Exec(string(down)).Error)
		require.False(t, db.Migrator().HasTable(&types.WikiIngestPlan{}))
		require.False(t, db.Migrator().HasColumn(&types.TaskPendingOp{}, "claim_epoch"))
		require.NoError(t, db.Exec(string(up)).Error)
		migrate("up")
	})
}

func TestWikiProgressEffectsMustFinishBeforeSettlement(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, claim, "entity/a")
		progress := wikiProgressRepo(t, db)
		commit := wikiProgressCommit(claim, "entity/a")
		require.NoError(
			t,
			NewWikiPageRepository(db).Create(
				types.WithWikiPageProgressCommit(context.Background(), &commit),
				wikiProgressPage(commit.Slug),
			),
		)
		ok, err := progress.SettleWikiIngestClaim(context.Background(), claim, true, false)
		require.ErrorIs(t, err, types.ErrWikiProgressIncomplete)
		require.False(t, ok)
		require.NoError(t, progress.FinishWikiPageEffects(context.Background(), commit))
		require.NoError(t, progress.FinishWikiPageEffects(context.Background(), commit), "瀹屾垚鍥炴墽鍙畨鍏ㄩ噸鏀?)
		ok, err = progress.SettleWikiIngestClaim(context.Background(), claim, true, false)
		require.NoError(t, err)
		require.True(t, ok)
	})
}

func TestWikiProgressDiscardCanRemoveUnplannedOpWithoutFinalizing(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		ok, err := wikiProgressRepo(t, db).SettleWikiIngestClaim(context.Background(), claim, false, true)
		require.NoError(t, err)
		require.True(t, ok)
		var count int
		require.NoError(
			t,
			db.Table("knowledges").Select("pending_subtasks_count").Where("id = ?", "doc").Scan(&count).Error,
		)
		require.Equal(t, 2, count)
	})
}

func TestWikiProgressVersionConflictLeavesReceiptPending(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, claim, "entity/a")
		page := wikiProgressPage("entity/a")
		repo := NewWikiPageRepository(db)
		require.NoError(t, repo.Create(context.Background(), page))
		require.NoError(
			t,
			db.Model(&types.WikiPage{}).Where(
				"id = ?",
				page.ID,
			).Updates(map[string]interface{}{"version": 2, "content": "concurrent edit"}).Error,
		)
		commit := wikiProgressCommit(claim, page.Slug)
		err := repo.UpdateWithRevision(
			types.WithWikiPageProgressCommit(context.Background(), &commit),
			page,
			&types.WikiPageRevision{ID: uuid.NewString(), PageID: page.ID, Version: 1},
		)
		require.ErrorIs(t, err, ErrWikiPageConflict)
		require.Equal(t, 1, page.Version)
		state, err := wikiProgressRepo(t, db).LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		require.False(t, state.Pages[0].Applied)
		stored, err := repo.GetByID(context.Background(), page.ID)
		require.NoError(t, err)
		require.Equal(t, "concurrent edit", stored.Content)
	})
}

func TestWikiProgressPageOwnershipCannotOverrideClaim(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, claim, "entity/a")
		commit := wikiProgressCommit(claim, "entity/a")
		page := wikiProgressPage(commit.Slug)
		page.TenantID, page.KnowledgeBaseID = 2, "other-kb"
		require.ErrorIs(
			t,
			NewWikiPageRepository(db).Create(types.WithWikiPageProgressCommit(context.Background(), &commit), page),
			types.ErrWikiProgressClaimLost,
		)
		state, err := wikiProgressRepo(t, db).LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		require.False(t, state.Pages[0].Applied)
	})
}

func TestWikiProgressMovedOwnerCanDiscardCurrentClaim(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, claim, "entity/a")
		require.NoError(
			t,
			db.Table("knowledges").Where("id = ?", claim.KnowledgeID).Update("knowledge_base_id", "other-kb").Error,
		)
		progress := wikiProgressRepo(t, db)
		_, err := progress.LoadWikiIngestPlan(context.Background(), claim)
		require.ErrorIs(t, err, types.ErrWikiProgressOwnerGone)
		ok, err := progress.SettleWikiIngestClaim(context.Background(), claim, false, true)
		require.NoError(t, err)
		require.True(t, ok)
		var count int
		require.NoError(
			t,
			db.Table("knowledges").Select("pending_subtasks_count").Where(
				"id = ?",
				claim.KnowledgeID,
			).Scan(&count).Error,
		)
		require.Equal(t, 2, count, "鍘熺┖闂寸殑鏃т换鍔′笉鑳芥墸杩佺Щ鍚庢枃妗ｇ殑璁℃暟")
	})
}

func TestWikiProgressStoppedOwnerBlocksRestoreAndDiscardsWithoutFinalizing(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		for _, status := range []string{types.ParseStatusCancelled, types.ParseStatusDeleting} {
			t.Run(status, func(t *testing.T) {
				claim := seedWikiProgressClaim(t, db, "doc-"+status)
				saveWikiProgressPlan(t, db, claim, "entity/"+status)
				// 妯℃嫙鐘舵€佸凡鍙樻洿浣嗛槦鍒?scrub 澶辫触锛涜鏁颁娇鐢ㄦ柊鍊硷紝鏃т换鍔′笉寰楀啀閲婃斁銆?				require.NoError(t, db.Table("knowledges").Where("id = ?", claim.KnowledgeID).
					Updates(map[string]interface{}{"parse_status": status, "pending_subtasks_count": 7}).Error)
				progress := wikiProgressRepo(t, db)
				_, err := progress.LoadWikiIngestPlan(context.Background(), claim)
				require.ErrorIs(t, err, types.ErrWikiProgressOwnerGone)
				commit := wikiProgressCommit(claim, "entity/"+status)
				page := wikiProgressPage(commit.Slug)
				require.ErrorIs(
					t,
					NewWikiPageRepository(db).Create(
						types.WithWikiPageProgressCommit(context.Background(), &commit),
						page,
					),
					types.ErrWikiProgressOwnerGone,
				)
				require.ErrorIs(
					t,
					progress.CompleteWikiPageNoop(context.Background(), commit),
					types.ErrWikiProgressOwnerGone,
				)
				ok, err := progress.SettleWikiIngestClaim(context.Background(), claim, false, true)
				require.NoError(t, err)
				require.True(t, ok)
				var row struct {
					ParseStatus          string
					PendingSubtasksCount int
				}
				require.NoError(
					t,
					db.Table("knowledges").Select(
						"parse_status",
						"pending_subtasks_count",
					).Where("id = ?", claim.KnowledgeID).Take(&row).Error,
				)
				require.Equal(t, status, row.ParseStatus)
				require.Equal(t, 7, row.PendingSubtasksCount)
				var count int64
				require.NoError(t, db.Model(&types.WikiPage{}).Where("id = ?", page.ID).Count(&count).Error)
				require.Zero(t, count)
			})
		}
	})
}

func TestWikiProgressOtherParseStatesRemainEligible(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		for _, status := range []interface{}{
			nil, "", types.ParseStatusProcessing, types.ParseStatusCompleted, types.ParseStatusFailed,
		} {
			claim := seedWikiProgressClaim(t, db, uuid.NewString())
			require.NoError(
				t,
				db.Table("knowledges").Where("id = ?", claim.KnowledgeID).Update("parse_status", status).Error,
			)
			state, err := wikiProgressRepo(t, db).LoadWikiIngestPlan(context.Background(), claim)
			require.NoError(t, err, "浠?cancelled/deleting 鎷掔粷缁х画锛屽叾浠栫姸鎬佷繚鎸佹棦鏈夎涔?)
			require.Nil(t, state.Plan)
		}
	})
}

func insertWikiProgressSourceAttempt(t *testing.T, db *gorm.DB, claim types.WikiProgressClaim, attempt int) {
	t.Helper()
	require.NoError(t, db.Exec(
		"INSERT INTO knowledge_processing_spans (knowledge_id, attempt) VALUES (?, ?)",
		claim.KnowledgeID, attempt,
	).Error)
}

func seedWikiProgressLegacyClaim(t *testing.T, db *gorm.DB, id string) types.WikiProgressClaim {
	t.Helper()
	claim := seedWikiProgressClaim(t, db, id)
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id = ?", claim.PendingOpID).
		Update("payload", json.RawMessage("{}")).Error)
	claim.Attempt = 0
	claim.SourceAttempt = types.WikiSourceAttemptUnbound
	return claim
}

func TestWikiProgressSupersededSourceFencesOldPlanWithoutSuccessfulScrub(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, claim, "entity/a", "entity/b")
		progress := wikiProgressRepo(t, db)
		applied := wikiProgressCommit(claim, "entity/a")
		require.NoError(t, NewWikiPageRepository(db).Create(
			types.WithWikiPageProgressCommit(context.Background(), &applied), wikiProgressPage(applied.Slug),
		))
		// 淇濈暀鏃?op 妯℃嫙 scrub 澶辫触锛屾柊瑙ｆ瀽鐨?span 鍜岃鏁板凡缁忚惤搴撱€?		insertWikiProgressSourceAttempt(t, db, claim, 4)
		require.NoError(t, db.Table("knowledges").Where("id = ?", claim.KnowledgeID).
			Update("pending_subtasks_count", 7).Error)
		_, err := progress.LoadWikiIngestPlan(context.Background(), claim)
		require.ErrorIs(t, err, types.ErrWikiProgressOwnerGone)
		_, err = progress.SaveWikiIngestPlan(context.Background(), claim, json.RawMessage("{}"), nil)
		require.ErrorIs(t, err, types.ErrWikiProgressOwnerGone)
		pending := wikiProgressCommit(claim, "entity/b")
		require.ErrorIs(t, NewWikiPageRepository(db).Create(
			types.WithWikiPageProgressCommit(context.Background(), &pending), wikiProgressPage(pending.Slug),
		), types.ErrWikiProgressOwnerGone)
		require.ErrorIs(t, progress.CompleteWikiPageNoop(context.Background(), pending), types.ErrWikiProgressOwnerGone)
		require.ErrorIs(t,
			progress.FinishWikiPageEffects(context.Background(), applied), types.ErrWikiProgressOwnerGone,
		)
		ok, err := progress.SettleWikiIngestClaim(context.Background(), claim, false, true)
		require.NoError(t, err)
		require.True(t, ok)
		var count int
		require.NoError(t, db.Table("knowledges").Select("pending_subtasks_count").
			Where("id = ?", claim.KnowledgeID).Scan(&count).Error)
		require.Equal(t, 7, count)
	})
}

func TestWikiProgressLegacyMapCannotAdoptAttemptStartedAfterLoad(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressLegacyClaim(t, db, "legacy")
		insertWikiProgressSourceAttempt(t, db, claim, 5)
		progress := wikiProgressRepo(t, db)
		state, err := progress.LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		require.Equal(t, 5, state.SourceAttempt)
		claim.SourceAttempt = state.SourceAttempt
		insertWikiProgressSourceAttempt(t, db, claim, 6)
		_, err = progress.SaveWikiIngestPlan(context.Background(), claim, json.RawMessage("{}"), []string{"entity/a"})
		require.ErrorIs(t, err, types.ErrWikiProgressOwnerGone)
		_, err = progress.LoadWikiIngestPlan(context.Background(), claim)
		require.ErrorIs(t, err, types.ErrWikiProgressOwnerGone)
		commit := wikiProgressCommit(claim, "entity/a")
		require.ErrorIs(t, NewWikiPageRepository(db).Create(
			types.WithWikiPageProgressCommit(context.Background(), &commit), wikiProgressPage(commit.Slug),
		), types.ErrWikiProgressOwnerGone)
	})
}

func TestWikiProgressLegacyHistoryAndRetainedPlanSurviveSpanCleanup(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressLegacyClaim(t, db, "legacy")
		insertWikiProgressSourceAttempt(t, db, claim, 5)
		progress := wikiProgressRepo(t, db)
		state, err := progress.LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		claim.SourceAttempt = state.SourceAttempt
		saveWikiProgressPlan(t, db, claim, "entity/a")
		state, err = progress.LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		require.Equal(t, 5, state.Plan.SourceAttempt)
		require.NoError(t, db.Exec(
			"DELETE FROM knowledge_processing_spans WHERE knowledge_id = ?", claim.KnowledgeID,
		).Error)
		initialClaim := claim
		initialClaim.SourceAttempt = types.WikiSourceAttemptUnbound
		state, err = progress.LoadWikiIngestPlan(context.Background(), initialClaim)
		require.NoError(t, err)
		require.Zero(t, state.SourceAttempt)
		require.Equal(t, 5, state.Plan.SourceAttempt, "鎭㈠娌跨敤璁″垝浠ｆ锛屼笉鑳藉洜 span 娓呯悊闄嶄綆鏍呮爮")
		claim.SourceAttempt = state.Plan.SourceAttempt
		commit := wikiProgressCommit(claim, "entity/a")
		require.NoError(t, NewWikiPageRepository(db).Create(
			types.WithWikiPageProgressCommit(context.Background(), &commit), wikiProgressPage(commit.Slug),
		))
		require.NoError(t, progress.FinishWikiPageEffects(context.Background(), commit))
	})
}

func TestWikiProgressPersistedPlanRejectsNewlyReboundAttempt(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressLegacyClaim(t, db, "legacy")
		insertWikiProgressSourceAttempt(t, db, claim, 5)
		progress := wikiProgressRepo(t, db)
		state, err := progress.LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		claim.SourceAttempt = state.SourceAttempt
		saveWikiProgressPlan(t, db, claim, "entity/a")
		insertWikiProgressSourceAttempt(t, db, claim, 6)
		claim.SourceAttempt = types.WikiSourceAttemptUnbound
		_, err = progress.LoadWikiIngestPlan(context.Background(), claim)
		require.ErrorIs(t, err, types.ErrWikiProgressOwnerGone)
		// 鍗充娇璋冪敤鏂硅鎶婃柊浠ｆ缁戝畾鍒版棫 op锛屽喕缁撹鍒掕嚜宸辩殑浠ｆ浠嶄細鎷掔粷瑕嗙洊銆?		claim.SourceAttempt = 6
		_, err = progress.SaveWikiIngestPlan(context.Background(), claim, json.RawMessage("{}"), nil)
		require.ErrorIs(t, err, types.ErrWikiProgressOwnerGone)
		commit := wikiProgressCommit(claim, "entity/a")
		require.ErrorIs(t, NewWikiPageRepository(db).Create(
			types.WithWikiPageProgressCommit(context.Background(), &commit), wikiProgressPage(commit.Slug),
		), types.ErrWikiProgressOwnerGone)
	})
}

func TestWikiProgressUnboundSourceAttemptIsReadOnly(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		claim := seedWikiProgressClaim(t, db, "doc")
		saveWikiProgressPlan(t, db, claim, "entity/a")
		claim.SourceAttempt = types.WikiSourceAttemptUnbound
		progress := wikiProgressRepo(t, db)
		state, err := progress.LoadWikiIngestPlan(context.Background(), claim)
		require.NoError(t, err)
		require.Equal(t, claim.Attempt, state.SourceAttempt)
		_, err = progress.SaveWikiIngestPlan(context.Background(), claim, json.RawMessage("{}"), nil)
		require.ErrorIs(t, err, types.ErrWikiProgressClaimLost)
		commit := wikiProgressCommit(claim, "entity/a")
		require.ErrorIs(t, NewWikiPageRepository(db).Create(
			types.WithWikiPageProgressCommit(context.Background(), &commit), wikiProgressPage(commit.Slug),
		), types.ErrWikiProgressClaimLost)
		require.ErrorIs(t, progress.CompleteWikiPageNoop(context.Background(), commit), types.ErrWikiProgressClaimLost)
		require.ErrorIs(t, progress.FinishWikiPageEffects(context.Background(), commit), types.ErrWikiProgressClaimLost)
	})
}

func TestWikiProgressSettlementRechecksAttemptBeforeReleasingCounter(t *testing.T) {
	forWikiProgressDialects(t, func(t *testing.T, db *gorm.DB) {
		for _, discard := range []bool{false, true} {
			claim := seedWikiProgressClaim(t, db, uuid.NewString())
			saveWikiProgressPlan(t, db, claim, "entity/a")
			progress := wikiProgressRepo(t, db)
			require.NoError(t, progress.CompleteWikiPageNoop(
				context.Background(), wikiProgressCommit(claim, "entity/a"),
			))
			insertWikiProgressSourceAttempt(t, db, claim, 4)
			require.NoError(t, db.Table("knowledges").Where("id = ?", claim.KnowledgeID).
				Update("pending_subtasks_count", 7).Error)
			// 璋冪敤鏂逛粛浼?finalize=true锛屾ā鎷熶簨鍔″妫€鏌ヤ箣鍚庢墠寮€濮嬫柊瑙ｆ瀽銆?			ok, err := progress.SettleWikiIngestClaim(context.Background(), claim, true, discard)
			require.NoError(t, err)
			require.True(t, ok)
			var count int
			require.NoError(t, db.Table("knowledges").Select("pending_subtasks_count").
				Where("id = ?", claim.KnowledgeID).Scan(&count).Error)
			require.Equal(t, 7, count)
		}
	})
}
