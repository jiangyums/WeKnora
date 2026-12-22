package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
)

// keyFingerprint is a short, non-reversible digest of an upstream API key so
// two keys behind the same model name can be told apart in logs without
// leaking the secret.
func keyFingerprint(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:8]
}

// Background model pool.
//
// Every active KnowledgeQA model configured in the workspace contributes one
// slot per usable key (models.parameters.api_keys when present, otherwise the
// single api_key). Background workers (asynq tasks) dispatch each LLM call to
// one of these slots:
//
//   - a slot may be dispatched at most once every 1.5s (cooldown is recorded
//     at dispatch time, not completion time);
//   - among ready slots the least recently used one is chosen, so calls
//     rotate across all configured models even at low concurrency;
//   - a slot whose call returns HTTP 4xx/5xx (or an open governance circuit)
//     backs off exponentially (1m, 2m, 4m ... capped at 2h) without affecting
//     the other slots; a successful call clears its strike count;
//   - when every slot is cooling down or backing off, the caller blocks until
//     one becomes available or its context is cancelled.
//
// Interactive chat is never routed through this pool (types.IsBackgroundTask
// is false), so user-facing model selection is untouched.

const (
	modelPoolKeyPrefix = "weknora:modelpool"
	modelPoolMinGap    = 1500 * time.Millisecond
	// modelPoolLeaseTTL bounds how long a slot stays marked in-flight if its
	// caller crashes; live calls refresh the lease through a heartbeat.
	modelPoolLeaseTTL = 2 * time.Minute
	modelPoolPollWait = 250 * time.Millisecond
	// modelPoolMaxAttempts bounds how many distinct slots one logical call may
	// try. A slot that answers 4xx/5xx (or opens a governance circuit) is
	// backed off and the call is retried on the next ready slot, so a single
	// bad model/key cannot fail a whole call — critical for stages like the
	// wiki candidate pass that issue one call and treat its outcome as final.
	modelPoolMaxAttempts = 3
	// modelPoolMaxWait bounds how long a caller waits when every slot is
	// cooling down/backing off. A 429 parks a slot until the next daily reset,
	// so without this bound a call could spin for hours; past this bound the
	// acquire fails fast and the caller falls back to its requested model.
	modelPoolMaxWait = 5 * time.Minute
)

func modelPoolRedisKeys(tenantID uint64) (poolKey, backoffKey, strikesKey, activeKey string) {
	base := fmt.Sprintf("%s:%d", modelPoolKeyPrefix, tenantID)
	return base, base + ":bk", base + ":bks", base + ":act"
}

// modelPoolSlot is one dispatchable model/key pair.
type modelPoolSlot struct {
	slotID string // "<model_id>#<key_index>"
	model  *types.Model
	apiKey string
	// keyFP is keyFingerprint(apiKey): a stable, non-reversible handle that
	// makes two same-named keys distinguishable in logs.
	keyFP string
}

// modelPoolAttemptTimeoutKey carries an optional per-slot attempt deadline.
// Each retry on a fresh slot gets its own full budget instead of inheriting
// what is left of the previous slot's attempt, while the caller's context
// still caps the logical call as a whole.
type modelPoolAttemptTimeoutKey struct{}

func withModelPoolAttemptTimeout(ctx context.Context, timeout time.Duration) context.Context {
	if timeout <= 0 {
		return ctx
	}
	return context.WithValue(ctx, modelPoolAttemptTimeoutKey{}, timeout)
}

func modelPoolAttemptTimeoutFrom(ctx context.Context) time.Duration {
	v, _ := ctx.Value(modelPoolAttemptTimeoutKey{}).(time.Duration)
	return v
}

// modelPoolExcludedKey carries the slot IDs one logical call must avoid after a
// failed attempt, so its in-call retries land on DIFFERENT slots instead of
// hammering the same (possibly dying) one again.
type modelPoolExcludedKey struct{}

func withModelPoolExcludedSlots(ctx context.Context, ids []string) context.Context {
	if len(ids) == 0 {
		return ctx
	}
	m := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		m[id] = struct{}{}
	}
	return context.WithValue(ctx, modelPoolExcludedKey{}, m)
}

func modelPoolExcludedSlotsFrom(ctx context.Context) map[string]struct{} {
	v, _ := ctx.Value(modelPoolExcludedKey{}).(map[string]struct{})
	return v
}

