package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	apprepo "github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/logger"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// 计划格式单独版本化；未知版本必须保留队列，不能重新生成并覆盖已完成的贡献。
const wikiIngestPlanVersion = 1

// wikiDurablePlan 只保存可恢复的数据，不序列化进程内的 span、锁或缓存。
type wikiDurablePlan struct {
	Version        int
	Document       *wikiDurableDocument
	Updates        []SlugUpdate
	Folders        []string
	PlannedFolders map[string]string
	// TaxonomyDone 标记目录规划已把 folder 映射写回本计划。Map 被跳过的后续
	// 轮次据此整体跳过规划，而不必再读一遍（已缓存的）chunk 检查点。
	TaxonomyDone bool
	// Degraded / Degradation 记录 Map 有多少内容没抽出来（pass0 失败段数/总数、
	// 原因）。降级完成的构建据此向用户显式报告，而不是静默成功。
	Degraded    bool   `json:"degraded,omitempty"`
	Degradation string `json:"degradation,omitempty"`
	// NeedsRemap 让下一次交付重跑 Map（只补失败段：成功段命中检查点）。
	// /wiki/retry 对 Degraded 的文档置位，Map 完成后清除。
	NeedsRemap bool `json:"needs_remap,omitempty"`
}

type wikiDurableDocument struct {
	KnowledgeID string
	DocTitle    string
	Summary     string
	Pages       []wikiIngestPageRef
	MapStats    types.JSONMap
}

// wikiProgressBatch 仅属于本轮领取，不放进跨批共享的 service 状态。
type wikiProgressBatch struct {
	unsaved  map[int64]*types.WikiIngestPlanState
	attempts map[int64]int
	stopped  sync.Map
	// A batch resolves one synthesis model. A new delivery can use corrected credentials.
	authFailed    atomic.Bool
	claimErr      error
	prepareFailed []WikiPendingOp
	busy          sync.Map
	lockDeferred  bool
	otherFailure  sync.Map
	stage         string
	repo          interfaces.WikiIngestProgressRepository
	claims        map[int64]types.WikiProgressClaim
	canonical     map[string]WikiPendingOp
	states        map[int64]*types.WikiIngestPlanState
	settlement    *wikiDocumentSettlement
	publications  wikiProgressPublisher
}

// handoffContext 将批尾的聚合副作用绑定到全部剩余计划，不能借一个活领取代表失效文档。
// 已提前结算的快文档不参与；任一剩余授权失效只保守拒绝批尾新写，留待恢复。
func (b *wikiProgressBatch) handoffContext(ctx context.Context) context.Context {
	var claims []types.WikiProgressClaim
	for _, op := range b.canonical {
		if b.settlement.isSettled(op.dbID) || b.settlement.isHandedOff(op.dbID) {
			continue
		}
		if state := b.states[op.dbID]; state != nil && state.Plan != nil {
			claims = append(claims, b.claims[op.dbID])
		}
	}
	return types.WithWikiProgressClaims(ctx, claims)
}

