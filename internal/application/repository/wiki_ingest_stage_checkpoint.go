package repository

import (
	"context"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Tencent/WeKnora/internal/types"
)

// LoadWikiStageCheckpoints 读取某个文档的全部 Map 阶段缓存行。
//
// 键按「文档」（tenant + kb + knowledge_id），刻意不做领取代次校验：缓存是内容寻址的，
// 同一文档的旧缓存行即使来自更早的领取/重试/dead-letter 恢复，只要输入哈希命中就依然
// 有效，正是我们要跨重启复用的东西。失主隔离由 Save 端的代次锁与 ingest 主流程负责。
func (r *taskPendingOpsRepository) LoadWikiStageCheckpoints(
	ctx context.Context,
	claim types.WikiProgressClaim,
) ([]types.WikiIngestStageCheckpoint, error) {
	var rows []types.WikiIngestStageCheckpoint
	err := r.db.WithContext(ctx).
		Where("tenant_id = ? AND knowledge_base_id = ? AND knowledge_id = ?",
			claim.TenantID, claim.KnowledgeBaseID, claim.KnowledgeID).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// SaveWikiStageCheckpoints 在确认领取仍有效后幂等写入缓存行。同键重复写入时用新
// 载荷覆盖旧行：内容寻址意味着同一输入通常得到同一输出，但旧二进制可能缓存了未经
// 校验的坏载荷（例如不可解析的 taxonomy 规划），覆盖是修复它们的唯一途径。失主返回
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
			// 身份字段以 claim 为准，避免写错归属。
			rows[i].TenantID = claim.TenantID
			rows[i].KnowledgeBaseID = claim.KnowledgeBaseID
			rows[i].KnowledgeID = claim.KnowledgeID
			if err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{
					{Name: "tenant_id"}, {Name: "knowledge_base_id"}, {Name: "knowledge_id"},
					{Name: "stage"}, {Name: "input_hash"},
				},
				DoUpdates: clause.AssignmentColumns([]string{"payload", "updated_at"}),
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
