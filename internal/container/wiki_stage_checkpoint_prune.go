package container

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// wikiStageCheckpointRetention bounds how long an uncompleted document's Map
// checkpoints survive; only a successful finalize removes them sooner.
const wikiStageCheckpointRetention = 7 * 24 * time.Hour

// pruneStaleWikiStageCheckpoints bounds the per-document Map checkpoints: a
// document that never completes (keeps failing / being dead-lettered and never
// retried) would otherwise leave its content-addressed cache rows forever. A
// successful finalize deletes them sooner; this age prune bounds the rest.
func pruneStaleWikiStageCheckpoints(ctx context.Context, db *gorm.DB) {
	if pruned := db.WithContext(ctx).
		Where("updated_at < ?", time.Now().UTC().Add(-wikiStageCheckpointRetention)).
		Delete(&types.WikiIngestStageCheckpoint{}); pruned.Error != nil {
		logger.Warnf(ctx, "[WikiRecovery] failed to prune stale stage checkpoints: %v", pruned.Error)
	} else if pruned.RowsAffected > 0 {
		logger.Infof(ctx, "[WikiRecovery] pruned %d stale stage checkpoint row(s)", pruned.RowsAffected)
	}
}
