package types

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// WikiSourceAttemptUnbound 表示尚未读取 Map 前的源代次，仅允许首次读取计划。
const WikiSourceAttemptUnbound = -1

// WikiIngestFailurePrefix marks error_message written when a document's Wiki
// build ended terminally. The recovery path uses it to tell a wiki-only
// failure (content and indexes are fine, retry Wiki) apart from a parse
// failure (rebuild the document first).
const WikiIngestFailurePrefix = "Wiki ingest failed: "

// EnrichmentFailurePrefix marks error_message written when a document's
// enrichment subtask (summary / question / graph / multimodal) ended
// terminally. Promotion turns a row carrying this prefix into failed instead
// of completed; any other error_message is treated as stale and cleared, so
// a previous attempt's error never fails a fresh one.
const EnrichmentFailurePrefix = "Enrichment failed: "

var (
	// ErrWikiProgressOwnerGone 表示归属已失效或源文档已取消/删除，当前领取可不结算地清理。
	ErrWikiProgressOwnerGone = errors.New("wiki progress owner gone")
	// ErrWikiProgressClaimLost 表示任务已删除或已被其他 worker 重新领取，旧结果不得再落库。
	ErrWikiProgressClaimLost = errors.New("wiki progress claim lost")
	// ErrWikiProgressAlreadyApplied 表示本次页面贡献至少有一项已落库，调用方应重新读取进度。
	ErrWikiProgressAlreadyApplied = errors.New("wiki progress already applied")
	// ErrWikiProgressPlanMissing 表示计划尚未持久化，不能仅凭模型返回标记成功。
	ErrWikiProgressPlanMissing = errors.New("wiki progress plan missing")
	// ErrWikiProgressIncomplete 表示仍有页面或收尾操作未完成，不能消费任务。
	ErrWikiProgressIncomplete = errors.New("wiki progress incomplete")
)

// WikiProgressClaim 绑定一轮领取及其归属；重试可以沿用任务 ID，但领取代次不可沿用。
type WikiProgressClaim struct {
	PendingOpID     int64
	Epoch           int64
	TenantID        uint64
	KnowledgeBaseID string
	KnowledgeID     string
	Op              string
	Attempt         int
	// SourceAttempt 是 Map 开始前观察到的源文档代次；-1 仅用于首次读取。
	SourceAttempt int
}

// WikiIngestMapStep stores one usable model response until the task drains.
// It never authorizes a page write. Only the final plan assigns slugs.
type WikiIngestMapStep struct {
	PendingOpID   int64          `gorm:"primaryKey;autoIncrement:false"`
	SourceAttempt int            `gorm:"primaryKey;autoIncrement:false"`
	RequestHash   string         `gorm:"primaryKey;type:varchar(64)"`
	Payload       []byte         `json:"-" gorm:"not null"`
	PendingOp     *TaskPendingOp `json:"-" gorm:"foreignKey:PendingOpID;references:ID;constraint:OnDelete:CASCADE"`
}

// TableName returns the table used for per-request checkpoints.
func (WikiIngestMapStep) TableName() string { return "wiki_ingest_map_steps" }

// WikiIngestPlan 保存不可变的 Map 输出和最终页面分配；具体 JSON 版本由服务层解释。
type WikiIngestPlan struct {
	LockWaits       int
	PendingOpID     int64           `gorm:"primaryKey;autoIncrement:false"`
	TenantID        uint64          `gorm:"not null"`
	KnowledgeBaseID string          `gorm:"type:varchar(64);not null"`
	KnowledgeID     string          `gorm:"type:varchar(128);not null"`
	Op              string          `gorm:"type:varchar(32);not null"`
	Attempt         int             `gorm:"not null;default:0"`
	SourceAttempt   int             `gorm:"not null;default:0"`
	Payload         json.RawMessage `gorm:"type:jsonb;not null"`
	CreatedAt       time.Time
	PendingOp       *TaskPendingOp `json:"-" gorm:"foreignKey:PendingOpID;references:ID;constraint:OnDelete:CASCADE"`
}

// TableName 指定不可变计划的存储表。
func (WikiIngestPlan) TableName() string { return "wiki_ingest_plans" }

