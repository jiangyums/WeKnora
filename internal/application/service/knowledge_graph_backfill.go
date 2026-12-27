package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service/chat_pipeline"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/tracing/langfuse"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	secutils "github.com/Tencent/WeKnora/internal/utils"
)

// Graph extraction runs over batches of stored chunks: one chunk:extract_batch
// task (and one LLM call) covers graphExtractBatchSize() chunks, so a document
// joins the knowledge graph with ~len(chunks)/batch_size LLM calls instead of one
// call per chunk. The main postprocess fan-out and the graph backfill share this
// knob so their cost model is identical.
const (
	graphExtractBatchSizeDefault = 8
	graphExtractBatchSizeMin     = 1
	graphExtractBatchSizeMax     = 20
	graphExtractBatchSizeEnv     = "WEKNORA_GRAPH_BATCH_SIZE"
)

// graphExtractBatchSize resolves the per-call chunk batch size. 1 is the legacy
// per-chunk task; larger values trade per-node attribution precision and retry
// granularity for far fewer provider calls. Invalid or out-of-range values fall
// back to the default.
func graphExtractBatchSize() int {
	raw := strings.TrimSpace(os.Getenv(graphExtractBatchSizeEnv))
	if raw == "" {
		return graphExtractBatchSizeDefault
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < graphExtractBatchSizeMin {
		return graphExtractBatchSizeDefault
	}
	if n > graphExtractBatchSizeMax {
		return graphExtractBatchSizeMax
	}
	return n
}

// ProcessKnowledgeListGraphBackfill fans the stored chunks of a knowledge
// list out to the graph queue in BATCHES: one chunk:extract_batch task
// carries graphBackfillBatchSize chunks, so a document parsed before the
// graph feature joins the knowledge graph with ~len(chunks)/10 LLM calls
// instead of one call per chunk. Chunks, questions, summaries, wiki pages
// and index entries are left exactly as they are.
func (s *knowledgeService) ProcessKnowledgeListGraphBackfill(ctx context.Context, t *asynq.Task) error {
	var payload types.KnowledgeListGraphBackfillPayload
	if err := json.Unmarshal(t.Payload(), &payload); err != nil {
		logger.Errorf(ctx, "Failed to unmarshal knowledge list graph backfill payload: %v", err)
		return err
	}
	ctx = payload.Initiator.Apply(ctx)

	ctx, ids, err := s.reparseTaskScope(ctx, types.KnowledgeListReparsePayload{
		KnowledgeBaseID: payload.KnowledgeBaseID,
		TenantID:        payload.TenantID,
		KnowledgeIDs:    payload.KnowledgeIDs,
	})
	if err != nil || len(ids) == 0 {
		return err
	}

	failures := make([]error, 0)
	for _, id := range ids {
		if err := s.backfillKnowledgeGraph(ctx, id); err != nil {
			failures = append(failures, fmt.Errorf("knowledge %s: %w", secutils.SanitizeForLog(id), err))
		}
	}
	logger.Infof(ctx, "Knowledge list graph backfill finished: %d knowledge, %d failed", len(ids), len(failures))
	return errors.Join(failures...)
}

// backfillKnowledgeGraph groups the document's extractable chunks into batch
// tasks. The attempt must be the document's current one: the batch handler
// skips payloads superseded by a newer parse attempt.
func (s *knowledgeService) backfillKnowledgeGraph(ctx context.Context, knowledgeID string) error {
	tenantID := types.MustTenantIDFromContext(ctx)
	if strings.ToLower(os.Getenv("NEO4J_ENABLE")) != "true" {
		return fmt.Errorf("NEO4J is not enabled; enable it before running a graph backfill")
	}
	knowledge, err := s.repo.GetKnowledgeByID(ctx, tenantID, knowledgeID)
	if err != nil {
		return err
	}
	if knowledge.ParseStatus != types.ParseStatusCompleted &&
		knowledge.ParseStatus != types.ParseStatusFinalizing {
		logger.Infof(ctx, "Skipping graph backfill of knowledge %s in parse status %s",
			knowledge.ID, knowledge.ParseStatus)
		return nil
	}
	kb, err := s.kbService.GetKnowledgeBaseByID(ctx, knowledge.KnowledgeBaseID)
	if err != nil {
		return err
	}
	if !kb.IsGraphEnabled() {
		return fmt.Errorf("graph extraction is not enabled for knowledge base %s", knowledge.KnowledgeBaseID)
	}
	modelID := kb.SummaryModelID
	if modelID == "" {
		return fmt.Errorf("knowledge base %s has no summary model to drive graph extraction", kb.ID)
	}
	// Same chunk-type selection the wiki pipeline uses: the prose lives on
	// text chunks and, for scanned documents, on image_ocr children.
	chunks, err := s.chunkRepo.ListChunksByKnowledgeIDAndTypes(
		ctx, tenantID, knowledge.ID, []types.ChunkType{
			types.ChunkTypeText, types.ChunkTypeImageOCR,
		})
	if err != nil {
		return err
	}
	selected := selectGraphChunks(chunks)
	if len(selected) == 0 {
		logger.Infof(ctx, "Graph backfill: knowledge %s has no chunks with extractable text", knowledge.ID)
		return nil
	}
	attempt := s.tracker().LatestAttempt(ctx, knowledgeID)

	batchSize := graphExtractBatchSize()
	batches := (len(selected) + batchSize - 1) / batchSize
	enqueued := 0
	var enqueueErrs []error
	for b := 0; b < batches; b++ {
		lo := b * batchSize
		hi := lo + batchSize
		if hi > len(selected) {
			hi = len(selected)
		}
		ok, err := NewChunkBatchExtractTask(ctx, s.task, tenantID, selected[lo:hi], modelID,
			knowledge.ID, attempt, b, false)
		if err != nil {
			enqueueErrs = append(enqueueErrs, fmt.Errorf("batch %d: %w", b, err))
			continue
		}
		if ok {
			enqueued++
		}
	}
	logger.Infof(ctx, "Graph backfill: knowledge %s selected=%d batch_size=%d batches=%d enqueued=%d model=%s attempt=%d",
		knowledge.ID, len(selected), batchSize, batches, enqueued, modelID, attempt)
	if enqueued == 0 && batches > 0 {
		return errors.Join(enqueueErrs...)
	}
	// Record a grouping span so the trace viewer can show the backfill as
	// one progress bar with a total, instead of only the per-batch
	// subspans (which carry no notion of how many batches exist).
	if attempt > 0 {
		if parent := s.tracker().LookupStage(ctx, knowledge.ID, attempt, types.StagePostProcess); parent != nil {
			grp := s.tracker().BeginSubSpan(ctx, parent, "postprocess.graph.backfill",
				types.SpanKindSubSpan, types.JSONMap{
					"total_batches": batches,
					"batch_size":    batchSize,
					"model_id":      modelID,
				})
			if grp != nil {
				s.tracker().EndSpan(ctx, grp, types.JSONMap{
					"total_batches": batches,
					"enqueued":      enqueued,
				})
			}
		}
	}
	return nil
}

// NewChunkBatchExtractTask enqueues one batch graph extraction task. When
// drainsSubtask is true the batch owns one postprocess finalizing slot and the
// handler decrements it on terminal exit (main parse flow); backfill passes
// false because its document already finished and has no seeded counter.
func NewChunkBatchExtractTask(
	ctx context.Context,
	client interfaces.TaskEnqueuer,
	tenantID uint64,
	chunks []*types.Chunk,
	modelID string,
	knowledgeID string,
	attempt int,
	batchIndex int,
	drainsSubtask bool,
) (bool, error) {
	if strings.ToLower(os.Getenv("NEO4J_ENABLE")) != "true" {
		return false, nil
	}
	ids := make([]string, 0, len(chunks))
	for _, c := range chunks {
		ids = append(ids, c.ID)
	}
	taskPayload := types.ExtractChunkBatchPayload{
		TenantID:      tenantID,
		ChunkIDs:      ids,
		ModelID:       modelID,
		KnowledgeID:   knowledgeID,
		Attempt:       attempt,
		BatchIndex:    batchIndex,
		DrainsSubtask: drainsSubtask,
	}
	langfuse.InjectTracing(ctx, &taskPayload)
	payload, err := json.Marshal(taskPayload)
	if err != nil {
		return false, err
	}
	task := asynq.NewTask(types.TypeChunkExtractBatch, payload,
		asynq.Queue(types.QueueGraph), asynq.MaxRetry(3), asynq.Timeout(30*time.Minute))
	info, err := client.Enqueue(task)
	if err != nil {
		return false, fmt.Errorf("failed to enqueue task: %w", err)
	}
	logger.Infof(ctx, "enqueued task: id=%s queue=%s batch=%d chunks=%d",
		info.ID, types.QueueGraph, batchIndex, len(ids))
	return true, nil
}

// errGraphSkipped marks a batch whose extraction output could not be parsed
// even after the split-retry below. The caller records it and completes the
// task instead of dead-lettering the same unparseable input forever.
var errGraphSkipped = errors.New("graph extraction skipped: unparseable after split retry")

// graphParseFailureRE matches the extractor's parse-failure messages that mean
// the model reply was truncated (finish_reason=length) or otherwise malformed.
// Replaying the identical input cannot fix those; splitting can.
var graphParseFailureRE = regexp.MustCompile(`(?i)parse JSON|unexpected end of JSON|invalid character|unexpected EOF`)

// extractGraphResilient extracts one batch's graph. When the first call fails
// to PARSE (truncated/malformed output), the content is split in half and each
// half is extracted separately, then merged — a truncated reply is a size
// problem, not a content problem. Transport/auth errors are returned for the
// task's normal retry; a split that still cannot parse is reported as
// errGraphSkipped so the batch is recorded instead of dead-lettered.
func extractGraphResilient(
	ctx context.Context,
	extractor chatpipeline.Extractor,
	content string,
) (*types.GraphData, error) {
	graph, err := extractor.Extract(ctx, content)
	if err == nil {
		return graph, nil
	}
	// A cancelled context (worker shutdown, task timeout, user cancel) aborts
	// the model call mid-stream; the truncated reply looks like a parse
	// failure. That is not a content problem the split retry below can fix,
	// and reporting errGraphSkipped would make the handler return success and
	// release its finalizing slot — then the redelivered run would release the
	// slot again, draining a sibling's slot and promoting the document before
	// that sibling (e.g. the Wiki build) finished. Surface the cancellation.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if !graphParseFailureRE.MatchString(err.Error()) {
		return nil, err // transport/auth: normal retry path
	}
	half := len(content) / 2
	if half < 200 {
		return nil, errGraphSkipped
	}
	logger.Warnf(ctx, "graph extraction parse failed (%v); splitting content and retrying halves", err)
	var left, right *types.GraphData
	if g, e := extractor.Extract(ctx, content[:half]); e == nil {
		left = g
	} else {
		logger.Warnf(ctx, "graph extraction left half failed: %v", e)
	}
	if g, e := extractor.Extract(ctx, content[half:]); e == nil {
		right = g
	} else {
		logger.Warnf(ctx, "graph extraction right half failed: %v", e)
	}
	// An interrupted run must be retried whole: merging whatever half happened
	// to arrive would publish a partial graph and drain the slot as if the
	// batch had finished.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if left == nil && right == nil {
		return nil, errGraphSkipped
	}
	merged := &types.GraphData{}
	seenNode := make(map[string]struct{})
	for _, src := range []*types.GraphData{left, right} {
		if src == nil {
			continue
		}
		for _, n := range src.Node {
			if _, ok := seenNode[n.Name]; ok {
				continue
			}
			seenNode[n.Name] = struct{}{}
			merged.Node = append(merged.Node, n)
		}
		for _, r := range src.Relation {
			merged.Relation = append(merged.Relation, r)
		}
	}
	return merged, nil
}