// claimWikiProgressBatch 在 Lite 模式也使用持久领取，旧进程晚返回时由代次拒绝写入。
func (s *wikiIngestService) claimWikiProgressBatch(
	ctx context.Context,
	payload WikiIngestPayload,
	limit int,
) ([]WikiPendingOp, []int64, *wikiProgressBatch, error) {
	if limit <= 0 {
		limit = wikiMaxDocsPerBatch
	}
	var rows []*types.TaskPendingOp
	var err error
	if payload.KnowledgeID != "" {
		// 指定文档仍走同一套持久计划恢复，只限制领取范围；不能退回普通批次。
		claimer, ok := s.pendingRepo.(interfaces.TaskPendingOpsKnowledgeClaimer)
		if !ok {
			return nil, nil, nil, errors.New("wiki ingest: selected document claims are unavailable")
		}
		rows, err = claimer.ClaimKnowledge(
			ctx, wikiTaskType, wikiTaskScope, payload.KnowledgeBaseID, payload.KnowledgeID,
			time.Now().UTC().Add(-wikiClaimLifetime()),
		)
	} else {
		rows, err = s.pendingRepo.ClaimBatch(
			ctx, wikiTaskType, wikiTaskScope, payload.KnowledgeBaseID, limit,
			time.Now().UTC().Add(-wikiClaimLifetime()),
		)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	b := &wikiProgressBatch{
		repo: s.progressRepo, attempts: make(map[int64]int), stage: "planning",
		claims:    make(map[int64]types.WikiProgressClaim),
		canonical: make(map[string]WikiPendingOp),
		states:    make(map[int64]*types.WikiIngestPlanState),
	}
	ops, ids := s.decodePendingRows(ctx, rows)
	for _, r := range rows {
		var op WikiPendingOp
		_ = json.Unmarshal(r.Payload, &op)
		b.claims[r.ID] = types.WikiProgressClaim{
			PendingOpID:     r.ID,
			SourceAttempt:   types.WikiSourceAttemptUnbound,
			Epoch:           r.ClaimEpoch,
			TenantID:        r.TenantID,
			KnowledgeBaseID: r.ScopeID,
			KnowledgeID:     r.DedupKey,
			Op:              r.Op,
			Attempt:         op.Attempt,
		}
	}
	validOps := make([]WikiPendingOp, 0, len(ops))
	for _, op := range ops {
		b.canonical[op.KnowledgeID] = op
		state, loadErr := b.repo.LoadWikiIngestPlan(ctx, b.claims[op.dbID])
		if errors.Is(loadErr, types.ErrWikiProgressOwnerGone) {
			// 删除/移走遗留的队列不能拖住同批有效文档；不释放新归属的计数。
			var discardErrors []error
			// 去重只保留最后一条执行，但失效源的同批旧行也必须清理，不能留下 fresh claim。
			for id, claim := range b.claims {
				if claim.KnowledgeID != op.KnowledgeID {
					continue
				}
				if _, err := b.repo.SettleWikiIngestClaim(ctx, claim, false, true); err != nil {
					discardErrors = append(discardErrors, err)
				} else {
					delete(b.claims, id)
				}
			}
			if len(discardErrors) == 0 {
				delete(b.canonical, op.KnowledgeID)
				continue
			}
			loadErr = errors.Join(discardErrors...)
		}
		if errors.Is(loadErr, types.ErrWikiProgressClaimLost) {
			delete(b.claims, op.dbID)
			delete(b.canonical, op.KnowledgeID)
			continue
		}
		if loadErr != nil {
			b.rejectDocument(ctx, op, loadErr)
			continue
		}
		claim := b.claims[op.dbID]
		claim.SourceAttempt = state.SourceAttempt
		if state.Plan != nil {
			claim.SourceAttempt = state.Plan.SourceAttempt
		}
		b.claims[op.dbID] = claim
		count, allowed, err := b.repo.ReserveWikiAttempt(ctx, claim, wikiDocumentAttempts)
		if err == nil && !allowed {
			err = b.fail(ctx, claim, "Wiki retry limit reached after interrupted work")
			if err == nil {
				delete(b.canonical, op.KnowledgeID)
				for id, c := range b.claims {
					if c.KnowledgeID == op.KnowledgeID {
						delete(b.claims, id)
					}
				}
				continue
			}
		}
		if err != nil {
			b.rejectDocument(ctx, op, err)
			continue
		}
		b.attempts[op.dbID] = count
		b.states[op.dbID] = state
		validOps = append(validOps, op)
	}
	if len(validOps) == 0 {
		// 外层空批次会在安装异常退出 defer 前返回，必须在这里释放仍归本轮的其余行。
		releaseCtx, cancel := wikiIngestCleanupContext(ctx)
		err := errors.Join(b.claimErr, b.release(releaseCtx))
		cancel()
		if err != nil {
			return nil, nil, nil, err
		}
	}
	remainingIDs := ids[:0]
	for _, id := range ids {
		if _, ok := b.claims[id]; ok {
			remainingIDs = append(remainingIDs, id)
		}
	}
	return validOps, remainingIDs, b, nil
}

// Keep a broken archive or claim out of this delivery. Report the error after
// healthy siblings settle so the task queue can retry the failed work with backoff.
func (b *wikiProgressBatch) rejectDocument(ctx context.Context, op WikiPendingOp, cause error) {
	var rejected []types.WikiProgressClaim
	for id, c := range b.claims {
		if c.KnowledgeID == op.KnowledgeID {
			rejected = append(rejected, c)
			delete(b.claims, id)
		}
	}
	delete(b.canonical, op.KnowledgeID)
	cleanup, cancel := wikiIngestCleanupContext(ctx)
	defer cancel()
	b.claimErr = errors.Join(b.claimErr, cause, b.repo.ReleaseWikiIngestClaims(cleanup, rejected))
}

func (b *wikiProgressBatch) release(ctx context.Context) error {
	claims := make([]types.WikiProgressClaim, 0, len(b.claims))
	for _, c := range b.claims {
		if b.settlement != nil && b.settlement.isSettled(c.PendingOpID) {
			continue
		}
		claims = append(claims, c)
	}
	return b.repo.ReleaseWikiIngestClaims(ctx, claims)
}

func (b *wikiProgressBatch) restored(op WikiPendingOp) bool {
	if b == nil {
		return false
	}
	state := b.states[op.dbID]
	if state == nil || state.Plan == nil {
		return false
	}
	// A plan flagged needs_remap re-runs Map even though a plan exists: the
	// user asked to fill the segments that never extracted. Checkpoints make
	// that re-run cheap (already-extracted segments are cache hits).
	plan, err := decodeWikiDurablePlan(state)
	if err != nil || plan.NeedsRemap {
		return false
	}
	return true
}

// seedStageCheckpoints 在 Map 启动前为每个仍归本轮的可恢复文档建好内容寻址缓存
// 句柄。之后并发 Map worker 只读该映射，无需加锁；重启后未完成的段落/批次会命中
// 缓存被跳过，从而只补缺失的部分而不重跑整段。没有持久仓库时留空，缓存自然禁用。
func (b *wikiProgressBatch) seedStageCheckpoints(ctx context.Context, batchCtx *WikiBatchContext) {
	if b == nil || b.repo == nil || batchCtx == nil {
		return
	}
	cps := make(map[int64]*wikiStageCheckpoint, len(b.claims))
	for id, claim := range b.claims {
		cps[id] = newWikiStageCheckpoint(ctx, b.repo, claim)
	}
	batchCtx.stageCheckpoints = cps
}

// taxonomyCheckpoint 选出批级目录规划使用的阶段缓存句柄。规划覆盖整批文档，但缓存行
// 按「文档身份」落库（tenant + kb + knowledge_id），所以锚点只能由本批的文档集合决定：
// 取 knowledge_id 字典序最小的入库领取，而不是跟随触发文档或领取 id 顺序。同一批文档
// 无论由哪条队列触发、以何种顺序领取，都落到同一个锚点，跨投递命中同一批规划结果；
// 成员变化则锚点变化、自然重算（纯缓存语义）。没有持久领取时返回 nil，规划照常执行
// 但不缓存。
func (b *wikiProgressBatch) taxonomyCheckpoint(batchCtx *WikiBatchContext) *wikiStageCheckpoint {
	if b == nil || batchCtx == nil || len(b.claims) == 0 {
		return nil
	}
	var anchorID int64
	anchor := ""
	for id, claim := range b.claims {
		if claim.Op != WikiOpIngest {
			continue
		}
		if anchor == "" || claim.KnowledgeID < anchor || (claim.KnowledgeID == anchor && id < anchorID) {
			anchor, anchorID = claim.KnowledgeID, id
		}
	}
	if anchor == "" {
		return nil
	}
	return batchCtx.StageCheckpoint(anchorID)
}

func decodeWikiDurablePlan(state *types.WikiIngestPlanState) (*wikiDurablePlan, error) {
	if state == nil || state.Plan == nil {
		return nil, types.ErrWikiProgressPlanMissing
	}
	var plan wikiDurablePlan
	if err := json.Unmarshal(state.Plan.Payload, &plan); err != nil {
		return nil, fmt.Errorf("decode wiki plan: %w", err)
	}
	if plan.Version != wikiIngestPlanVersion {
		return nil, fmt.Errorf("unsupported wiki plan version %d", plan.Version)
	}
	return &plan, nil
}

func lostWikiProgress(err error) bool {
	return errors.Is(err, types.ErrWikiProgressClaimLost) || errors.Is(err, types.ErrWikiProgressOwnerGone)
}

// prepare 冻结 Map/目录结果，然后只把未应用的贡献交给 Reduce；已完成页仍参与批次收尾。
func (b *wikiProgressBatch) prepare(
	ctx context.Context,
	s *wikiIngestService,
	ops,
	failed []WikiPendingOp,
	docs []*docIngestResult,
	updates map[string][]SlugUpdate,
	foldersByKID map[string][]string,
	batchCtx *WikiBatchContext,
) (map[string][]SlugUpdate, []*docIngestResult, []string, error) {
	if batchCtx.PlannedFolderID == nil {
		batchCtx.PlannedFolderID = make(map[string]string)
	}
	failedIDs := make(map[int64]bool, len(failed))
	for _, op := range failed {
		failedIDs[op.dbID] = true
	}
	docByID := make(map[string]*docIngestResult, len(docs))
	for _, doc := range docs {
		if doc != nil {
			docByID[doc.KnowledgeID] = doc
		}
	}
	pending := make(map[string][]SlugUpdate)
	var recoveredDocs []*docIngestResult
	var prepareErrors []error
	affectedSet := make(map[string]bool)
	for _, op := range ops {
		if failedIDs[op.dbID] {
			delete(b.canonical, op.KnowledgeID)
			continue
		}
		doc := docByID[op.KnowledgeID]
		group, recovered, changed, err := b.prepareDocument(
			ctx, s, op, doc, updates, foldersByKID[op.KnowledgeID], batchCtx,
		)
		if err != nil {
			// Only fully prepared documents may publish or hand off pages. Retain
			// the claim for the normal per-document retry/archival path.
			delete(b.canonical, op.KnowledgeID)
			delete(b.states, op.dbID)
			if doc != nil && doc.WikiSpan != nil {
				cleanup, cancel := wikiIngestCleanupContext(ctx)
				s.tracker().FailSpan(cleanup, doc.WikiSpan, "WIKI_PLAN_FAILED", "Could not prepare Wiki plan", err)
				cancel()
			}
			b.prepareFailed = append(b.prepareFailed, op)
			prepareErrors = append(prepareErrors, fmt.Errorf("prepare Wiki document %s: %w", op.KnowledgeID, err))
			continue
		}
		for _, u := range group {
			pending[u.Slug] = append(pending[u.Slug], u)
		}
		if recovered != nil {
			recoveredDocs = append(recoveredDocs, recovered)
		}
		for _, slug := range changed {
			affectedSet[slug] = true
		}
	}
	affected := make([]string, 0, len(affectedSet))
	for slug := range affectedSet {
		affected = append(affected, slug)
	}
	sort.Strings(affected)
	return pending, recoveredDocs, affected, errors.Join(prepareErrors...)
}

// wikiSlugUpdatesForDocument extracts one document's own updates from the
// batch-level slug map (each group may hold contributions from several docs).
func wikiSlugUpdatesForDocument(updates map[string][]SlugUpdate, knowledgeID string) []SlugUpdate {
	if len(updates) == 0 {
		return nil
	}
	out := make([]SlugUpdate, 0, len(updates))
	for _, group := range updates {
		for _, u := range group {
			if u.KnowledgeID == knowledgeID {
				out = append(out, u)
			}
		}
	}
	return out
}

// buildWikiPlanPayload renders one document's frozen Map artifact: the document
// summary/pages plus its own slug updates, and the sorted slug list the
// repository keys the plan and its receipts by. folders are only meaningful for
// retract ops. plannedFolders carries the Taxonomy mapping when the caller has
// it (prepare time) and is empty when the artifact is frozen at Map time.
func buildWikiPlanPayload(
	knowledgeID string,
	doc *docIngestResult,
	docUpdates []SlugUpdate,
	folders []string,
	plannedFolders map[string]string,
	taxonomyDone bool,
	degraded bool,
	degradation string,
	needsRemap bool,
) (json.RawMessage, []string, error) {
	plan := wikiDurablePlan{
		Version:        wikiIngestPlanVersion,
		Folders:        append([]string(nil), folders...),
		PlannedFolders: make(map[string]string),
		TaxonomyDone:   taxonomyDone,
		Degraded:       degraded,
		Degradation:    degradation,
		NeedsRemap:     needsRemap,
	}
	if doc != nil {
		plan.Document = &wikiDurableDocument{
			KnowledgeID: doc.KnowledgeID,
			DocTitle:    doc.DocTitle,
			Summary:     doc.Summary,
			Pages:       doc.Pages,
			MapStats:    doc.MapStats,
		}
	}
	slugs := make([]string, 0, len(docUpdates))
	seen := make(map[string]bool, len(docUpdates))
	for _, u := range docUpdates {
		plan.Updates = append(plan.Updates, u)
		if !seen[u.Slug] {
			seen[u.Slug] = true
			slugs = append(slugs, u.Slug)
			plan.PlannedFolders[u.Slug] = plannedFolders[u.Slug]
		}
	}
	sort.Strings(slugs)
	if plan.Document != nil {
		// 文档索引也冻结规范化之后的 slug，避免恢复时仍指向 Map 的临时拼写。
		refs := make(map[string]string)
		for _, ref := range plan.Document.Pages {
			refs[ref.Slug] = ref.Title
		}
		for _, u := range plan.Updates {
			if _, exists := refs[u.Slug]; exists {
				continue
			}
			switch u.Type {
			case types.WikiPageTypeEntity, types.WikiPageTypeConcept:
				refs[u.Slug] = u.Item.Name
			case "summary":
				refs[u.Slug] = u.DocTitle
			}
		}
		plan.Document.Pages = nil
		for _, slug := range slugs {
			if title, ok := refs[slug]; ok {
				plan.Document.Pages = append(plan.Document.Pages, wikiIngestPageRef{Slug: slug, Title: title})
			}
		}
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		return nil, nil, err
	}
	return raw, slugs, nil
}

func degradationDetail(failedSegs, totalSegs int) string {
	if failedSegs <= 0 {
		return ""
	}
	return fmt.Sprintf("pass0: %d/%d segments failed", failedSegs, totalSegs)
}

// persistMapStates freezes each document's Map artifact as soon as Map (and the
// identity remap) is done, before Taxonomy or Reduce run. The durable plan is
// what lets a later delivery skip Map entirely (see restored()): without this
// early write a round that dies in Taxonomy or Reduce leaves only per-call
// checkpoints, so the next round walks Pass 0/citations/summaries again even
// though nothing about the document changed. Planned folders stay empty here;
// Taxonomy's own per-chunk cache makes a later re-plan cheap, and prepare()
// merges the fresh mapping into the round that plans it.
func (b *wikiProgressBatch) persistMapStates(
	ctx context.Context,
	ops,
	failed []WikiPendingOp,
	docs []*docIngestResult,
	updates map[string][]SlugUpdate,
	foldersByKID map[string][]string,
	degradedByKID *sync.Map,
) {
	if b == nil || b.repo == nil {
		return
	}
	failedIDs := make(map[int64]bool, len(failed))
	for _, op := range failed {
		failedIDs[op.dbID] = true
	}
	docByID := make(map[string]*docIngestResult, len(docs))
	for _, doc := range docs {
		if doc != nil {
			docByID[doc.KnowledgeID] = doc
		}
	}
	for _, op := range ops {
		if failedIDs[op.dbID] || op.Op != WikiOpIngest {
			continue
		}
		// A needs_remap plan is re-frozen from this round's fresh Map: the
		// user asked to fill the segments that never extracted, and the new
		// plan must clear the flag (and re-plan taxonomy for new slugs).
		if state := b.states[op.dbID]; state != nil && state.Plan != nil {
			if plan, err := decodeWikiDurablePlan(state); err == nil && !plan.NeedsRemap {
				continue // already frozen (this round, an earlier one, or a resume)
			}
		}
		doc := docByID[op.KnowledgeID]
		docUpdates := wikiSlugUpdatesForDocument(updates, op.KnowledgeID)
		if doc == nil && len(docUpdates) == 0 {
			continue
		}
		failedSegs, totalSegs := 0, 0
		if v, ok := degradedByKID.Load(op.KnowledgeID); ok {
			pair := v.([2]int)
			failedSegs, totalSegs = pair[0], pair[1]
		}
		raw, slugs, err := buildWikiPlanPayload(
			op.KnowledgeID, doc, docUpdates, foldersByKID[op.KnowledgeID], nil, false,
			failedSegs > 0, degradationDetail(failedSegs, totalSegs), false,
		)
		if err != nil {
			logger.Warnf(ctx, "wiki ingest: could not build plan for %s: %v", op.KnowledgeID, err)
			continue
		}
		claim := b.claims[op.dbID]
		for attempt := 1; attempt <= 3; attempt++ {
			state, saveErr := b.repo.SaveWikiIngestPlan(ctx, claim, raw, slugs)
			if saveErr == nil {
				b.states[op.dbID] = state
				break
			}
			err = saveErr
			if ctx.Err() != nil || lostWikiProgress(saveErr) || attempt == 3 {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(attempt) * 200 * time.Millisecond):
			}
		}
		if err != nil {
			// Not fatal: prepare() writes the plan again later if needed, and
			// repeating Map cannot fix a plan-write failure.
			logger.Warnf(ctx, "wiki ingest: early plan write failed for %s: %v", op.KnowledgeID, err)
			continue
		}
		logger.Infof(ctx, "wiki ingest: froze the Map plan for %s (%d slugs) before taxonomy", op.KnowledgeID, len(slugs))
	}
}

