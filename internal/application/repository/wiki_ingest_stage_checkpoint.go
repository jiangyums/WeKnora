package repository

import (
	"context"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Tencent/WeKnora/internal/types"
)

// LoadWikiStageCheckpoints 读取某个 pending op 的全部 Map 阶段缓存行。
//
// 这里刻意不做领取代次校验：缓存是内容寻址的，同一文档的旧缓存行即使来自更早的
// 领取/重试，只要输入哈希命中就依然有效，正是我们要跨重启复用的东西。真正的失主
// 隔离由 Save 端的代次锁和 ingest 主流程的权威写入负责。
func (r *taskPendingOpsRepository) LoadWikiStageCheckpoints(
	ctx context.Context,
	claim types.WikiProgressClaim,
) ([]types.WikiIngestStageCheckpoint, error) {
	var rows []types.WikiIngestStageCheckpoint
	err := r.db.WithContext(ctx).
		Where("pending_op_id = ?", claim.PendingOpID).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// SaveWikiStageCheckpoints 在确认领取仍有效后幂等写入缓存行。同键已存在则不覆盖：
// 同一输入哈希必然对应同一原始输出，重复写入没有意义且会放大写。失主返回
// ErrWikiProgressClaimLost；缓存写入失败不影响 ingest 正确性，调用方应忽略。
func (r *taskPendingOpsRepository) SaveWikiStageCheckpoints(
	ctx context.Context,
	claim types.WikiProgressClaim,
	rows []types.WikiIngestStageCheckpoint,
) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 只校验代次/归属，不触碰源代次栅栏与归属存活检查：缓存是纯优化，不应
		// 为它在每次落盘时多锁一批行。失主（行已删除或代次变化）直接拒绝写入。
		if _, err := lockWikiClaim(tx, claim); err != nil {
			return err
		}
		for i := range rows {
			rows[i].PendingOpID = claim.PendingOpID
			if err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{
					{Name: "pending_op_id"}, {Name: "stage"}, {Name: "input_hash"},
				},
				DoNothing: true,
			}).Create(&rows[i]).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// 保证仓库实现满足可选进度扩展接口（编译期断言，避免新增方法后签名漂移）。
var _ interface {
	LoadWikiStageCheckpoints(context.Context, types.WikiProgressClaim) ([]types.WikiIngestStageCheckpoint, error)
	SaveWikiStageCheckpoints(context.Context, types.WikiProgressClaim, []types.WikiIngestStageCheckpoint) error
} = (*taskPendingOpsRepository)(nil)