// identity is the observability identity attached to each call's context.
func (s modelPoolSlot) identity() types.ModelSlot {
	return types.ModelSlot{SlotID: s.slotID, KeyFingerprint: s.keyFP}
}

// buildModelPoolSlots expands the active KnowledgeQA models of a workspace into
// per-key slots. Each key gets its own cooldown/backoff state.
func buildModelPoolSlots(models []*types.Model) []modelPoolSlot {
	slots := make([]modelPoolSlot, 0, len(models))
	for _, m := range models {
		if m == nil || m.Type != types.ModelTypeKnowledgeQA || m.Status != types.ModelStatusActive {
			continue
		}
		if len(m.Parameters.APIKeys) > 0 {
			for i, key := range m.Parameters.APIKeys {
				slots = append(slots, modelPoolSlot{
					slotID: fmt.Sprintf("%s#%d", m.ID, i),
					model:  m,
					apiKey: key,
					keyFP:  keyFingerprint(key),
				})
			}
			continue
		}
		slots = append(slots, modelPoolSlot{
			slotID: fmt.Sprintf("%s#0", m.ID),
			model:  m,
			apiKey: m.Parameters.APIKey,
			keyFP:  keyFingerprint(m.Parameters.APIKey),
		})
	}
	return slots
}

// modelPoolAcquireScript atomically picks a ready slot (not in flight, not
// cooling down, not in backoff) and records the dispatch timestamp plus an
// in-flight lease. Among ready slots it picks the least recently used one so
// load rotates across models. Slots that are currently processing a call are
// skipped instead of piling waiters behind a slow model/key.
//
// KEYS[1] = pool hash (slot -> last_used_ms)
// KEYS[2] = backoff hash (slot -> backoff_until_ms)
// KEYS[3] = active zset (slot -> lease_expiry_ms)
// ARGV[1] = now_ms, ARGV[2] = min_gap_ms, ARGV[3] = lease_ms,
// ARGV[4..] = slot IDs
//
// Returns {1, slot} on success, {0, wait_ms} when every slot is unavailable,
// or {2, 0} when no slots were supplied.
var modelPoolAcquireScript = redis.NewScript(`
local pool_key = KEYS[1]
local bk_key = KEYS[2]
local act_key = KEYS[3]
local now = tonumber(ARGV[1])
local min_gap = tonumber(ARGV[2])
local lease_ms = tonumber(ARGV[3])

redis.call('ZREMRANGEBYSCORE', act_key, '-inf', now)

local chosen = nil
local chosen_last = nil
local earliest = nil

for i = 4, #ARGV do
	local slot = ARGV[i]
	local active = redis.call('ZSCORE', act_key, slot)
	if not active then
		local last = tonumber(redis.call('HGET', pool_key, slot) or '0') or 0
		local ready = last + min_gap
		local bk = redis.call('HGET', bk_key, slot)
		if bk then
			local bk_until = tonumber(bk) or 0
			if bk_until > ready then
				ready = bk_until
			end
		end
		if now >= ready then
			if chosen == nil or last < chosen_last then
				chosen = slot
				chosen_last = last
			end
		elseif earliest == nil or ready < earliest then
			earliest = ready
		end
	else
		-- In flight: it frees when its lease is released (a live call renews
		-- the lease, so use the remaining lease as a bound). Counting it here
		-- keeps a merely BUSY pool from being mistaken for an EXHAUSTED one
		-- when every other slot is parked/cooling down.
		local lease_until = tonumber(active)
		if lease_until == nil or lease_until > now + lease_ms then
			lease_until = now + lease_ms
		end
		if lease_until < now then
			lease_until = now
		end
		if earliest == nil or lease_until < earliest then
			earliest = lease_until
		end
	end
end

if chosen ~= nil then
	redis.call('HSET', pool_key, chosen, now)
	redis.call('ZADD', act_key, now + lease_ms, chosen)
	redis.call('PEXPIRE', act_key, lease_ms * 2)
	return {1, chosen}
end
if earliest == nil then
	return {0, 250}
end
local wait = earliest - now
if wait < 0 then
	wait = 0
end
return {0, wait}
`)

// modelPoolReleaseScript clears a slot's in-flight lease once the call returns.
//
// KEYS[1] = active zset, ARGV[1] = slot ID
var modelPoolReleaseScript = redis.NewScript(`
redis.call('ZREM', KEYS[1], ARGV[1])
return 1
`)