// taxonomyDoneEverywhere reports whether every ingest op in the batch already
// carries a plan whose directory mapping was written back. When true (and this
// round ran no Map), the planner can be skipped entirely instead of re-reading
// its own cached chunks.
func (b *wikiProgressBatch) taxonomyDoneEverywhere(ops []WikiPendingOp) bool {
	if b == nil || len(ops) == 0 {
		return false
	}
	for _, op := range ops {
		if op.Op != WikiOpIngest {
			return false
		}
		state := b.states[op.dbID]
		if state == nil || state.Plan == nil {
			return false
		}
		plan, err := decodeWikiDurablePlan(state)
		if err != nil || !plan.TaxonomyDone {
			return false
		}
	}
	return true
}

// taxonomyUpdates merges this round's Map outputs with the slug updates frozen
// in restored plans. A Map-skipped round carries no fresh slugUpdates, so the
// planner would see an empty item set and report a vacuous complete, stamping
// TaxonomyDone on a plan whose chunks were never planned. Rebuilding the input
// from the frozen plan lets a later round resume the remaining chunks instead.
func (b *wikiProgressBatch) taxonomyUpdates(
	ctx context.Context, restored []WikiPendingOp, updates map[string][]SlugUpdate,
) map[string][]SlugUpdate {
	if b == nil || len(restored) == 0 {
		return updates
	}
	merged := make(map[string][]SlugUpdate, len(updates))
	for slug, group := range updates {
		merged[slug] = group
	}
	for _, op := range restored {
		if op.Op != WikiOpIngest {
			continue
		}
		state := b.states[op.dbID]
		if state == nil || state.Plan == nil {
			continue
		}
		plan, err := decodeWikiDurablePlan(state)
		if err != nil {
			logger.Warnf(ctx, "wiki ingest: decode frozen plan for taxonomy %s: %v", op.KnowledgeID, err)
			continue
		}
		for _, u := range plan.Updates {
			merged[u.Slug] = append(merged[u.Slug], u)
		}
	}
	return merged
}

