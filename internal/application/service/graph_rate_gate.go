package service

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Tencent/WeKnora/internal/logger"
)

// Graph extraction circuit breaker (rate-limit gate).
//
// A rate-limited LLM endpoint answers 429 immediately, so limiting concurrency
// (how many requests are in flight) does not limit how many requests we send
// per minute: every slot frees up the moment the 429 comes back. And because
// each chunk/batch extract is an independent asynq task, a per-task retry
// backoff does not stop the other queued tasks from hitting the endpoint
// either.
//
// The gate below is shared through Redis, so every worker sees it. When one
// graph extraction call is answered with a rate-limit error, a cooldown
// deadline is stored in Redis. Every other graph extract task that runs while
// the deadline is in the future returns a GraphRateLimitedError without
// calling the model; router.asynqRetryDelayFunc then retries those tasks
// after the cooldown instead of seconds later. Consecutive trips back off
// exponentially (1m, 2m, 4m ... capped at 2h), and the first successful call
// resets the strike count.
const (
	graphGateCooldownKey  = "weknora:graph_extract:rate_limit_until_ms"
	graphGateStrikesKey   = "weknora:graph_extract:rate_limit_strikes"
	graphGateStrikesTTL   = 24 * time.Hour
	graphGateBaseCooldown = time.Minute
	graphGateMaxCooldown  = 2 * time.Hour
)

// GraphRateLimitedError is returned from a graph extraction task when the
// shared rate-limit gate says the upstream model must not be called yet.
// router.asynqRetryDelayFunc retries the task after RetryAfter instead of
// using asynq's default exponential backoff.
type GraphRateLimitedError struct {
	RetryAfter time.Duration
	Reason     string
}

func (e *GraphRateLimitedError) Error() string {
	return fmt.Sprintf("graph extraction paused for %s: %s",
		e.RetryAfter.Round(time.Second), e.Reason)
}

// graphExtractGate is the Redis-backed circuit breaker shared by every graph
// extraction worker. A nil gate (lite mode / tests without Redis) fails open.
type graphExtractGate struct {
	rdb *redis.Client
	now func() time.Time
}

func newGraphExtractGate(rdb *redis.Client) *graphExtractGate {
	return &graphExtractGate{rdb: rdb, now: time.Now}
}

// remaining reports how much cooldown is left. Zero means the upstream may be
// called. Redis failures fail open so a cache outage cannot stall ingestion.
func (g *graphExtractGate) remaining(ctx context.Context) time.Duration {
	if g == nil || g.rdb == nil {
		return 0
	}
	raw, err := g.rdb.Get(ctx, graphGateCooldownKey).Result()
	if err != nil {
		return 0
	}
	untilMs, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	wait := time.Until(time.UnixMilli(untilMs))
	if wait <= 0 {
		return 0
	}
	return wait
}

// trip records a rate-limit failure and returns how long to stay quiet.
// Failures from tasks that were already in flight share the trip: while a
// cooldown is still active the existing deadline is reused instead of
// escalating once per in-flight 429.
func (g *graphExtractGate) trip(ctx context.Context) time.Duration {
	if g == nil || g.rdb == nil {
		return 0
	}
	if wait := g.remaining(ctx); wait > 0 {
		return wait
	}
	strikes, err := g.rdb.Incr(ctx, graphGateStrikesKey).Result()
	if err != nil {
		return graphGateBaseCooldown
	}
	g.rdb.Expire(ctx, graphGateStrikesKey, graphGateStrikesTTL)
	cooldown := graphGateBackoff(strikes)
	until := g.now().Add(cooldown)
	g.rdb.Set(ctx, graphGateCooldownKey, strconv.FormatInt(until.UnixMilli(), 10), cooldown+time.Minute)
	logger.Warnf(ctx, "[GraphGate] upstream rate limited, circuit open for %s (strike %d)", cooldown, strikes)
	return cooldown
}

// reset clears the strike count after a successful call. The cooldown key is
// left alone: it expires on its own and clearing it could let a concurrently
// failing task's gate reopen immediately.
func (g *graphExtractGate) reset(ctx context.Context) {
	if g == nil || g.rdb == nil {
		return
	}
	g.rdb.Del(ctx, graphGateStrikesKey)
}

// deferError builds the retryable error for a task held back by the gate.
// A little jitter keeps a whole retry wave from waking at the same instant.
func (g *graphExtractGate) deferError(reason string, wait time.Duration) error {
	if wait <= 0 {
		wait = graphGateBaseCooldown
	}
	return &GraphRateLimitedError{
		RetryAfter: wait + graphGateJitter(wait),
		Reason:     reason,
	}
}

// trippedError records the trip and returns the retryable error for the task
// that actually hit the rate limit.
func (g *graphExtractGate) trippedError(ctx context.Context, err error) error {
	cooldown := g.trip(ctx)
	if cooldown <= 0 {
		// No gate (lite mode): keep the plain error so asynq's default
		// backoff applies.
		return err
	}
	return g.deferError(err.Error(), cooldown)
}

func graphGateBackoff(strikes int64) time.Duration {
	if strikes < 1 {
		strikes = 1
	}
	d := graphGateBaseCooldown
	for i := int64(1); i < strikes && d < graphGateMaxCooldown; i++ {
		d *= 2
	}
	if d > graphGateMaxCooldown {
		d = graphGateMaxCooldown
	}
	return d
}

func graphGateJitter(wait time.Duration) time.Duration {
	ceiling := wait / 10
	if ceiling > 30*time.Second {
		ceiling = 30 * time.Second
	}
	if ceiling <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(ceiling)))
}
