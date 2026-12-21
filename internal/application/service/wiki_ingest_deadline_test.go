package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/agent"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

// Stage execution gets the delivery budget minus only the small tail reserve:
// neither Map nor taxonomy may shave a fixed slice off the running stage, which
// is what used to cut a large document's Map pass short and force a re-run.
func TestWikiStageBudgetsUseTheDeliveryDeadline(t *testing.T) {
	delivery, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	deliveryEnd, _ := delivery.Deadline()

	work, stopWork := wikiWorkContext(delivery, wikiStageTailReserve, 20)
	defer stopWork()
	workEnd, _ := work.Deadline()
	require.WithinDuration(t, deliveryEnd.Add(-wikiStageTailReserve), workEnd, 2*time.Second)

	mapWork, stopMap := wikiWorkContext(work, wikiStageTailReserve, 20)
	defer stopMap()
	mapEnd, _ := mapWork.Deadline()
	require.WithinDuration(t, workEnd.Add(-wikiStageTailReserve), mapEnd, 2*time.Second)
	require.Greater(t, time.Until(mapEnd), 55*time.Minute,
		"Map must not hold back minutes for later stages")

	// Taxonomy still leaves a share of the remaining time for Reduce: while the
	// planner shares the delivery, a stalled planner must not starve the pages.
	taxBase, taxCancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer taxCancel()
	taxCtx, stopTax := wikiPhaseContext(taxBase, wikiTaxonomyPhaseMax, 3)
	defer stopTax()
	taxEnd, _ := taxCtx.Deadline()
	require.WithinDuration(t, time.Now().Add(time.Minute), taxEnd, 2*time.Second,
		"taxonomy takes at most a third of the remaining delivery")
}

func TestWikiIngestTimeoutAndClaimRecovery(t *testing.T) {
	for _, bad := range []string{"", "-1s", "250ms", "999h", "wrong"} {
		t.Setenv("WEKNORA_WIKI_INGEST_TIMEOUT", bad)
		require.Equal(t, time.Hour, WikiIngestTimeout())
	}
	t.Setenv("WEKNORA_WIKI_INGEST_TIMEOUT", "2h30m")
	s, inspector := newQueuedFollowUpTestService(t)
	ctx := t.Context()
	require.NoError(t, enqueueWikiIngestTrigger(ctx, s.task, 7, "kb-1"))
	payload := WikiIngestPayload{TenantID: 7, KnowledgeBaseID: "kb-1"}
	require.True(t, s.scheduleStaleClaimRecheck(ctx, payload))
	require.True(t, s.scheduleFollowUp(ctx, payload, wikiFollowUpDelay, 5, 2, false))
	tasks, err := inspector.ListScheduledTasks(types.QueueWiki)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(tasks), 3)
	found := false
	for _, task := range tasks {
		require.Equal(t, 150*time.Minute, task.Timeout)
		if task.ID == "wiki-ingest-recheck-kb-1" {
			found = true
			require.Greater(t, time.Until(task.NextProcessAt), 3*time.Hour-time.Second)
		}
	}
	require.True(t, found)
}

func TestWikiCancelledModelLeaderDoesNotPoisonNextDelivery(t *testing.T) {
	s := &wikiIngestService{}
	parent := context.WithValue(t.Context(), types.TenantIDContextKey, uint64(7))
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	blocked := &blockingTemplateChatModel{started: make(chan struct{}), release: make(chan struct{})}
	defer close(blocked.release)
	data := modifyTemplateData()
	data["SharedSourceContexts"] = "共用上下文"
	result := make(chan error, 1)
	go func() {
		_, err := s.generateWithTemplate(ctx, blocked, agent.WikiPageModifyUserPrompt, data)
		result <- err
	}()
	select {
	case <-blocked.started:
	case <-time.After(3 * time.Second):
		t.Fatal("provider did not start")
	}
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
	// New client, same tenant, model, prefix and exact request. The old
	// provider ignores cancellation and remains blocked until the test exits.
	next := &blockingTemplateChatModel{started: make(chan struct{}), release: make(chan struct{})}
	close(next.release)
	retry, stop := context.WithTimeout(parent, 2*time.Second)
	defer stop()
	require.Eventually(t, func() bool {
		var done bool
		s.promptWarmups.Range(func(_, v any) bool {
			select {
			case <-v.(*wikiPromptWarmup).done:
				done = true
			default:
			}
			return false
		})
		return done
	}, time.Second, time.Millisecond)
	_, err := s.generateWithTemplate(retry, next, agent.WikiPageModifyUserPrompt, data)
	require.NoError(t, err)
	require.EqualValues(t, 1, next.calls.Load())
}