// persistPlannedTaxonomy writes the directory planner's slug → folder mapping
// back into each document's frozen plan, and marks the plan done only when the
// pass actually planned EVERY chunk. A partial pass (a failed chunk, an expiring
// budget) still persists the mappings it learned, but leaves TaxonomyDone unset
// so a later round resumes the remaining chunks instead of skipping them forever.
// Failures are warnings only; prepare() still applies the in-memory mapping to
// this round's pages.
func (b *wikiProgressBatch) persistPlannedTaxonomy(
	ctx context.Context, ops []WikiPendingOp, planned map[string]string, complete bool,
) {
	if b == nil || b.repo == nil {
		return
	}
	if len(planned) == 0 && !complete {
		// Nothing learned and nothing to mark: skip the write entirely.
		return
	}
	for _, op := range ops {
		if op.Op != WikiOpIngest {
			continue
		}
		state := b.states[op.dbID]
		if state == nil || state.Plan == nil {
			continue
		}
		durable, err := decodeWikiDurablePlan(state)
		if err != nil || durable.TaxonomyDone {
			continue
		}
		for _, u := range durable.Updates {
			if folder := planned[u.Slug]; folder != "" {
				durable.PlannedFolders[u.Slug] = folder
			}
		}
		durable.TaxonomyDone = complete
		raw, err := json.Marshal(durable)
		if err != nil {
			logger.Warnf(ctx, "wiki ingest: marshal planned folders for %s: %v", op.KnowledgeID, err)
			continue
		}
		if err := b.repo.UpdateWikiIngestPlanPayload(ctx, b.claims[op.dbID], raw); err != nil {
			logger.Warnf(ctx, "wiki ingest: persist planned folders for %s: %v", op.KnowledgeID, err)
			continue
		}
		state.Plan.Payload = raw
	}
}

