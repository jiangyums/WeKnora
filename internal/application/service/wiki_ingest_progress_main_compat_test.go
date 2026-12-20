package service

import (
	"context"
	"testing"

	apprepo "github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 鍏抽棴鑷姩鐢熸垚鍚庯紝鎭㈠鍏ュ彛鍙竻鐞嗗緟澶勭悊杩涘害锛屼笉鍐嶅彂甯冨凡缁忚惤搴撶殑鑽夌銆?// 閲嶅瑙﹀彂娓呯悊涔熶笉鑳藉啀娆℃墸鍑忔枃妗ｇ殑鍓╀綑瀛愪换鍔℃暟銆?func TestWikiProgressManualModeDiscardsRecoveryWithoutPublishing(t *testing.T) {
	forWikiIngestProgressDBs(t, func(t *testing.T, db *gorm.DB) {
		ctx := context.Background()
		fixture := newProgressPublishFixture(t, db, "doc-manual-recovery", "entity/manual-recovery")
		claim := fixture.batch.claims[fixture.ids[0]]
		require.NoError(t, fixture.service.progressRepo.ReleaseWikiIngestClaims(ctx, []types.WikiProgressClaim{claim}))
		repo := apprepo.NewWikiPageRepository(db)
		before, err := repo.GetBySlug(ctx, wikiIngestProgressTestKB, fixture.page.Slug)
		require.NoError(t, err)
		require.Equal(t, types.WikiPageStatusDraft, before.Status)

		resumed := newWikiIngestProgressService(t, db)
		disabled := false
		resumed.kbService.(*wikiLookupKBService).kb.WikiConfig.AutoGenerate = &disabled
		for _, attempt := range []string{"棣栨娓呯悊", "閲嶅娓呯悊"} {
			require.NoError(t, runProgressPublishTask(ctx, resumed), attempt)
			assertProgressPublishSkippedReduce(t, resumed)
			after, err := repo.GetBySlug(ctx, wikiIngestProgressTestKB, fixture.page.Slug)
			require.NoError(t, err)
			require.Equal(t, before, after, "鎵嬪姩妯″紡涓嶈兘淇敼鑽夌銆佸紩鐢ㄦ垨鏇存柊鏃堕棿")
			for _, model := range []interface{}{
				&types.WikiIngestPlan{}, &types.WikiIngestPageProgress{},
				&types.TaskPendingOp{}, &types.WikiIngestPlan{}, &types.WikiIngestPageProgress{}, &types.WikiIngestStageCheckpoint{},
			} {
				var remaining int64
				require.NoError(t, db.Model(model).Count(&remaining).Error)
				require.Zero(t, remaining, "娓呯悊鐖朵换鍔″簲绾ц仈鍒犻櫎鍏惰鍒掑拰鍥炴墽")
			}
			var pending int
			require.NoError(t, db.Table("knowledges").Select("pending_subtasks_count").
				Where("id = ?", "doc-manual-recovery").Scan(&pending).Error)
			require.Equal(t, 1, pending, "Wiki 鍙兘閲婃斁涓€娆¤嚜宸辩殑瀛愪换鍔¤鏁?)
		}
	})
}