// modelPoolHeartbeatScript extends a live slot lease. ZADD XX never recreates
// a member that was already released; PEXPIRE keeps the zset alive for long
// calls even if no other caller touches the pool.
//
// KEYS[1] = active zset, ARGV[1] = slot ID, ARGV[2] = new lease_expiry_ms,
// ARGV[3] = key_ttl_ms
var modelPoolHeartbeatScript = redis.NewScript(`
if redis.call('ZSCORE', KEYS[1], ARGV[1]) then
	redis.call('ZADD', KEYS[1], ARGV[2], ARGV[1])
	redis.call('PEXPIRE', KEYS[1], ARGV[3])
end
return 1
`)

// modelPoolTripScript puts one slot into exponential backoff (1m, 2m, 4m ...
// capped at 2h) and returns {backoff_ms, strikes}.
//
// KEYS[1] = backoff hash, KEYS[2] = strikes hash
// ARGV[1] = slot, ARGV[2] = now_ms
var modelPoolTripScript = redis.NewScript(`
local bk_key = KEYS[1]
local strikes_key = KEYS[2]
local slot = ARGV[1]
local now = tonumber(ARGV[2])

local strikes = redis.call('HINCRBY', strikes_key, slot, 1)
local backoff = 60000
local i = 1
while i < strikes and backoff < 7200000 do
	backoff = backoff * 2
	i = i + 1
end
redis.call('HSET', bk_key, slot, now + backoff)
redis.call('EXPIRE', bk_key, 86400)
redis.call('EXPIRE', strikes_key, 86400)
return {backoff, strikes}
`)

// modelPoolResetScript clears a slot's strike count after a successful call.
//
// KEYS[1] = backoff hash, KEYS[2] = strikes hash, ARGV[1] = slot
var modelPoolResetScript = redis.NewScript(`
redis.call('HDEL', KEYS[1], ARGV[1])
redis.call('HDEL', KEYS[2], ARGV[1])
return 1
`)

var (
	errNoModelPoolSlots = errors.New("model pool has no slots")
	// errModelPoolExhausted means every slot is cooling down / parked beyond
	// the bounded wait. Callers must NOT bypass the pool's backoff (that would
	// call a parked key again); the task-level retry reschedules instead.
	errModelPoolExhausted = errors.New("model pool exhausted (all slots cooling down)")
)

// luaInt64 normalizes the numeric types Redis returns from Lua scripts.
func luaInt64(v interface{}) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case float64:
		return int64(n), true
	case int:
		return int64(n), true
	case string:
		i, err := strconv.ParseInt(n, 10, 64)
		return i, err == nil
	default:
		return 0, false
	}
}

// acquireModelPoolSlot blocks until one slot is ready or ctx ends. On success
// it also returns a release func that clears the slot's in-flight lease.
func acquireModelPoolSlot(
	ctx context.Context, rdb *redis.Client, tenantID uint64, slots []modelPoolSlot,
) (modelPoolSlot, func(), error) {
	if len(slots) == 0 {
		return modelPoolSlot{}, func() {}, errNoModelPoolSlots
	}
	poolKey, bkKey, _, actKey := modelPoolRedisKeys(tenantID)
	keys := []string{poolKey, bkKey, actKey}
	slotIDs := make([]interface{}, 0, len(slots))
	for _, s := range slots {
		slotIDs = append(slotIDs, s.slotID)
	}

	for {
		if err := ctx.Err(); err != nil {
			return modelPoolSlot{}, func() {}, err
		}
		args := make([]interface{}, 0, 3+len(slotIDs))
		args = append(args,
			time.Now().UnixMilli(),
			modelPoolMinGap.Milliseconds(),
			modelPoolLeaseTTL.Milliseconds(),
		)
		args = append(args, slotIDs...)
		res, err := modelPoolAcquireScript.Run(ctx, rdb, keys, args...).Result()
		if err != nil {
			return modelPoolSlot{}, func() {}, fmt.Errorf("model pool acquire: %w", err)
		}
		arr, ok := res.([]interface{})
		if !ok || len(arr) < 2 {
			return modelPoolSlot{}, func() {}, fmt.Errorf("model pool acquire: unexpected result %T", res)
		}
		status, ok := luaNumber(arr[0])
		if !ok {
			return modelPoolSlot{}, func() {}, fmt.Errorf("model pool acquire: unexpected status %v", arr[0])
		}
		switch status {
		case 1:
			slotID, _ := arr[1].(string)
			for _, s := range slots {
				if s.slotID == slotID {
					return s, releaseModelPoolSlotFunc(rdb, tenantID, slotID), nil
				}
			}
			return modelPoolSlot{}, func() {}, fmt.Errorf("model pool acquire: unknown slot %q", slotID)
		case 2:
			return modelPoolSlot{}, func() {}, errNoModelPoolSlots
		default:
			waitMS, _ := luaInt64(arr[1])
			wait := time.Duration(waitMS) * time.Millisecond
			if wait <= 0 {
				wait = time.Millisecond
			}
			// No slot will be ready soon (e.g. every slot is parked until the
			// next daily quota reset): surface a distinct error so the caller
			// reschedules rather than bypassing the pool's backoff.
			if wait > modelPoolMaxWait {
				logger.Warnf(ctx,
					"[ModelPool] no ready slot (earliest in %s, > %s); requesting retry later",
					wait.Round(time.Second), modelPoolMaxWait)
				return modelPoolSlot{}, func() {}, errModelPoolExhausted
			}
			// Cap each sleep so context cancellation is observed promptly even
			// when every slot is in a multi-minute backoff.
			if wait > time.Second {
				wait = time.Second
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return modelPoolSlot{}, func() {}, ctx.Err()
			case <-timer.C:
			}
		}
	}
}