func (b *wikiProgressBatch) prepareDocument(
	ctx context.Context, s *wikiIngestService, op WikiPendingOp, doc *docIngestResult,
	updates map[string][]SlugUpdate, folders []string, batchCtx *WikiBatchContext,
) ([]SlugUpdate, *docIngestResult, []string, error) {
	var pending []SlugUpdate
	var recovered *docIngestResult
	var affected []string
	claim := b.claims[op.dbID]
	state := b.states[op.dbID]
	if state == nil || state.Plan == nil {
		raw, slugs, err := buildWikiPlanPayload(
			op.KnowledgeID, doc, wikiSlugUpdatesForDocument(updates, op.KnowledgeID),
			folders, batchCtx.PlannedFolderID, true, false, "", false,
		)
		if err != nil {
			return nil, nil, nil, err
		}
		// Retry the database write with the same output. Repeating Map
		// cannot fix a checkpoint failure and bills the whole document.
		for attempt := 1; attempt <= 3; attempt++ {
			state, err = b.repo.SaveWikiIngestPlan(ctx, claim, raw, slugs)
			if err == nil || ctx.Err() != nil || lostWikiProgress(err) {
				break
			}
			if attempt < 3 {
				select {
				case <-ctx.Done():
					return nil, nil, nil, ctx.Err()
				case <-time.After(time.Duration(attempt) * 200 * time.Millisecond):
				}
			}
		}
		if err != nil {
			if ctx.Err() == nil && !lostWikiProgress(err) {
				b.keepUnsavedPlan(claim, raw, slugs)
				b.stop(op.dbID, "Could not save Wiki plan after three writes")
			}
			return nil, nil, nil, err
		}
		b.states[op.dbID] = state
	}
	plan, err := decodeWikiDurablePlan(state)
	if err != nil {
		return nil, nil, nil, err
	}
	if plan.Document != nil {
		d := plan.Document
		recovered = &docIngestResult{
			KnowledgeID: d.KnowledgeID,
			DocTitle:    d.DocTitle,
			Summary:     d.Summary,
			Pages:       d.Pages,
			MapStats:    d.MapStats,
		}
		if doc != nil {
			recovered.WikiSpan = doc.WikiSpan
		}
	}
	progress := make(map[string]types.WikiIngestPageProgress, len(state.Pages))
	for _, p := range state.Pages {
		progress[p.Slug] = p
		if p.Applied {
			if err := b.finish(ctx, s, claim, p); err != nil {
				return nil, nil, nil, err
			}
			if p.Changed {
				affected = append(affected, p.Slug)
			}
		}
	}
	for _, u := range plan.Updates {
		p, ok := progress[u.Slug]
		if !ok {
			return nil, nil, nil, fmt.Errorf("wiki plan missing page progress: %s", u.Slug)
		}
		if !p.Applied {
			pending = append(pending, u)
		}
	}
	for slug, folder := range plan.PlannedFolders {
		if folder == "" {
			// The plan may have been frozen at Map time, before Taxonomy ran.
			// Keep whatever this round's planner just produced instead of
			// clearing it with the empty placeholder.
			continue
		}
		batchCtx.PlannedFolderID[slug] = folder
	}
	return pending, recovered, affected, nil
}