// WikiIngestPageProgress 只保存小型完成回执，不复制页面正文，避免每页写入放大整个计划。
type WikiIngestPageProgress struct {
	Attempts    int
	Correction  bool
	HandedOff   bool
	PendingOpID int64       `gorm:"primaryKey;autoIncrement:false"`
	Slug        string      `gorm:"primaryKey;type:varchar(255)"`
	Applied     bool        `gorm:"not null;default:false"`
	EffectsDone bool        `gorm:"not null;default:false"`
	PageID      string      `gorm:"type:varchar(64);not null;default:''"`
	PageVersion int         `gorm:"not null;default:0"`
	Changed     bool        `gorm:"not null;default:false"`
	OldOutLinks StringArray `gorm:"type:json;not null"`
	NewOutLinks StringArray `gorm:"type:json;not null"`
	UpdatedAt   time.Time
	PendingOp   *TaskPendingOp `json:"-" gorm:"foreignKey:PendingOpID;references:ID;constraint:OnDelete:CASCADE"`
}

// TableName 指定小型页面回执的存储表。
func (WikiIngestPageProgress) TableName() string { return "wiki_ingest_page_progress" }

// Wiki Map 阶段缓存的 stage 标识。键为内容寻址的 (pending_op_id, stage, 输入哈希)。
const (
	// WikiStagePass0 是 Pass 0 段落候选抽取（WikiCandidateSlugPrompt）的输出缓存。
	WikiStagePass0 = "pass0"
	// WikiStagePass0Fallback 是 Pass 0 段落 legacy 回退抽取（WikiKnowledgeExtractPrompt）的输出缓存。
	WikiStagePass0Fallback = "pass0fb"
	// WikiStageCitation 是分块引用（WikiChunkCitationPrompt）逐批的输出缓存。
	WikiStageCitation = "citation"
	// WikiStageSummarySegment 是长文档逐段摘要（WikiSummarySegmentPrompt）的输出缓存，
	// 含失败后拆分出的子段摘要。
	WikiStageSummarySegment = "summary_seg"
	// WikiStageSummarySingle 是单段文档整篇摘要（WikiSummaryPrompt）的输出缓存。
	WikiStageSummarySingle = "summary_one"
	// WikiStageSummaryMerge 是各段摘要合成整篇（WikiSummaryMergePrompt）的输出缓存。
	WikiStageSummaryMerge = "summary_merge"
	// WikiStageTaxonomyPlan 是批级目录规划（WikiTaxonomyPlanPrompt）逐 chunk 的
	// 输出缓存。规划面向整批文档，但缓存行按文档身份落库，键由输入哈希决定，
	// 因此同一批重投时已规划过的 chunk 直接命中、只补未完成的部分。
	WikiStageTaxonomyPlan = "taxonomy_plan"
	// WikiStageDedup 是去重合并（WikiDeduplicationPrompt）的输出缓存。它是 Map
	// 里唯一没有缓存的 LLM 子阶段，失败会静默降级为"不合并"（重复页因此变多），
	// 缓存后重跑可复用同一份合并决定。
	WikiStageDedup = "dedupe"
)

// WikiIngestStageCheckpoint 是 Map 内部单个阶段调用的内容寻址缓存行：以输入哈希
// 为键保存该次 LLM 的原始输出。它只是缓存，不是权威——命中只跳过 LLM 调用，
// 身份预留、目录规划与计划落库仍照常执行；源文档或影响 prompt 的配置变化会改变
// 哈希，旧行不再命中，视为缺失重算。
//
// 键按「文档」（tenant + knowledge_base + knowledge_id）而非 pending_op_id：dead-letter
// 恢复会新建一条 op 行，按 op 键的缓存会随旧行 cascade 丢失；按文档键则跨恢复复用。
type WikiIngestStageCheckpoint struct {
	TenantID        uint64          `gorm:"primaryKey"`
	KnowledgeBaseID string          `gorm:"primaryKey;type:varchar(64)"`
	KnowledgeID     string          `gorm:"primaryKey;type:varchar(128)"`
	Stage           string          `gorm:"primaryKey;type:varchar(32)"`
	InputHash       string          `gorm:"primaryKey;type:varchar(64)"`
	Payload         json.RawMessage `gorm:"type:jsonb;not null"`
	UpdatedAt       time.Time
}

// TableName 指定 Map 阶段缓存的存储表。
func (WikiIngestStageCheckpoint) TableName() string { return "wiki_ingest_stage_checkpoints" }

// WikiIngestPlanState 同时返回冻结的计划和小型回执；没有计划时 Plan 为 nil。
type WikiIngestPlanState struct {
	SourceAttempt int
	Plan          *WikiIngestPlan
	Pages         []WikiIngestPageProgress
}

// WikiPageProgressCommit 仅授权一个 slug 的本批贡献与页面写入原子提交。
type WikiPageProgressCommit struct {
	// Nonempty only on the source-scoped write path. Empty content deletes a section.
	Contributions []WikiPageContribution
	Claims        []WikiProgressClaim
	Slug          string
}

type wikiPageProgressCommitKey struct{}

type wikiProgressClaimsKey struct{}