// releaseModelPoolSlotFunc returns an idempotent release func that clears the
// slot's active lease using a detached context (so cancellation still frees it).
func releaseModelPoolSlotFunc(rdb *redis.Client, tenantID uint64, slotID string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			if rdb == nil {
				return
			}
			_, _, _, actKey := modelPoolRedisKeys(tenantID)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = modelPoolReleaseScript.Run(ctx, rdb, []string{actKey}, slotID).Err()
		})
	}
}

// startModelPoolHeartbeat keeps a slot's in-flight lease fresh for the duration
// of a long provider call. The returned stop func is safe to call repeatedly.
func startModelPoolHeartbeat(rdb *redis.Client, tenantID uint64, slotID string) func() {
	if rdb == nil {
		return func() {}
	}
	_, _, _, actKey := modelPoolRedisKeys(tenantID)
	done := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(modelPoolLeaseTTL / 4)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = modelPoolHeartbeatScript.Run(ctx, rdb, []string{actKey},
					slotID,
					time.Now().Add(modelPoolLeaseTTL).UnixMilli(),
					(modelPoolLeaseTTL * 2).Milliseconds(),
				).Err()
				cancel()
			}
		}
	}()
	return func() { once.Do(func() { close(done) }) }
}

// tripModelPoolSlot records a failure and returns the applied backoff/strikes.
func tripModelPoolSlot(
	ctx context.Context, rdb *redis.Client, tenantID uint64, slotID string,
) (time.Duration, int64) {
	if rdb == nil {
		return 0, 0
	}
	_, bkKey, bksKey, _ := modelPoolRedisKeys(tenantID)
	res, err := modelPoolTripScript.Run(ctx, rdb, []string{bkKey, bksKey}, slotID, time.Now().UnixMilli()).Result()
	if err != nil {
		return 0, 0
	}
	arr, ok := res.([]interface{})
	if !ok || len(arr) < 2 {
		return 0, 0
	}
	backoffMS, _ := luaInt64(arr[0])
	strikes, _ := luaInt64(arr[1])
	return time.Duration(backoffMS) * time.Millisecond, strikes
}

// resetModelPoolSlot clears the strike count of a slot after a success.
func resetModelPoolSlot(ctx context.Context, rdb *redis.Client, tenantID uint64, slotID string) {
	if rdb == nil {
		return
	}
	_, bkKey, bksKey, _ := modelPoolRedisKeys(tenantID)
	_ = modelPoolResetScript.Run(ctx, rdb, []string{bkKey, bksKey}, slotID).Err()
}

// modelPoolChat is a chat.Chat facade that dispatches each call to one slot of
// the workspace's background model pool.
type modelPoolChat struct {
	svc       *modelService
	tenantID  uint64
	requested *types.Model
	slots     []modelPoolSlot
	// buildSlotClient overrides buildSlotChat in tests; production leaves it
	// nil and builds the real provider client for each slot.
	buildSlotClient func(context.Context, modelPoolSlot) (chat.Chat, error)
}