// finish 只补已提交页面的收尾，不再次调用模型或写正文；失败保留 Applied 回执。
func (b *wikiProgressBatch) finish(
	ctx context.Context,
	s *wikiIngestService,
	claim types.WikiProgressClaim,
	p types.WikiIngestPageProgress,
) error {
	if p.EffectsDone {
		return nil
	}
	if p.Changed {
		finisher, ok := s.wikiService.(interfaces.WikiPageProgressFinisher)
		if !ok {
			return errors.New("wiki page service cannot resume applied page effects")
		}
		if err := finisher.ReconcileAppliedPage(
			types.WithoutWikiPageProgressCommit(ctx), claim.TenantID, claim.KnowledgeBaseID, p,
		); err != nil {
			return err
		}
	}
	return b.repo.FinishWikiPageEffects(ctx, types.WikiPageProgressCommit{
		Claims: []types.WikiProgressClaim{claim}, Slug: p.Slug,
	})
}

// reduce 将页面贡献与主页面写入绑定。模型失败、取消和延后写入都不能转成成功回执。
func (b *wikiProgressBatch) reduce(
	ctx context.Context,
	s *wikiIngestService,
	slug string,
	updates []SlugUpdate,
	call func(context.Context, []SlugUpdate) (bool, string, bool, bool, error),
) (bool, string, bool, bool, error) {
	commit := types.WikiPageProgressCommit{Slug: slug}
	seen := make(map[int64]bool)
	for _, u := range updates {
		op, ok := b.canonical[u.KnowledgeID]
		if !ok {
			return false, "", false, false, types.ErrWikiProgressPlanMissing
		}
		if !seen[op.dbID] {
			commit.Claims = append(commit.Claims, b.claims[op.dbID])
			seen[op.dbID] = true
		}
	}
	if len(commit.Claims) == 0 {
		return false, "", false, false, types.ErrWikiProgressPlanMissing
	}
	ctx = b.meter(ctx, commit.Claims...)
	changed, kind, additionFailed, deferred, err := call(types.WithWikiPageProgressCommit(ctx, &commit), updates)
	stopErr := err
	if deferred {
		stopErr = ErrWikiWriteDroppedTableRows
	}
	// Archive only terminal failures; provider/transport errors retry in place.
	if reason := wikiStopReason(stopErr); reason != "" && wikiStopTerminal(stopErr) {
		for _, claim := range commit.Claims {
			b.stop(claim.PendingOpID, reason)
		}
	}
	if err != nil || deferred || additionFailed {
		return changed, kind, additionFailed, deferred, err
	}
	if !changed {
		// The no-op transaction also marks effects done for every contributor.
		return false, kind, false, false, b.repo.CompleteWikiPageNoop(ctx, commit)
	}
	for _, claim := range commit.Claims {
		page, err := b.repo.LoadWikiPageReceipt(ctx, claim, slug)
		if err != nil {
			return changed, kind, false, false, err
		}
		if !page.Applied {
			return changed, kind, false, false, types.ErrWikiProgressIncomplete
		}
		if err := b.finish(ctx, s, claim, page); err != nil {
			return changed, kind, false, false, err
		}
	}
	return changed, kind, false, false, nil
}

