package service

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/agent"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"golang.org/x/sync/errgroup"
)

// wikiTaxonomyPhaseMax bounds the WHOLE directory-planning pass of one delivery
// (chunks plus the folder-similarity embedding). The former 2-minute cap could
// not fit more than one chunk of a large batch, so every chunk after the first
// hit `context deadline exceeded`. The caller passes it as the stage cap (the
// pass may use the remaining delivery budget up to it), and each completed chunk
// is cached, so a very large batch converges across deliveries instead of
// rerunning from chunk 1.
const wikiTaxonomyPhaseMax = 20 * time.Minute

// wikiTaxonomyChunkTimeout bounds ONE planning chunk call. Per-chunk (instead of
// one shared deadline) means a slow provider fails only the chunk in flight; the
// chunks already planned are checkpointed and skipped on the next delivery.
const wikiTaxonomyChunkTimeout = 5 * time.Minute

// wikiTaxonomySlotAttemptTimeout bounds ONE provider-slot attempt inside a
// planning chunk. A healthy chunk takes 20-35s; 2 minutes leaves ample room
// while ensuring a hung gateway is abandoned, backed off and retried on the
// next slot with a fresh clock instead of consuming the chunk's whole budget.
const wikiTaxonomySlotAttemptTimeout = 2 * time.Minute

// wikiTaxonomyItem is one entity/concept page to be filed into the directory.
type wikiTaxonomyItem struct {
	slug     string
	title    string
	pageType string
	about    string
}

