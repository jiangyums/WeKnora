package interfaces

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

// WikiIngestProgressRepository 是持久队列的可选扩展；旧队列接口与其他任务类型无需改变。
type WikiIngestProgressRepository interface {
	// DrainWikiIngest preserves resumable work before disabling automatic generation.
	DrainWikiIngest(context.Context, string, time.Time) ([]string, error)
	// Map steps are scoped to the active claim and source generation.
	LoadWikiMapSteps(context.Context, types.WikiProgressClaim) ([]types.WikiIngestMapStep, error)
	SaveWikiMapStep(context.Context, types.WikiProgressClaim, string, []byte) error
	// LoadWikiIngestPlan 验证领取代次和归属，再读取冻结计划及页面回执。
	LoadWikiIngestPlan(ctx context.Context, claim types.WikiProgressClaim) (*types.WikiIngestPlanState, error)
	// SaveWikiIngestPlan 首次原子保存计划与全部 slug；并发调用返回首次成功写入的版本。
	SaveWikiIngestPlan(
		ctx context.Context,
		claim types.WikiProgressClaim,
		payload json.RawMessage,
		slugs []string,
	) (*types.WikiIngestPlanState, error)
	// UpdateWikiIngestPlanPayload 在计划已落库后原子替换其 payload（例如目录规划
	// 完成后的 folder 映射与完成标记），授权与 SaveWikiIngestPlan 相同：校验领取代次
	// 与归属，且要求计划仍属于当前来源代次。
	UpdateWikiIngestPlanPayload(ctx context.Context, claim types.WikiProgressClaim, payload json.RawMessage) error
	// LoadWikiPageReceipt verifies the claim and reads just the requested page.
	LoadWikiPageReceipt(context.Context, types.WikiProgressClaim, string) (types.WikiIngestPageProgress, error)
	// CompleteWikiPageNoop 仅用于已确认无需写页面的成功分支，不用于模型失败或延后写入。
	CompleteWikiPageNoop(ctx context.Context, commit types.WikiPageProgressCommit) error
	// FinishWikiPageEffects 在页面已落库且反链等收尾成功后记录完成。
	FinishWikiPageEffects(ctx context.Context, commit types.WikiPageProgressCommit) error
	// ReleaseWikiIngestClaims 只释放仍属于调用方的领取，不干扰重新领取的 worker。
	ReleaseWikiIngestClaims(ctx context.Context, claims []types.WikiProgressClaim) error
	// IncrWikiIngestFailCount 只增加当前领取的失败次数；失主返回 ErrWikiProgressClaimLost。
	IncrWikiIngestFailCount(ctx context.Context, claim types.WikiProgressClaim) (int, error)
	// ReserveWikiAttempt charges before work so a crash or fresh trigger cannot reset the limit.
	ReserveWikiAttempt(context.Context, types.WikiProgressClaim, int) (int, bool, error)
	DeferWikiLock(context.Context, types.WikiProgressClaim, int) (bool, error)
	ReserveWikiPage(context.Context, types.WikiPageProgressCommit, int, bool) error
	RecordWikiUsage(context.Context, []types.WikiProgressClaim, int, int) error
	FailWikiIngestClaim(context.Context, types.WikiProgressClaim, string, *types.WikiIngestPlanState) (bool, error)
	// SettleWikiIngestClaim 原子消费任务并按需释放一个文档子任务计数。discard 仅供明确终止清理。
	// 返回 false 表示任务已删除或失主；正常消费要求所有页面及收尾已完成。
	SettleWikiIngestClaim(ctx context.Context, claim types.WikiProgressClaim, finalize, discard bool) (bool, error)
	// LoadWikiStageCheckpoints 读取本轮领取对应文档的 Map 阶段内容寻址缓存。
	// 缓存按 pending_op_id 存储，跨重试/重启复用；读取失败不应阻断 ingest，调用方可忽略。
	LoadWikiStageCheckpoints(ctx context.Context, claim types.WikiProgressClaim) ([]types.WikiIngestStageCheckpoint, error)
	// SaveWikiStageCheckpoints 幂等写入缓存行（同键不覆盖）；失主返回 ErrWikiProgressClaimLost。
	// 它只保存可重算的原始输出，不参与权威计划语义。
	SaveWikiStageCheckpoints(ctx context.Context, claim types.WikiProgressClaim, rows []types.WikiIngestStageCheckpoint) error
}
