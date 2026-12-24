package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
)

type modelPoolStubChat struct {
	call func(context.Context) (*types.ChatResponse, error)
}

func (c modelPoolStubChat) Chat(ctx context.Context, _ []chat.Message, _ *chat.ChatOptions) (*types.ChatResponse, error) {
	return c.call(ctx)
}

func (c modelPoolStubChat) ChatStream(
	context.Context, []chat.Message, *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	return nil, errors.New("not implemented")
}

func (c modelPoolStubChat) GetModelName() string { return "pool-stub" }
func (c modelPoolStubChat) GetModelID() string   { return "pool-stub" }

func newTestModelPool(
	t *testing.T, clientFor func(modelPoolSlot) chat.Chat,
) (*modelPoolChat, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	m := &types.Model{
		ID: "m-1", Name: "pool-model",
		Type: types.ModelTypeKnowledgeQA, Status: types.ModelStatusActive,
	}
	return &modelPoolChat{
		svc:       &modelService{rdb: rdb},
		tenantID:  10000,
		requested: m,
		slots: []modelPoolSlot{
			{slotID: "m-1#0", model: m, apiKey: "key-a", keyFP: keyFingerprint("key-a")},
			{slotID: "m-1#1", model: m, apiKey: "key-b", keyFP: keyFingerprint("key-b")},
		},
		buildSlotClient: func(_ context.Context, slot modelPoolSlot) (chat.Chat, error) {
			return clientFor(slot), nil
		},
	}, rdb
}

// A slot that hangs past its attempt deadline must be treated as a failed slot:
// backed off in Redis and retried on the next slot with a FRESH attempt budget
// (the second slot may legitimately take almost the whole budget itself).
func TestModelPoolSlotAttemptTimeoutRetriesOnFreshSlot(t *testing.T) {
	var callsFirst, callsSecond atomic.Int64
	p, rdb := newTestModelPool(t, func(slot modelPoolSlot) chat.Chat {
		return modelPoolStubChat{call: func(ctx context.Context) (*types.ChatResponse, error) {
			if slot.slotID == "m-1#0" {
				callsFirst.Add(1)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			callsSecond.Add(1)
			// Proves the timer restarted for this slot: 80ms would not fit in
			// any leftover budget after the first slot burned its full 200ms.
			select {
			case <-time.After(80 * time.Millisecond):
				return &types.ChatResponse{Content: "ok"}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}}
	})

	ctx := withModelPoolAttemptTimeout(t.Context(), 200*time.Millisecond)
	resp, err := p.Chat(ctx, []chat.Message{{Role: "user", Content: "hi"}}, nil)
	require.NoError(t, err)
	require.Equal(t, "ok", resp.Content)
	require.EqualValues(t, 1, callsFirst.Load())
	require.EqualValues(t, 1, callsSecond.Load())

	// The timed-out slot enters the existing exponential backoff ladder.
	_, bkKey, bksKey, _ := modelPoolRedisKeys(10000)
	backoff, err := rdb.HGet(t.Context(), bkKey, "m-1#0").Result()
	require.NoError(t, err)
	require.NotEmpty(t, backoff)
	strikes, err := rdb.HGet(t.Context(), bksKey, "m-1#0").Result()
	require.NoError(t, err)
	require.Equal(t, "1", strikes)
	// The healthy slot is untouched.
	require.ErrorIs(t, rdb.HGet(t.Context(), bkKey, "m-1#1").Err(), redis.Nil)
}

// A caller-side deadline/cancellation must NOT be blamed on the slot: no strike,
// no backoff, and no replay on another slot for a call nobody waits for.
func TestModelPoolCallerDeadlineDoesNotPenalizeSlot(t *testing.T) {
	var callsFirst, callsSecond atomic.Int64
	p, rdb := newTestModelPool(t, func(slot modelPoolSlot) chat.Chat {
		return modelPoolStubChat{call: func(ctx context.Context) (*types.ChatResponse, error) {
			if slot.slotID == "m-1#0" {
				callsFirst.Add(1)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			callsSecond.Add(1)
			return &types.ChatResponse{Content: "ok"}, nil
		}}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer cancel()
	// The per-slot allowance is far larger than the caller deadline, so the
	// parent ctx expires first.
	ctx = withModelPoolAttemptTimeout(ctx, 5*time.Second)
	_, err := p.Chat(ctx, []chat.Message{{Role: "user", Content: "hi"}}, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualValues(t, 1, callsFirst.Load())
	require.Zero(t, callsSecond.Load(), "caller cancellation must not retry on another slot")

	_, bkKey, bksKey, _ := modelPoolRedisKeys(10000)
	require.Zero(t, rdb.HLen(t.Context(), bkKey).Val())
	require.Zero(t, rdb.HLen(t.Context(), bksKey).Val())
}

type taxonomyTimeoutCaptureChat struct {
	timeout time.Duration
	calls   int
}

func (c *taxonomyTimeoutCaptureChat) Chat(
	ctx context.Context, _ []chat.Message, _ *chat.ChatOptions,
) (*types.ChatResponse, error) {
	c.timeout = modelPoolAttemptTimeoutFrom(ctx)
	c.calls++
	return &types.ChatResponse{
		Content: `{"assignments":[{"slug":"entity/e-0","path":["人物"]}]}`,
	}, nil
}

func (c *taxonomyTimeoutCaptureChat) ChatStream(
	context.Context, []chat.Message, *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	return nil, errors.New("not implemented")
}

func (c *taxonomyTimeoutCaptureChat) GetModelName() string { return "capture" }
func (c *taxonomyTimeoutCaptureChat) GetModelID() string   { return "capture" }

// The directory planner must opt into per-slot timing for every chunk call.
func TestWikiTaxonomyPlannerSetsPerSlotAttemptTimeout(t *testing.T) {
	updates := map[string][]SlugUpdate{
		"entity/e-0": {{Slug: "entity/e-0", Type: types.WikiPageTypeEntity, Item: extractedItem{Name: "e-0"}}},
	}
	c := &taxonomyTimeoutCaptureChat{}
	s := &wikiIngestService{}
	_, complete := s.planBatchTaxonomy(
		t.Context(), c, &types.KnowledgeBase{ID: "kb-1"}, updates, "zh-CN", nil,
	)
	require.True(t, complete)
	require.Equal(t, 1, c.calls)
	require.Equal(t, wikiTaxonomySlotAttemptTimeout, c.timeout)
}