func (p *modelPoolChat) GetModelID() string   { return p.requested.ID }
func (p *modelPoolChat) GetModelName() string { return p.requested.Name }

// newModelPoolChat builds the pool facade for one background call site. It
// snapshots the workspace's active KnowledgeQA models once per task so the
// per-call dispatch does not re-query the database.
func (s *modelService) newModelPoolChat(ctx context.Context, tenantID uint64, requested *types.Model) (chat.Chat, bool) {
	models, err := s.repo.List(ctx, tenantID, types.ModelTypeKnowledgeQA, "")
	if err != nil {
		logger.Warnf(ctx, "[ModelPool] list chat models failed, falling back to model %s: %v", requested.ID, err)
		return nil, false
	}
	slots := buildModelPoolSlots(models)
	if len(slots) == 0 {
		return nil, false
	}
	return &modelPoolChat{
		svc:       s,
		tenantID:  tenantID,
		requested: requested,
		slots:     slots,
	}, true
}

// useModelPool reports whether this call site should use the background model
// pool. Interactive traffic, private evaluation and debug probes keep their
// explicitly selected model.
func (s *modelService) useModelPool(ctx context.Context, tenantID uint64) bool {
	if s.rdb == nil || !types.IsBackgroundTask(ctx) {
		return false
	}
	if types.PrivateEvaluation(ctx) {
		return false
	}
	a := types.ModelActivityFromContext(ctx)
	if a.Source == "debug" {
		return false
	}
	if a.Origin != nil && a.Origin.TenantID != 0 && a.Origin.TenantID != tenantID {
		return false
	}
	return true
}

func (p *modelPoolChat) slotChat(ctx context.Context, slot modelPoolSlot) (chat.Chat, error) {
	if p.buildSlotClient != nil {
		return p.buildSlotClient(ctx, slot)
	}
	return p.buildSlotChat(ctx, slot)
}

func (p *modelPoolChat) buildSlotChat(ctx context.Context, slot modelPoolSlot) (chat.Chat, error) {
	raw, err := p.svc.rawChatWithKey(ctx, slot.model, slot.apiKey)
	if err != nil {
		return nil, err
	}
	if p.svc.governance != nil {
		return p.svc.governance.Chat(ctx, p.tenantID, slot.model, raw, p.svc.rawChat), nil
	}
	return raw, nil
}

func (p *modelPoolChat) buildFallbackChat(ctx context.Context) (chat.Chat, error) {
	raw, err := p.svc.rawChat(ctx, p.requested)
	if err != nil {
		return nil, err
	}
	if p.svc.governance != nil {
		return p.svc.governance.Chat(ctx, p.tenantID, p.requested, raw, p.svc.rawChat), nil
	}
	return raw, nil
}

// prepare selects a slot and builds a governed client for that slot's model.
// Redis failures fail open to the requested model via the normal rawChat path.
// On a pooled result the release func must be called when the call completes.
func (p *modelPoolChat) prepare(ctx context.Context) (modelPoolSlot, chat.Chat, bool, func(), error) {
	// Respect the per-call exclusion set: a retry inside one logical call must
	// not land on the slot that just failed (it may be dying or throttled).
	slots := p.slots
	if excl := modelPoolExcludedSlotsFrom(ctx); len(excl) > 0 {
		filtered := make([]modelPoolSlot, 0, len(slots))
		for _, s := range slots {
			if _, bad := excl[s.slotID]; !bad {
				filtered = append(filtered, s)
			}
		}
		if len(filtered) == 0 {
			return modelPoolSlot{}, nil, false, func() {}, errModelPoolExhausted
		}
		slots = filtered
	}
	slot, releaseActive, err := acquireModelPoolSlot(ctx, p.svc.rdb, p.tenantID, slots)
	if err != nil {
		if ctx.Err() != nil {
			return modelPoolSlot{}, nil, false, func() {}, ctx.Err()
		}
		// Every slot is cooling down/parked: do not bypass the pool's backoff
		// by calling a possibly-parked model directly. Surface it so the task
		// retries later (asynq backoff) when a slot frees.
		if errors.Is(err, errModelPoolExhausted) {
			logger.Warnf(ctx, "[ModelPool] exhausted (all slots unavailable) for model %s: %v", p.requested.ID, err)
			return modelPoolSlot{}, nil, false, func() {}, err
		}
		logger.Warnf(ctx, "[ModelPool] acquire failed, falling back to model %s: %v", p.requested.ID, err)
		c, ferr := p.buildFallbackChat(ctx)
		return modelPoolSlot{}, c, false, func() {}, ferr
	}
	stopHeartbeat := startModelPoolHeartbeat(p.svc.rdb, p.tenantID, slot.slotID)
	release := func() {
		stopHeartbeat()
		releaseActive()
	}
	logger.Infof(ctx, "[ModelPool] tenant=%d slot=%s model=%s name=%s key_fp=%s",
		p.tenantID, slot.slotID, slot.model.ID, slot.model.Name, slot.keyFP)
	c, err := p.slotChat(ctx, slot)
	if err != nil {
		release()
		obsCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		p.observe(obsCtx, slot, true, err, true)
		cancel()
		return slot, nil, true, func() {}, err
	}
	return slot, c, true, release, nil
}