// settle 消费批尾尚未结算的任务；计数释放与删除队列同事务，避免重复扣减。
func (b *wikiProgressBatch) settle(ctx context.Context, s *wikiIngestService, ids []int64) error {
	var errs []error
	for _, id := range ids {
		if b.settlement != nil && b.settlement.isSettled(id) {
			continue
		}
		claim := b.claims[id]
		op, canonical := b.canonical[claim.KnowledgeID]
		canonical = canonical && op.dbID == id
		finalize := canonical && claim.Op == WikiOpIngest &&
			!attemptSuperseded(ctx, s.tracker(), claim.KnowledgeID, claim.Attempt)
		_, err := b.repo.SettleWikiIngestClaim(ctx, claim, finalize, !canonical)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// affectedIdentities 按回执身份筛选统计页面；发布权限另由回执版本约束。
func (b *wikiProgressBatch) affectedIdentities(
	ctx context.Context,
	s *wikiIngestService,
	slugs []string,
) ([]string, map[string]string, error) {
	return b.pageIdentities(ctx, s, slugs, false)
}

// unsettledIdentities 筛选未结算贡献涉及的页面身份，供批尾交接；发布前仍须校验回执版本。
func (b *wikiProgressBatch) unsettledIdentities(
	ctx context.Context, s *wikiIngestService, slugs []string,
) ([]string, map[string]string, error) {
	return b.pageIdentities(ctx, s, slugs, true)
}

// pageIdentities 在 pendingOnly 时排除已结算文档；完整快照仅用于批次统计。
func (b *wikiProgressBatch) pageIdentities(
	ctx context.Context, s *wikiIngestService, slugs []string, pendingOnly bool,
) ([]string, map[string]string, error) {
	expected := make(map[string]map[string]bool)
	for _, op := range b.canonical {
		if pendingOnly && b.settlement.isSettled(op.dbID) {
			continue
		}
		var state *types.WikiIngestPlanState
		if b.settlement != nil {
			state, _ = b.settlement.settledState(op.dbID)
		}
		if state == nil {
			var err error
			state, err = b.repo.LoadWikiIngestPlan(ctx, b.claims[op.dbID])
			if err != nil {
				return nil, nil, err
			}
		}
		for _, page := range state.Pages {
			if !page.Applied || !page.Changed {
				continue
			}
			if expected[page.Slug] == nil {
				expected[page.Slug] = make(map[string]bool)
			}
			expected[page.Slug][page.PageID] = true
		}
	}
	ids := make(map[string]string)
	var affected []string
	for _, slug := range slugs {
		if ids[slug] != "" {
			continue
		}
		page, err := s.wikiService.GetPageBySlug(ctx, b.scopeID(), slug)
		if errors.Is(err, apprepo.ErrWikiPageNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if page != nil && expected[slug][page.ID] {
			ids[slug] = page.ID
			affected = append(affected, slug)
		}
	}
	return affected, ids, nil
}

func (b *wikiProgressBatch) scopeID() string {
	for _, claim := range b.claims {
		return claim.KnowledgeBaseID
	}
	return ""
}

// seedIdentities 让本批新文档沿用冻结计划的规范 slug，不把重启后的同名实体拆成两页。
// 已冻结的不同计划保持原值，不能为去重重写已经应用的贡献。
func (b *wikiProgressBatch) seedIdentities(batchCtx *WikiBatchContext) {
	batchCtx.frozenIdentityClaims = make(map[string]string)
	ids := make([]int64, 0, len(b.states))
	for id := range b.states {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		state := b.states[id]
		if state == nil || state.Plan == nil {
			continue
		}
		plan, err := decodeWikiDurablePlan(state)
		if err != nil {
			// prepareDocument reports this error against its owner. Do not
			// abort unrelated documents before their Map phase.
			continue
		}
		for _, u := range plan.Updates {
			if u.Type != types.WikiPageTypeEntity && u.Type != types.WikiPageTypeConcept {
				continue
			}
			identity := normalizeWikiIdentityTitle(u.Item.Name)
			if identity == "" {
				continue
			}
			key := u.Type + "\x00" + identity
			if batchCtx.frozenIdentityClaims[key] == "" {
				batchCtx.frozenIdentityClaims[key] = u.Slug
			}
		}
	}
}