// wikiChildContext bounds one step inside a phase without dividing the parent's
// remaining time (unlike wikiPhaseContext), so a series of taxonomy chunks each
// get a full allowance; but a child still never outlives its parent.
func TestWikiChildContextKeepsPerStepAllowanceAndParentCeiling(t *testing.T) {
	parent, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	child, stop := wikiChildContext(parent, 4*time.Second)
	defer stop()
	end, ok := child.Deadline()
	require.True(t, ok)
	require.WithinDuration(t, time.Now().Add(4*time.Second), end, time.Second)

	// A step whose allowance exceeds the parent's remainder must not outlive it.
	short, cancelShort := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancelShort()
	capped, stopCapped := wikiChildContext(short, 4*time.Second)
	defer stopCapped()
	end, ok = capped.Deadline()
	require.True(t, ok)
	require.WithinDuration(t, time.Now().Add(300*time.Millisecond), end, 200*time.Millisecond)
}

func TestWikiOptionalTaxonomyTimeoutStillPublishes(t *testing.T) {
	s, db, _, m, _ := newMeteredWikiBatch(t, nil)
	task := seedWikiLookupTask(t, s, db, "kb-1", "k-1")
	m.respond = func(ctx context.Context, purpose, _ string, _ int) (string, error) {
		if purpose == "wiki_taxonomy_plan" {
			<-ctx.Done()
			return "", ctx.Err()
		}
		return wikiCostFixtureResponse(purpose, 2)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	require.NoError(t, s.ProcessWikiIngest(ctx, task))
	var r types.WikiIngestResult
	require.NoError(t, db.First(&r).Error)
	require.Equal(t, "completed", r.Status)
	require.Equal(t, 1, m.count("wiki_taxonomy_plan"))
	require.Equal(t, 3, r.PagesDone)
}

type interruptedWikiLookup struct{ interfaces.WikiPageService }

func (interruptedWikiLookup) ListPagesBySourceRef(context.Context, string, string) ([]*types.WikiPage, error) {
	return nil, context.DeadlineExceeded
}

func TestWikiInterruptedRetractKeepsLiveLookup(t *testing.T) {
	s, db, _, _, _ := newMeteredWikiBatch(t, nil)
	pages := s.wikiService
	s.wikiService = interruptedWikiLookup{pages}
	op := WikiPendingOp{Op: WikiOpRetract, KnowledgeID: "removed"}
	raw, err := json.Marshal(op)
	require.NoError(t, err)
	require.NoError(t, s.pendingRepo.Enqueue(t.Context(), &types.TaskPendingOp{
		TenantID: 7, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: "kb-1", Op: op.Op,
		DedupKey: op.KnowledgeID, Payload: raw, EnqueuedAt: time.Now(),
	}))
	payload, err := json.Marshal(WikiIngestPayload{TenantID: 7, KnowledgeBaseID: "kb-1"})
	require.NoError(t, err)
	task := asynq.NewTask(types.TypeWikiIngest, payload)
	require.NoError(t, s.ProcessWikiIngest(t.Context(), task))
	var n int64
	require.NoError(t, db.Model(&types.WikiIngestPlan{}).Count(&n).Error)
	require.Zero(t, n)
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("op=?", op.Op).Count(&n).Error)
	require.EqualValues(t, 1, n)
	s.wikiService = pages
	require.NoError(t, s.ProcessWikiIngest(t.Context(), task))
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("op=?", op.Op).Count(&n).Error)
	require.Zero(t, n)
}

type wikiLimitedModel struct {
	templateCaptureChatModel
	window, output int
}

func (m *wikiLimitedModel) TokenLimits() (int, int) { return m.window, m.output }

func TestWikiDeclaredModelBudget(t *testing.T) {
	s := &wikiIngestService{}
	m := &wikiLimitedModel{window: 8192, output: 1200}
	m.response = "SUMMARY: 合并\n\n保留证据"
	data := modifyTemplateData()
	data["ExistingContent"] = strings.Repeat("依据原文 🧪。", 240)
	_, err := s.generateWithTemplate(t.Context(), m, agent.WikiPageModifyUserPrompt, data)
	require.NoError(t, err)
	require.Equal(t, 1200, m.options.MaxTokens)
	m.output = 32768
	_, err = s.generateWithTemplate(t.Context(), m, agent.WikiPageModifyUserPrompt, data)
	require.NoError(t, err)
	require.Positive(t, m.options.MaxTokens)
	require.Less(t, m.options.MaxTokens+wikiMessageTokens(m.messages), m.window)
	m.window = 512
	m.messages = nil
	_, err = s.generateWithTemplate(t.Context(), m, agent.WikiPageModifyUserPrompt, data)
	require.ErrorIs(t, err, errWikiModelWindow)
	require.Empty(t, m.messages)
}