// WithWikiProgressClaims 将持久交接绑定到原领取集合；显式空集合不能降级为普通入队。
func WithWikiProgressClaims(ctx context.Context, claims []WikiProgressClaim) context.Context {
	return context.WithValue(ctx, wikiProgressClaimsKey{}, append([]WikiProgressClaim(nil), claims...))
}

// WikiProgressClaimsFromContext 返回交接的授权要求，仓储必须在每次实际写入的事务中复验。
func WikiProgressClaimsFromContext(ctx context.Context) ([]WikiProgressClaim, bool) {
	claims, ok := ctx.Value(wikiProgressClaimsKey{}).([]WikiProgressClaim)
	return claims, ok
}

// WithWikiPageProgressCommit 复制领取集合，避免调用方之后改切片而改变事务的归属。
func WithWikiPageProgressCommit(ctx context.Context, commit *WikiPageProgressCommit) context.Context {
	if commit == nil {
		return context.WithValue(ctx, wikiPageProgressCommitKey{}, (*WikiPageProgressCommit)(nil))
	}
	copyCommit := *commit
	copyCommit.Contributions = append([]WikiPageContribution(nil), commit.Contributions...)
	for i := range copyCommit.Contributions {
		c := &copyCommit.Contributions[i]
		c.Page = nil
		c.ChunkRefs = append(StringArray{}, c.ChunkRefs...)
	}
	copyCommit.Claims = append([]WikiProgressClaim(nil), commit.Claims...)
	return context.WithValue(ctx, wikiPageProgressCommitKey{}, &copyCommit)
}

// WikiPageProgressCommitFromContext 供仓储读取本页提交要求；普通页面写入没有此要求。
func WikiPageProgressCommitFromContext(ctx context.Context) *WikiPageProgressCommit {
	commit, _ := ctx.Value(wikiPageProgressCommitKey{}).(*WikiPageProgressCommit)
	return commit
}

// WithoutWikiPageProgressCommit 清除本页上下文，反链等其他页面写入不得继承本页完成回执。
func WithoutWikiPageProgressCommit(ctx context.Context) context.Context {
	return WithWikiPageProgressCommit(ctx, nil)
}

// WikiPageProgressSnapshot 校验正文和元数据快照，不把反链维护或时间刷新误判为页面贡献变化。
// JSON 数字保留原字面值，避免大整数被浮点转换抹平；格式差异最多造成保守的冲突。
func WikiPageProgressSnapshot(page *WikiPage) (string, error) {
	if page == nil {
		return "", errors.New("wiki progress snapshot requires a page")
	}
	snapshot := *page
	snapshot.ProgressSnapshot = ""
	snapshot.Contributions = nil
	snapshot.CreatedAt = time.Time{}
	snapshot.UpdatedAt = time.Time{}
	snapshot.DeletedAt.Time = time.Time{}
	snapshot.DeletedAt.Valid = false
	snapshot.InLinks = nil
	snapshot.Aliases = append(StringArray{}, page.Aliases...)
	snapshot.CategoryPath = append(StringArray{}, page.CategoryPath...)
	snapshot.SourceRefs = append(StringArray{}, page.SourceRefs...)
	snapshot.ChunkRefs = append(StringArray{}, page.ChunkRefs...)
	snapshot.OutLinks = append(StringArray{}, page.OutLinks...)
	if len(page.PageMetadata) != 0 {
		if !json.Valid(page.PageMetadata) {
			return "", errors.New("wiki progress snapshot has invalid page metadata")
		}
		decoder := json.NewDecoder(bytes.NewReader(page.PageMetadata))
		decoder.UseNumber()
		var metadata interface{}
		if err := decoder.Decode(&metadata); err != nil {
			return "", err
		}
		normalized, err := json.Marshal(metadata)
		if err != nil {
			return "", err
		}
		snapshot.PageMetadata = JSON(normalized)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

// ErrWikiPageBudget prevents additional generation for an exhausted page.
var ErrWikiPageBudget = errors.New("wiki page attempt limit reached")

// WikiIngestResult survives consumption of a pending operation. Checkpoint is
// private source material, never returned in the document list or task payload.
type WikiIngestResult struct {
	KnowledgeID     string `gorm:"primaryKey"`
	TenantID        uint64
	KnowledgeBaseID string
	SourceAttempt   int
	PendingOpID     int64
	Status          string
	Attempts        int
	ModelCalls      int64
	ReportedCalls   int64
	Tokens          int64
	PageRetries     int
	PagesDone       int
	PagesTotal      int
	LastError       string
	DeadLetterID    *int64
	Checkpoint      json.RawMessage `gorm:"type:jsonb" json:"-"`
	UpdatedAt       time.Time
}