// observe records the outcome of a pooled call. Success clears strikes; any
// slot failure — including a 429 (quota/rate limit) and a per-slot attempt
// timeout while the caller is still waiting — backs the slot off on an
// exponential ladder (1m..2h, cap). We deliberately do NOT park a 429'd slot
// until a fixed daily boundary: that over-parked keys whose reset was seconds
// or a couple of hours away (e.g. a provider saying "retry in 14s"), needlessly
// sidelining usable capacity. A short-lived throttle now recovers in minutes; a
// spent daily quota backs off (capped) until the provider frees the key again.
//
// slotFailed is false when the logical call itself was cancelled or hit its
// own deadline: there is nothing to learn about the slot then.
func (p *modelPoolChat) observe(ctx context.Context, slot modelPoolSlot, pooled bool, err error, slotFailed bool) {
	if !pooled || p.svc.rdb == nil || ctx.Err() != nil {
		return
	}
	if err == nil {
		resetModelPoolSlot(ctx, p.svc.rdb, p.tenantID, slot.slotID)
		return
	}
	if !slotFailed {
		return
	}
	status := httpStatusFromErr(err)
	backoff, strikes := tripModelPoolSlot(ctx, p.svc.rdb, p.tenantID, slot.slotID)
	logger.Warnf(ctx, "[ModelPool] slot=%s model=%s name=%s key_fp=%s failed status=%d backoff=%s strikes=%d err=%v",
		slot.slotID, slot.model.ID, slot.model.Name, slot.keyFP, status, backoff.Round(time.Second), strikes, err)
}

// observeDetached runs observe on a context that survives caller cancellation
// so a terminal failure still backs off the slot.
func (p *modelPoolChat) observeDetached(ctx context.Context, slot modelPoolSlot, pooled bool, err error, slotFailed bool) {
	obsCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	p.observe(obsCtx, slot, pooled, err, slotFailed)
}

// poolSlotFailed reports whether an attempt error is a failure of the selected
// slot rather than the caller giving up. A per-slot attempt deadline that fires
// while the parent context is still live is the slot's fault (e.g. a hung
// gateway), so it must be backed off and retried on another slot just like a
// 5xx. Only an already-ended parent context (or an explicit cancellation that
// did not come from a slot timeout) is caller-side.
func poolSlotFailed(parent context.Context, err error) bool {
	if err == nil {
		return false
	}
	if parent.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	// DeadlineExceeded with a live parent is either our per-slot attempt
	// deadline or an inner provider timeout; both mean this slot failed.
	return true
}

// poolSlotRetryable reports whether a slot's failure should send the call to
// another slot instead of surfacing the error. Only pooled attempts qualify.
func poolSlotRetryable(err error, slotFailed bool) bool {
	if err == nil || !slotFailed {
		return false
	}
	// Any slot failure — HTTP status, governance circuit, a local
	// config/transport error, or a per-slot timeout while the caller still
	// waits — must not fail the logical call: try the next ready key.
	return true
}