// No chunk text or real ID is lost when a single chunk fills several requests.
type wikiLimitedCitationModel struct{ *wikiPageRetryModel }

func (wikiLimitedCitationModel) TokenLimits() (int, int) { return 8192, 1024 }

func TestWikiModelWindowSplitsCitations(t *testing.T) {
	m := wikiLimitedCitationModel{newWikiPageRetryModel()}
	m.respond = func(_ context.Context, purpose, prompt string, _ int) (string, error) {
		if purpose != "wiki_chunk_citation" || !strings.Contains(prompt, "c000") {
			return "", errors.New("bad citation call")
		}
		return `{"citations":{"entity/a":["c000"]}}`, nil
	}
	chunk := &types.Chunk{ID: "real-chunk", Content: strings.Repeat("多人引用的材料。", 820) + "尾部标记"}
	got, _, batches := (&wikiIngestService{}).classifyChunkCitations(
		t.Context(), m, []extractedItem{{Slug: "entity/a"}}, nil, []*types.Chunk{chunk}, "中文", nil, nil)
	require.Equal(t, batches, m.count("wiki_chunk_citation"))
	require.Contains(t, strings.Join(m.captured("wiki_chunk_citation"), ""), "尾部标记")
	require.Equal(t, []string{chunk.ID}, got["entity/a"])
}

var _ chat.Chat = wikiLimitedCitationModel{}

func TestWikiShortDeadlineDefersBusyPageWithoutSpendingRetry(t *testing.T) {
	rdb := newWikiSlugLockTestService(t).redisClient
	s, db, store, m, parts := newMeteredWikiBatch(t, rdb)
	task := seedWikiLookupTask(t, s, db, "kb-1", "k-1")
	key := wikiSlugLockPrefix + "kb-1:entity/alpha"
	require.NoError(t, rdb.Set(t.Context(), key, "other", time.Minute).Err())
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.NoError(t, s.ProcessWikiIngest(ctx, task))
	var result types.WikiIngestResult
	require.NoError(t, db.First(&result).Error)
	require.Equal(t, "pending", result.Status)
	require.Zero(t, result.Attempts)
	require.Equal(t, "other", rdb.Get(t.Context(), key).Val())
	require.NoError(t, rdb.Del(t.Context(), key).Err())
	require.NoError(t, s.ProcessWikiIngest(t.Context(), task))
	require.NoError(t, db.First(&result).Error)
	require.Equal(t, "completed", result.Status)
	require.EqualValues(t, 1, parts.reads.Load())
	require.Equal(t, 1, m.count("wiki_summary"))
	var summary types.WikiPage
	require.NoError(t, db.First(&summary, "slug = ?", "summary/k-1").Error)
	require.EqualValues(t, 1, summary.Version)
	for _, slug := range []string{"entity/alpha", "entity/beta"} {
		require.Equal(t, 1, store.count(slug))
	}
}

func TestWikiSerialReduceStalledEditorKeepsSiblingReceipts(t *testing.T) {
	s, db, store, m, parts := newMeteredWikiBatch(t, nil)
	s.kbService.(*wikiLookupKBService).kb.WikiConfig.IngestReduceParallel = 1
	task := seedWikiLookupTask(t, s, db, "kb-1", "k-1")
	base := newWikiPageRetryModel()
	m.respond = func(ctx context.Context, purpose, prompt string, call int) (string, error) {
		if purpose == "wiki_page_modify" && strings.Contains(prompt, "entity/alpha") && call == 1 {
			<-ctx.Done()
			return "", ctx.Err()
		}
		response, err := base.Chat(ctx, []chat.Message{{Content: prompt}}, nil)
		if err != nil {
			return "", err
		}
		return response.Content, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.NoError(t, s.ProcessWikiIngest(ctx, task))
	require.Equal(t, 1, store.count("entity/beta"))
	require.Equal(t, 0, store.count("entity/alpha"))
	require.NoError(t, s.ProcessWikiIngest(t.Context(), task))
	require.EqualValues(t, 1, parts.reads.Load())
	require.Equal(t, 1, m.count("wiki_summary"))
	require.Equal(t, 1, store.count("entity/alpha"))
	require.Equal(t, 1, store.count("entity/beta"))
	var result types.WikiIngestResult
	require.NoError(t, db.First(&result).Error)
	require.Equal(t, "completed", result.Status)
}