// ProcessChunkBatchExtract runs ONE graph extraction over several stored
// chunks joined into a single text, then attributes each extracted entity to
// the chunks whose prose actually mentions it (name containment; a node no
// chunk mentions falls back to the whole batch). Writes the merged graph to
// neo4j once. When the payload carries DrainsSubtask (main parse flow) it also
// releases exactly one postprocess finalizing slot on terminal exit; backfill
// batches leave the flag false and never touch the counter.
func (s *ChunkExtractService) ProcessChunkBatchExtract(ctx context.Context, t *asynq.Task) (handleErr error) {
	var p types.ExtractChunkBatchPayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		logger.Errorf(ctx, "failed to unmarshal batch payload: %v", err)
		return err
	}
	ctx = logger.WithRequestID(ctx, uuid.New().String())
	ctx = logger.WithField(ctx, "extract_batch", p.BatchIndex)
	ctx = context.WithValue(ctx, types.TenantIDContextKey, p.TenantID)
	// One batch owns exactly one seeded slot (main parse flow). Backfill
	// batches (DrainsSubtask=false) and superseded attempts never drain.
	superseded := false
	defer func() {
		if !p.DrainsSubtask || p.KnowledgeID == "" || p.Attempt <= 0 {
			return
		}
		finalizeSubtaskDetached(ctx, s.knowledgeRepo, p.KnowledgeID,
			fmt.Sprintf("graph_batch[%d]", p.BatchIndex),
			handleErr, superseded, isFinalAsynqAttempt(ctx), p.Attempt)
	}()

	if strings.ToLower(os.Getenv("NEO4J_ENABLE")) != "true" {
		logger.Infof(ctx, "graph batch extract: NEO4J disabled, skipping")
		return nil
	}
	if attemptSuperseded(ctx, s.tracker(), p.KnowledgeID, p.Attempt) {
		superseded = true
		logger.Infof(ctx, "graph batch extract: attempt %d superseded for %s, skipping",
			p.Attempt, p.KnowledgeID)
		return nil
	}

	// Open a postprocess subspan keyed by batch ordinal so the trace viewer
	// reflects the batched backfill work (running / done / failed) instead of
	// only the historical per-chunk spans.
	var gSpan *Span
	if p.KnowledgeID != "" && p.Attempt > 0 {
		parent := s.tracker().LookupStage(ctx, p.KnowledgeID, p.Attempt, types.StagePostProcess)
		if parent != nil {
			gSpan = s.tracker().BeginSubSpan(ctx, parent,
				fmt.Sprintf("postprocess.graph.batch[%d]", p.BatchIndex),
				types.SpanKindSubSpan,
				types.JSONMap{
					"batch_index": p.BatchIndex,
					"chunk_count": len(p.ChunkIDs),
					"model_id":    p.ModelID,
				})
		}
	}
	graphOut := types.JSONMap{}
	defer func() {
		if gSpan == nil {
			return
		}
		if handleErr != nil {
			s.tracker().FailSpan(ctx, gSpan, "GRAPH_EXTRACT_FAILED", handleErr.Error(), handleErr)
		} else {
			s.tracker().EndSpan(ctx, gSpan, graphOut)
		}
	}()

	knowledge, err := s.knowledgeRepo.GetKnowledgeByIDOnly(ctx, p.KnowledgeID)
	if err != nil {
		return fmt.Errorf("get knowledge %s: %w", p.KnowledgeID, err)
	}
	if knowledge.ParseStatus == types.ParseStatusCancelled || knowledge.ParseStatus == types.ParseStatusDeleting {
		logger.Infof(ctx, "graph batch extract: knowledge %s is %s, skipping", p.KnowledgeID, knowledge.ParseStatus)
		return nil
	}
	processOverrides, _ := knowledge.ProcessOverrides()

	chunks := make([]*types.Chunk, 0, len(p.ChunkIDs))
	for _, cid := range p.ChunkIDs {
		chunk, err := s.chunkRepo.GetChunkByID(ctx, p.TenantID, cid)
		if errors.Is(err, repository.ErrChunkNotFound) {
			continue // document re-parsed or chunk deleted mid-queue
		}
		if err != nil {
			return fmt.Errorf("get chunk %s: %w", cid, err)
		}
		chunks = append(chunks, chunk)
	}
	if len(chunks) == 0 {
		logger.Infof(ctx, "graph batch extract: no chunks remain in batch %d", p.BatchIndex)
		return nil
	}
	kb, err := s.knowledgeBaseRepo.GetKnowledgeBaseByID(ctx, chunks[0].KnowledgeBaseID)
	if err != nil {
		return fmt.Errorf("get knowledge base: %w", err)
	}
	extractCfg := ResolveProcessConfig(kb, processOverrides).ExtractConfig
	if !extractCfg.Enabled {
		logger.Warnf(ctx, "graph batch extract: extract config not enabled, skipping batch %d", p.BatchIndex)
		return nil
	}
	chatModel, err := s.modelService.GetChatModel(ctx, p.ModelID)
	if err != nil {
		return fmt.Errorf("get chat model: %w", err)
	}

	template := &types.PromptTemplateStructured{
		Description: types.AppendCustomPromptInstructions(
			s.template.Description, extractCfg.CustomInstructions, "graph_extraction"),
		Tags: extractCfg.Tags,
		Examples: []types.GraphData{{
			Text:     extractCfg.Text,
			Node:     extractCfg.Nodes,
			Relation: extractCfg.Relations,
		}},
	}
	extractor := chatpipeline.NewExtractor(chatModel, template)

	var sb strings.Builder
	for _, c := range chunks {
		sb.WriteString(c.Content)
		sb.WriteString("\n\n")
	}
	// Rate limiting is handled per model/key slot by the background model pool
	// (1.5s cooldown per slot, exponential per-slot backoff on 4xx/5xx).
	// A truncated reply is split and re-extracted; a batch that still cannot
	// parse is recorded as skipped instead of dead-lettering forever.
	graph, err := extractGraphResilient(ctx, extractor, sb.String())
	if errors.Is(err, errGraphSkipped) {
		logger.Warnf(ctx,
			"graph batch extract: batch %d unparseable after split retry; recording skipped (graph gap for these chunks)",
			p.BatchIndex)
		graphOut["skipped"] = "unparseable_after_split"
		return nil
	}
	if errors.Is(err, chatpipeline.ErrModelDeclined) {
		logger.Warnf(ctx, "graph batch extract: model declined batch %d, skipping", p.BatchIndex)
		return nil
	}
	if err != nil {
		return fmt.Errorf("graph extraction failed: %w", err)
	}

	// Attribute each node to the chunks whose prose mentions it; fall back to
	// the whole batch when no chunk mentions the name.
	for _, node := range graph.Node {
		attributed := make([]string, 0, len(chunks))
		for _, c := range chunks {
			if node.Name != "" && strings.Contains(c.Content, node.Name) {
				attributed = append(attributed, c.ID)
			}
		}
		if len(attributed) == 0 {
			for _, c := range chunks {
				attributed = append(attributed, c.ID)
			}
		}
		node.Chunks = attributed
	}

	graphCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	ns := types.NameSpace{
		KnowledgeBase: chunks[0].KnowledgeBaseID,
		Knowledge:     chunks[0].KnowledgeID,
	}
	if err := s.graphEngine.AddGraph(graphCtx, ns, []*types.GraphData{graph}); err != nil {
		return fmt.Errorf("add graph: %w", err)
	}
	graphOut["nodes"] = len(graph.Node)
	graphOut["relations"] = len(graph.Relation)
	graphOut["chunks"] = len(chunks)
	logger.Infof(ctx, "graph batch extract: batch %d done, nodes=%d relations=%d chunks=%d",
		p.BatchIndex, len(graph.Node), len(graph.Relation), len(chunks))
	return nil
}