// planBatchTaxonomy assigns a directory path to every entity/concept slug in the
// batch in ONE planning pass (chunked for large batches), so the whole set lands
// on a single coherent tree that reuses existing folders. This replaces per-page,
// parallel CATEGORY invention — which couldn't converge, worst of all on the
// founding batch when the KB has no folders to anchor on. The returned map is
// keyed by slug; an entry may be an empty slice when the item is unclassifiable,
// which resolvePlannedFolders files under the explicit unfiled folder.
// Reduce applies these only to pages that don't already have a category.
//
// A chunk is only accepted (planned and cached) when its reply names EVERY slug
// in that chunk. A reply that silently drops slugs is retried once with the
// missing slugs called out; if they are still missing the chunk stays unplanned
// so a later delivery re-runs it instead of freezing the gaps forever (the root
// of root-directory residue).
//
// The base tree is frozen before the first chunk, so a chunk's prompt (and its
// content-addressed key) never depends on a sibling's output. That keeps a
// chunk reusable when a missing prefix chunk is filled in later, and lets the
// chunks run in parallel under their own per-chunk timeout.
//
// The second return value reports whether EVERY chunk was planned in this pass.
// Callers use it to decide whether the durable plan may be marked "taxonomy done":
// a partial pass must not, or later rounds would skip the chunks it never planned.
func (s *wikiIngestService) planBatchTaxonomy(
	ctx context.Context,
	chatModel chat.Chat,
	kb *types.KnowledgeBase,
	slugUpdates map[string][]SlugUpdate,
	lang string,
	cp *wikiStageCheckpoint,
) (map[string][]string, bool) {
	if kb == nil {
		return nil, true
	}
	items := collectTaxonomyItems(slugUpdates)
	if len(items) == 0 {
		// Nothing to file: vacuously complete, so the marker can be set.
		return nil, true
	}

	// Existing folders anchor reuse. Errors (e.g. a dialect without the query)
	// just mean the plan designs a fresh tree — no fatal dependency.
	var pool [][]string
	if s.wikiService != nil {
		paths, err := s.wikiService.ListDistinctCategoryPaths(ctx, kb.ID, wikiTaxonomyFolderPoolMax)
		if err != nil {
			logger.Warnf(ctx, "wiki ingest: list category paths for plan failed: %v", err)
		} else {
			pool = paths
		}
	}

	// Preprocess the pool down to the folders relevant to THIS batch, so the
	// planner reuses established folders without every prompt carrying the whole
	// directory. Small/healthy taxonomies are fed whole (best recall, no cost).
	// Frozen here, once: a later chunk must not see a tree a sibling changed.
	existing := s.selectRelevantFolders(ctx, kb, items, pool)

	chunks := (len(items) + wikiTaxonomyPlanChunkSize - 1) / wikiTaxonomyPlanChunkSize
	type taxChunkPlan struct {
		assignments map[string][]string
		planned     bool
	}
	plans := make([]taxChunkPlan, chunks)

	eg, ectx := errgroup.WithContext(ctx)
	eg.SetLimit(s.taxonomyParallelLimit())
	for start, index := 0, 1; start < len(items); start, index = start+wikiTaxonomyPlanChunkSize, index+1 {
		if ctx.Err() != nil {
			// The phase budget is gone; stop starting chunks. The ones that
			// never ran leave `complete` false below.
			break
		}
		end := start + wikiTaxonomyPlanChunkSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]
		chunkIdx := index
		slot := index - 1

		eg.Go(func() error {
			tree := formatExistingTaxonomyForPrompt(existing)
			if strings.TrimSpace(tree) == "" {
				tree = wikiTaxonomyEmptyTreeHint
			}

			var itemsBlock strings.Builder
			for _, it := range chunk {
				fmt.Fprintf(&itemsBlock, "- slug: %s | title: %s | type: %s | about: %s\n",
					it.slug, it.title, it.pageType, previewText(it.about, 120))
			}

			params := map[string]string{
				"ExistingTaxonomy": tree,
				"Items":            itemsBlock.String(),
				"Language":         lang,
			}
			hash := wikiStageInputHash(agent.WikiTaxonomyPlanPrompt, params)

			if cached, ok := cp.Get(types.WikiStageTaxonomyPlan, hash); ok {
				if assignments := parseTaxonomyAssignments(string(cached)); assignments != nil {
					missing, unknown := validateTaxonomyAssignments(chunk, assignments)
					if len(unknown) > 0 {
						logger.Warnf(ectx, "wiki ingest: taxonomy plan chunk %d/%d cached reply carries %d unknown slug(s); dropped",
							chunkIdx, chunks, len(unknown))
					}
					assignments = filterTaxonomyAssignmentsToChunk(chunk, assignments)
					if len(missing) == 0 {
						plans[slot] = taxChunkPlan{assignments: assignments, planned: true}
						logger.Infof(ectx, "wiki ingest: taxonomy plan chunk %d/%d (%d items) reused from checkpoint",
							chunkIdx, chunks, len(chunk))
						return nil
					}
					logger.Warnf(ectx, "wiki ingest: taxonomy plan chunk %d/%d cached reply coverage missing=%d; replanning",
						chunkIdx, chunks, len(missing))
				} else {
					// A row cached before the planner validated its output may hold a
					// malformed reply. Re-plan it; the next parseable Save overwrites
					// the row instead of freezing the bad one forever.
					logger.Warnf(ectx, "wiki ingest: taxonomy plan chunk %d/%d checkpoint is not parseable; replanning",
						chunkIdx, chunks)
				}
			}

			chunkCtx, stopChunk := wikiChildContext(ectx, wikiTaxonomyChunkTimeout)
			chunkCtx = withModelPoolAttemptTimeout(chunkCtx, wikiTaxonomySlotAttemptTimeout)
			raw, err := s.generateWithTemplate(chunkCtx, chatModel, agent.WikiTaxonomyPlanPrompt, params)
			stopChunk()
			if err != nil {
				logger.Warnf(ectx, "wiki ingest: taxonomy plan chunk %d/%d (%d items) failed: %v",
					chunkIdx, chunks, len(chunk), err)
				return nil
			}
			assignments := parseTaxonomyAssignments(raw)
			if assignments == nil {
				// Cache only parseable plans: a malformed reply must stay
				// re-attemptable and must not count as a planned chunk.
				logger.Warnf(ectx, "wiki ingest: taxonomy plan chunk %d/%d returned unparseable output; not cached",
					chunkIdx, chunks)
				return nil
			}
			missing, unknown := validateTaxonomyAssignments(chunk, assignments)
			if len(unknown) > 0 {
				logger.Warnf(ectx, "wiki ingest: taxonomy plan chunk %d/%d ignored %d unknown slug(s)",
					chunkIdx, chunks, len(unknown))
			}
			assignments = filterTaxonomyAssignmentsToChunk(chunk, assignments)
			if len(missing) > 0 {
				logger.Warnf(ectx, "wiki ingest: taxonomy plan chunk %d/%d coverage missing=%d; retrying once",
					chunkIdx, chunks, len(missing))
				retryParams := make(map[string]string, len(params))
				for k, v := range params {
					retryParams[k] = v
				}
				retryParams["Items"] = itemsBlock.String() +
					"\nThe previous answer omitted these slugs. Every slug below MUST appear exactly once in the output (use an empty path [] only if it truly belongs to no durable subject): " +
					strings.Join(missing, ", ")
				retryCtx, stopRetry := wikiChildContext(ectx, wikiTaxonomyChunkTimeout)
				retryCtx = withModelPoolAttemptTimeout(retryCtx, wikiTaxonomySlotAttemptTimeout)
				retryRaw, retryErr := s.generateWithTemplate(retryCtx, chatModel, agent.WikiTaxonomyPlanPrompt, retryParams)
				stopRetry()
				if retryErr != nil {
					logger.Warnf(ectx, "wiki ingest: taxonomy plan chunk %d/%d retry failed: %v",
						chunkIdx, chunks, retryErr)
				} else if retried := parseTaxonomyAssignments(retryRaw); retried != nil {
					for slug, path := range filterTaxonomyAssignmentsToChunk(chunk, retried) {
						existing, ok := assignments[slug]
						if !ok || (len(existing) == 0 && len(path) > 0) {
							assignments[slug] = path
						}
					}
				}
				if stillMissing, _ := validateTaxonomyAssignments(chunk, assignments); len(stillMissing) > 0 {
					// Never cache or count an incomplete chunk: leaving it
					// unplanned lets a later delivery redo it.
					logger.Warnf(ectx, "wiki ingest: taxonomy plan chunk %d/%d coverage missing=%d after retry; not cached",
						chunkIdx, chunks, len(stillMissing))
					return nil
				}
			}
			cp.Save(types.WikiStageTaxonomyPlan, hash, encodeTaxonomyAssignments(chunk, assignments))
			// 落盘放在每个 chunk 之后：并行规划期间硬中断（重启/OOM/被杀）时，
			// 已经规划好的 chunk 不该因为还在内存缓冲而全部丢失。
			cp.Flush()
			plans[slot] = taxChunkPlan{assignments: assignments, planned: true}
			logger.Infof(ectx, "wiki ingest: taxonomy plan chunk %d/%d (%d items) planned",
				chunkIdx, chunks, len(chunk))
			return nil
		})
	}
	_ = eg.Wait()

	// complete only when every chunk was planned or reused in this pass. A
	// failed chunk or an expiring phase budget leaves it false, so the caller
	// keeps the plan's TaxonomyDone marker unset and a later round re-runs the
	// pass (its per-chunk checkpoints make that a resume, not a re-plan).
	planned := 0
	complete := true
	result := make(map[string][]string, len(items))
	for i := range plans {
		if !plans[i].planned {
			complete = false
			continue
		}
		planned++
		for slug, path := range plans[i].assignments {
			result[slug] = types.CleanWikiCategoryPath(path)
		}
	}
	if planned < chunks {
		logger.Warnf(ctx, "wiki ingest: taxonomy plan incomplete (%d/%d chunks planned): %v",
			planned, chunks, ctx.Err())
	}
	result = canonicalizeTaxonomyTopLevels(result, existing)
	return result, complete
}