func (p *modelPoolChat) Chat(
	ctx context.Context, messages []chat.Message, opts *chat.ChatOptions,
) (*types.ChatResponse, error) {
	var lastErr error
	attemptTimeout := modelPoolAttemptTimeoutFrom(ctx)
	// failedSlots accumulates the slot IDs that already failed inside THIS
	// logical call; each retry excludes them so the attempts spread across
	// distinct slots instead of re-hitting the same (possibly dying) one.
	failedSlots := make(map[string]struct{})
	for attempt := 0; attempt < modelPoolMaxAttempts; attempt++ {
		if attempt > 0 && len(failedSlots) > 0 {
			ids := make([]string, 0, len(failedSlots))
			for id := range failedSlots {
				ids = append(ids, id)
			}
			ctx = withModelPoolExcludedSlots(ctx, ids)
		}
		slot, client, pooled, release, err := p.prepare(ctx)
		if err != nil {
			return nil, err
		}
		if !pooled {
			// Fallback client (Redis unavailable): no slot state to protect.
			resp, callErr := client.Chat(ctx, messages, opts)
			release()
			return resp, callErr
		}
		// Each slot attempt gets its own deadline (when the caller configured
		// one), so switching slots restarts the clock instead of inheriting a
		// sliver left by a hung previous slot. The parent ctx still caps the
		// logical call as a whole.
		attemptCtx := ctx
		stopAttempt := func() {}
		if attemptTimeout > 0 {
			attemptCtx, stopAttempt = context.WithTimeout(ctx, attemptTimeout)
		}
		resp, callErr := client.Chat(types.WithModelSlot(attemptCtx, slot.identity()), messages, opts)
		attemptTimedOut := attemptTimeout > 0 && errors.Is(attemptCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		stopAttempt()
		release()
		slotFailed := poolSlotFailed(ctx, callErr)
		p.observeDetached(ctx, slot, true, callErr, slotFailed)
		if callErr == nil {
			return resp, nil
		}
		// Remember the failed slot so the next attempt avoids it.
		failedSlots[slot.slotID] = struct{}{}
		lastErr = callErr
		if !poolSlotRetryable(callErr, slotFailed) || attempt == modelPoolMaxAttempts-1 {
			return resp, callErr
		}
		if attemptTimedOut {
			logger.Warnf(ctx, "[ModelPool] slot=%s timed out after %s, retrying another slot (%d/%d)",
				slot.slotID, attemptTimeout, attempt+1, modelPoolMaxAttempts)
		} else {
			logger.Warnf(ctx, "[ModelPool] slot=%s failed, retrying another slot (%d/%d): %v",
				slot.slotID, attempt+1, modelPoolMaxAttempts, callErr)
		}
	}
	return nil, lastErr
}

func (p *modelPoolChat) ChatStream(
	ctx context.Context, messages []chat.Message, opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	var lastErr error
	failedSlots := make(map[string]struct{})
	for attempt := 0; attempt < modelPoolMaxAttempts; attempt++ {
		if attempt > 0 && len(failedSlots) > 0 {
			ids := make([]string, 0, len(failedSlots))
			for id := range failedSlots {
				ids = append(ids, id)
			}
			ctx = withModelPoolExcludedSlots(ctx, ids)
		}
		slot, client, pooled, release, err := p.prepare(ctx)
		if err != nil {
			return nil, err
		}
		ch, err := client.ChatStream(types.WithModelSlot(ctx, slot.identity()), messages, opts)
		if err == nil && ch == nil {
			release()
			p.observeDetached(ctx, slot, pooled, nil, false)
			return nil, nil
		}
		if err != nil {
			release()
			slotFailed := poolSlotFailed(ctx, err)
			p.observeDetached(ctx, slot, pooled, err, slotFailed)
			lastErr = err
			if pooled {
				failedSlots[slot.slotID] = struct{}{}
			}
			if !pooled || !poolSlotRetryable(err, slotFailed) || attempt == modelPoolMaxAttempts-1 {
				return nil, err
			}
			logger.Warnf(ctx, "[ModelPool] stream slot=%s failed to start, retrying another slot (%d/%d): %v",
				slot.slotID, attempt+1, modelPoolMaxAttempts, err)
			continue
		}
		// Ownership of the slot moves to the forwarding goroutine, which
		// releases it (and backs off on failure) when the stream ends.
		out := make(chan types.StreamResponse)
		go func() {
			defer close(out)
			var callErr error
			defer func() {
				release()
				p.observeDetached(ctx, slot, pooled, callErr, poolSlotFailed(ctx, callErr))
			}()
			for ev := range ch {
				if callErr == nil && ev.StreamCause != nil {
					callErr = ev.StreamCause
				}
				select {
				case out <- ev:
				case <-ctx.Done():
					go func() {
						for range ch {
						}
					}()
					return
				}
			}
		}()
		return out, nil
	}
	return nil, lastErr
}
