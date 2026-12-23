package service

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"
)

// WikiIngestTimeout is shared by automatic, manual and recovery triggers.
// Asynq serializes timeouts in whole seconds. Reject durations that would
// disable its deadline or outlive the housekeeping hold on a stalled queue.
func WikiIngestTimeout() time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(os.Getenv("WEKNORA_WIKI_INGEST_TIMEOUT")))
	if err != nil || d < time.Second || d > 24*time.Hour {
		return time.Hour
	}
	return d.Truncate(time.Second)
}

func wikiClaimLifetime() time.Duration {
	return max(wikiClaimStaleAfter, WikiIngestTimeout()+30*time.Minute)
}

// Per-stage budget env names. Empty or invalid values fall back to
// WikiIngestTimeout, so an unconfigured deployment behaves exactly as before.
const (
	wikiStageMapTimeoutEnv      = "WEKNORA_WIKI_MAP_TIMEOUT"
	wikiStageTaxonomyTimeoutEnv = "WEKNORA_WIKI_TAXONOMY_TIMEOUT"
	wikiStageReduceTimeoutEnv   = "WEKNORA_WIKI_REDUCE_TIMEOUT"
	wikiStageHandoffEnv         = "WEKNORA_WIKI_STAGE_HANDOFF"
	wikiTaxonomyParallelEnv     = "WEKNORA_WIKI_TAXONOMY_PARALLEL"
)

// WikiStageTimeout returns the work budget of one wiki stage. Bounding each
// stage separately lets a slow Map stop without eating the time a later stage
// needs; the outer delivery deadline still caps the whole attempt, so the
// claim lease continues to cover it.
func WikiStageTimeout(envName string) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(os.Getenv(envName)))
	if err != nil || d < time.Second || d > 24*time.Hour {
		return WikiIngestTimeout()
	}
	return d.Truncate(time.Second)
}

// wikiStageHandoffEnabled reports whether a delivery must stop at a stage
// boundary. Off by default: the stages then share one delivery exactly as
// before. When on, a delivery that actually ran a stage releases its claim and
// schedules a follow-up so the next delivery resumes the next stage from the
// durable checkpoints (frozen Map plan / TaxonomyDone / page receipts). Both
// modes keep every attempt inside wikiClaimLifetime.
func wikiStageHandoffEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(wikiStageHandoffEnv))) {
	case "1", "true", "yes", "on", "strict":
		return true
	default:
		return false
	}
}

// wikiMapDegradeFailRatio returns the percentage of Pass 0 segments whose
// failure turns a build into a Map failure instead of a recorded degradation.
// Unset/0 means record-only: any ratio is logged and stored in the plan, but
// never fails the document. Operators set it (e.g. 20) to stop builds that
// silently lose too much content.
func wikiMapDegradeFailRatio() float64 {
	v := strings.TrimSpace(os.Getenv("WEKNORA_WIKI_MAP_DEGRADE_FAIL_RATIO"))
	if v == "" {
		return 0
	}
	ratio, err := strconv.ParseFloat(v, 64)
	if err != nil || ratio < 0 {
		return 0
	}
	return ratio
}

// wikiLargePageModel returns the model ID used when a page is too large for
// the batch's synthesis model (env override). Empty keeps the batch model.
func wikiLargePageModel() string {
	return strings.TrimSpace(os.Getenv("WEKNORA_WIKI_LARGE_PAGE_MODEL"))
}

// wikiLargePageChars is the stored-content size above which a page edit uses
// the large-page model. Free/bridge models degrade badly on whole-page
// rewrites of very large pages (table rows get dropped).
func wikiLargePageChars() int {
	const fallback = 30000
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("WEKNORA_WIKI_LARGE_PAGE_CHARS")))
	if err != nil || n < 1000 {
		return fallback
	}
	return n
}

// wikiTaxonomyParallel bounds how many directory-planning chunks one delivery
// runs at once. Chunks are independent because the planner no longer feeds an
// earlier chunk's output into a later chunk's prompt, so this trades only model
// concurrency, not coherence. Kept small by default: the model pool is the
// shared bottleneck.
func wikiTaxonomyParallel() int {
	const fallback = 3
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(wikiTaxonomyParallelEnv)))
	if err != nil || n < 1 {
		return fallback
	}
	if n > 8 {
		return 8
	}
	return n
}

// Reserve time inside the actual delivery deadline. A worker may be processing
// an old trigger with a different timeout. A shorter child deadline must never
// cancel its parent or be used for the durable handoff.
func wikiWorkContext(ctx context.Context, reserve time.Duration, divisor int) (context.Context, context.CancelFunc) {
	if end, ok := ctx.Deadline(); ok {
		left := time.Until(end)
		return context.WithDeadline(ctx, end.Add(-min(reserve, max(0, left/time.Duration(divisor)))))
	}
	return context.WithCancel(ctx)
}

func wikiPhaseContext(ctx context.Context, limit time.Duration, divisor int) (context.Context, context.CancelFunc) {
	if end, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(end)/time.Duration(divisor))
	}
	return context.WithTimeout(ctx, limit)
}

// wikiChildContext bounds ONE step inside an already-bounded phase. Unlike
// wikiPhaseContext it never divides the parent's remaining time: a sequence of
// steps (e.g. taxonomy planning chunks) each gets its full per-step allowance
// while the phase deadline still stops the sequence as a whole. The child never
// outlives the parent, so an expiring delivery still cuts the step short.
func wikiChildContext(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if end, ok := ctx.Deadline(); ok {
		if left := time.Until(end); left < limit {
			limit = left
		}
	}
	return context.WithTimeout(ctx, limit)
}

// Only the publication of durable receipts and the final counter transaction
// may use the cleanup grace. All documents share a single absolute deadline,
// so a backlog cannot extend it per page. Preserve explicit worker shutdown.
func wikiSettlementContext(ctx context.Context) (context.Context, context.CancelFunc) {
	end, ok := ctx.Deadline()
	if !ok || ctx.Err() == context.Canceled {
		return context.WithCancel(ctx)
	}
	grace, cancel := context.WithDeadline(context.WithoutCancel(ctx), end.Add(wikiIngestCleanupTimeout))
	stop := context.AfterFunc(ctx, func() {
		if ctx.Err() == context.Canceled {
			cancel()
		}
	})
	return grace, func() {
		stop()
		cancel()
	}
}