// canonicalizeTaxonomyTopLevels rewrites an assignment's first path segment to
// an already-known spelling when the two differ only by case, so chunks that
// plan independently against the frozen tree do not create "Person"/"person"
// siblings. Genuinely new top-level names are left untouched; exact duplicate
// paths still collapse later in FindOrCreateFolderPath.
func canonicalizeTaxonomyTopLevels(result map[string][]string, existing [][]string) map[string][]string {
	if len(result) == 0 {
		return result
	}
	key := func(seg string) string { return strings.ToLower(strings.TrimSpace(seg)) }
	base := make(map[string]string)
	for _, path := range existing {
		if len(path) == 0 {
			continue
		}
		k := key(path[0])
		if k == "" {
			continue
		}
		if _, ok := base[k]; !ok {
			base[k] = strings.TrimSpace(path[0])
		}
	}
	// Fresh spellings are collected per key and resolved deterministically: the
	// frozen base wins over anything planned now, and otherwise the
	// lexicographically smallest spelling wins so a parallel pass is stable.
	fresh := make(map[string][]string)
	for _, path := range result {
		if len(path) == 0 {
			continue
		}
		k := key(path[0])
		if k == "" {
			continue
		}
		seg := strings.TrimSpace(path[0])
		seen := false
		for _, s := range fresh[k] {
			if s == seg {
				seen = true
				break
			}
		}
		if !seen {
			fresh[k] = append(fresh[k], seg)
		}
	}
	for k, segs := range fresh {
		if _, ok := base[k]; ok {
			continue
		}
		min := segs[0]
		for _, s := range segs[1:] {
			if s < min {
				min = s
			}
		}
		base[k] = min
	}
	for slug, path := range result {
		if len(path) == 0 {
			continue
		}
		if c, ok := base[key(path[0])]; ok && c != path[0] {
			fixed := append([]string(nil), path...)
			fixed[0] = c
			result[slug] = fixed
		}
	}
	return result
}

// wikiUnfiledFolderEnv names the explicit fallback folder for entity/concept
// pages the planner left without a path (either an explicit empty path or a
// slug never assigned one). Root is reserved for system pages (index/summary),
// so an unclassifiable page lands in a visible folder instead of disappearing
// from the directory tree.
const wikiUnfiledFolderEnv = "WEKNORA_WIKI_UNFILED_FOLDER"

func wikiUnfiledFolderName() string {
	if name := strings.TrimSpace(os.Getenv(wikiUnfiledFolderEnv)); name != "" {
		return name
	}
	return "待分类"
}

// resolvePlannedFolders reifies the planner's per-slug paths into real
// wiki_folders rows and returns a slug -> folder id map. Folder creation is
// done here, sequentially and before the parallel reduce phase, so reduce only
// assigns pre-resolved ids and never races two goroutines into creating the
// same folder. Distinct paths are resolved once and cached. An explicit empty
// path (or blank labels) resolves to the configured unfiled folder so no
// planned entity/concept page stays at the root; a resolution failure is
// omitted (the page keeps its current placement).
func (s *wikiIngestService) resolvePlannedFolders(
	ctx context.Context, kb *types.KnowledgeBase, planned map[string][]string,
) map[string]string {
	if kb == nil || len(planned) == 0 || s.wikiService == nil {
		return nil
	}
	unfiled := []string{wikiUnfiledFolderName()}
	pathCache := make(map[string]string) // "a/b" -> folder id
	out := make(map[string]string, len(planned))
	unfiledSlugs := 0
	for slug, path := range planned {
		clean := types.CleanWikiCategoryPath(path)
		if len(clean) == 0 {
			clean = unfiled
			unfiledSlugs++
		}
		key := strings.Join(clean, "/")
		fid, ok := pathCache[key]
		if !ok {
			resolved, _, err := s.wikiService.FindOrCreateFolderPath(ctx, kb.ID, kb.TenantID, clean)
			if err != nil {
				logger.Warnf(ctx, "wiki ingest: resolve folder %q failed: %v", key, err)
				pathCache[key] = "" // negative-cache so we don't retry per slug
				continue
			}
			fid = resolved
			pathCache[key] = fid
		}
		if fid != "" {
			out[slug] = fid
		}
	}
	if unfiledSlugs > 0 {
		logger.Infof(ctx, "wiki ingest: taxonomy unfiled fallback folder %q used for %d slug(s)", unfiled[0], unfiledSlugs)
	}
	return out
}

// selectRelevantFolders narrows the existing folder pool to the subset worth
// showing the planner for THIS batch. A healthy navigation directory is small,
// so it is fed whole (perfect reuse recall, no embedding cost). Only once folders
// are numerous does similarity preprocessing kick in: all level-1 folders are
// always kept as coarse anchors, and each item pulls in its nearest deeper
// folders by embedding similarity. KBs without an embedding model (wiki-only)
// fall back to a capped feed-all.
func (s *wikiIngestService) selectRelevantFolders(
	ctx context.Context, kb *types.KnowledgeBase, items []wikiTaxonomyItem, pool [][]string,
) [][]string {
	if len(pool) <= wikiTaxonomyFeedAllMaxFolders {
		return pool
	}

	// Split into always-kept level-1 anchors and the deeper candidate folders
	// that similarity selects among.
	l1Seen := make(map[string]struct{})
	var l1Paths, deeper [][]string
	for _, p := range pool {
		if len(p) == 0 {
			continue
		}
		if _, ok := l1Seen[p[0]]; !ok {
			l1Seen[p[0]] = struct{}{}
			l1Paths = append(l1Paths, []string{p[0]})
		}
		if len(p) >= 2 {
			deeper = append(deeper, p)
		}
	}

	// Gate purely on whether an embedding model is configured — NOT on
	// NeedsEmbeddingModel(), which is false for wiki-only KBs that may still
	// opt into an embedding model purely for directory/taxonomy similarity.
	if strings.TrimSpace(kb.EmbeddingModelID) == "" || len(deeper) == 0 {
		return capFolders(pool, wikiTaxonomyPromptMaxPaths)
	}

	embedder, err := getEmbeddingModelForTenant(
		ctx, s.modelService, kb.EmbeddingModelID, kb.TenantID,
	)
	if err != nil {
		logger.Warnf(ctx, "wiki ingest: taxonomy plan embed model unavailable, feeding all folders: %v", err)
		return capFolders(pool, wikiTaxonomyPromptMaxPaths)
	}

	folderTexts := make([]string, len(deeper))
	for i, p := range deeper {
		folderTexts[i] = strings.Join(p, " / ")
	}
	itemTexts := make([]string, len(items))
	for i, it := range items {
		itemTexts[i] = strings.TrimSpace(it.title + " " + previewText(it.about, 120))
	}

	// Through the pool, not straight at the provider: BatchEmbedWithPool is
	// what splits the inputs by BATCH_EMBED_SIZE. Calling BatchEmbed directly
	// put every folder (or item) into one request, which a provider with a
	// per-request input-count limit rejects however low that setting is
	// (#3390).
	folderVecs, err := embedder.BatchEmbedWithPool(ctx, embedder, folderTexts)
	if err != nil {
		logger.Warnf(ctx, "wiki ingest: taxonomy plan folder embed failed, feeding all folders: %v", err)
		return capFolders(pool, wikiTaxonomyPromptMaxPaths)
	}
	itemVecs, err := embedder.BatchEmbedWithPool(ctx, embedder, itemTexts)
	if err != nil {
		logger.Warnf(ctx, "wiki ingest: taxonomy plan item embed failed, feeding all folders: %v", err)
		return capFolders(pool, wikiTaxonomyPromptMaxPaths)
	}

	selected := append(l1Paths, selectFoldersByVectors(deeper, folderVecs, itemVecs, wikiTaxonomyRelevantTopK)...)
	return capFolders(selected, wikiTaxonomyPromptMaxPaths)
}

// selectFoldersByVectors returns the deeper folders that rank in any item's
// top-K by cosine similarity, preserving the input order for determinism.
func selectFoldersByVectors(deeper [][]string, folderVecs, itemVecs [][]float32, topK int) [][]string {
	if len(deeper) != len(folderVecs) || len(itemVecs) == 0 || topK <= 0 {
		return nil
	}
	chosen := make(map[int]struct{})
	for _, iv := range itemVecs {
		type scored struct {
			idx int
			sim float64
		}
		ranking := make([]scored, 0, len(folderVecs))
		for fi, fv := range folderVecs {
			ranking = append(ranking, scored{fi, cosineSimilarity(iv, fv)})
		}
		sort.SliceStable(ranking, func(a, b int) bool { return ranking[a].sim > ranking[b].sim })
		for k := 0; k < topK && k < len(ranking); k++ {
			chosen[ranking[k].idx] = struct{}{}
		}
	}
	out := make([][]string, 0, len(chosen))
	for i := range deeper {
		if _, ok := chosen[i]; ok {
			out = append(out, deeper[i])
		}
	}
	return out
}

// cosineSimilarity returns the cosine of two equal-length vectors, or 0 for empty
// / mismatched / zero-norm inputs.
func cosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// capFolders truncates a folder list to at most max entries (max <= 0 = no cap).
func capFolders(paths [][]string, max int) [][]string {
	if max > 0 && len(paths) > max {
		return paths[:max]
	}
	return paths
}

// collectTaxonomyItems extracts the entity/concept pages from a batch's slug
// updates, in deterministic slug order so chunk boundaries are stable. Summary
// and retract-only slugs are skipped (they carry no directory category).
func collectTaxonomyItems(slugUpdates map[string][]SlugUpdate) []wikiTaxonomyItem {
	slugs := make([]string, 0, len(slugUpdates))
	for slug := range slugUpdates {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)

	items := make([]wikiTaxonomyItem, 0, len(slugs))
	for _, slug := range slugs {
		for _, u := range slugUpdates[slug] {
			if u.Type != types.WikiPageTypeEntity && u.Type != types.WikiPageTypeConcept {
				continue
			}
			title := strings.TrimSpace(u.Item.Name)
			if title == "" {
				title = slug
			}
			items = append(items, wikiTaxonomyItem{
				slug:     slug,
				title:    title,
				pageType: u.Type,
				about:    strings.TrimSpace(u.Item.Description),
			})
			break // one entry per slug is enough for classification
		}
	}
	return items
}

// parseTaxonomyAssignments parses the planning LLM's JSON into a slug → path map.
// Malformed output yields nil; individual entries with a blank slug are dropped.
func parseTaxonomyAssignments(raw string) map[string][]string {
	raw = cleanLLMJSON(raw)
	if raw == "" {
		return nil
	}
	var parsed struct {
		Assignments []struct {
			Slug string   `json:"slug"`
			Path []string `json:"path"`
		} `json:"assignments"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil
	}
	out := make(map[string][]string, len(parsed.Assignments))
	for _, a := range parsed.Assignments {
		slug := strings.TrimSpace(a.Slug)
		if slug == "" {
			continue
		}
		out[slug] = a.Path
	}
	return out
}

// filterTaxonomyAssignmentsToChunk keeps only the slugs that actually belong
// to this chunk (a model may echo a stale or invented slug) and drops them from
// the output otherwise. A present slug with a nil/empty path is preserved so
// callers can tell "answered as unclassifiable" apart from "omitted".
func filterTaxonomyAssignmentsToChunk(
	chunk []wikiTaxonomyItem, assignments map[string][]string,
) map[string][]string {
	if len(assignments) == 0 {
		return assignments
	}
	allowed := make(map[string]struct{}, len(chunk))
	for _, it := range chunk {
		allowed[it.slug] = struct{}{}
	}
	out := make(map[string][]string, len(chunk))
	for slug, path := range assignments {
		if _, ok := allowed[slug]; !ok {
			continue
		}
		if path == nil {
			path = []string{}
		}
		out[slug] = path
	}
	return out
}

// validateTaxonomyAssignments checks a planner reply against the chunk it was
// asked to classify. missing lists, in chunk order, the slugs the reply did not
// name at all; unknown lists, sorted, slugs the reply named that are not in the
// chunk (ignored when the plan is cached). A named slug with an explicit empty
// path counts as answered (unclassifiable), not missing.
func validateTaxonomyAssignments(
	chunk []wikiTaxonomyItem, assignments map[string][]string,
) (missing []string, unknown []string) {
	allowed := make(map[string]struct{}, len(chunk))
	for _, it := range chunk {
		allowed[it.slug] = struct{}{}
		if _, ok := assignments[it.slug]; !ok {
			missing = append(missing, it.slug)
		}
	}
	for slug := range assignments {
		if _, ok := allowed[slug]; !ok {
			unknown = append(unknown, slug)
		}
	}
	sort.Strings(unknown)
	return missing, unknown
}

// encodeTaxonomyAssignments serializes a coverage-complete chunk plan in the
// same JSON shape the planner returns, so a cached checkpoint built from a
// retry merge parses back into the exact verified mapping.
func encodeTaxonomyAssignments(chunk []wikiTaxonomyItem, assignments map[string][]string) []byte {
	type assignment struct {
		Slug string   `json:"slug"`
		Path []string `json:"path"`
	}
	out := struct {
		Assignments []assignment `json:"assignments"`
	}{Assignments: make([]assignment, 0, len(chunk))}
	for _, it := range chunk {
		path, ok := assignments[it.slug]
		if !ok {
			continue
		}
		if path == nil {
			path = []string{}
		}
		out.Assignments = append(out.Assignments, assignment{Slug: it.slug, Path: path})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return raw
}
