package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/agent"
	"github.com/Tencent/WeKnora/internal/types"
)

func TestValidateTaxonomyAssignments(t *testing.T) {
	chunk := []wikiTaxonomyItem{
		{slug: "entity/a"}, {slug: "entity/b"}, {slug: "entity/c"},
	}
	// Full coverage, including an explicit empty path as a valid answer.
	missing, unknown := validateTaxonomyAssignments(chunk, map[string][]string{
		"entity/a": {"人物"},
		"entity/b": {},
		"entity/c": {"地点"},
	})
	require.Empty(t, missing)
	require.Empty(t, unknown)

	// Missing slug keeps chunk order; unknown slug is reported separately.
	missing, unknown = validateTaxonomyAssignments(chunk, map[string][]string{
		"entity/c":      {"地点"},
		"entity/stale":  {"人物"},
		"entity/ghost2": {},
	})
	require.Equal(t, []string{"entity/a", "entity/b"}, missing)
	require.Equal(t, []string{"entity/ghost2", "entity/stale"}, unknown)
}

func taxonomyCoverageUpdates() map[string][]SlugUpdate {
	return map[string][]SlugUpdate{
		"entity/a": {{Slug: "entity/a", Type: types.WikiPageTypeEntity, Item: extractedItem{Name: "A"}}},
		"entity/b": {{Slug: "entity/b", Type: types.WikiPageTypeEntity, Item: extractedItem{Name: "B"}}},
	}
}

// A reply that silently drops a slug must be retried once with the missing
// slugs called out; the merged, coverage-complete plan is what gets cached.
func TestWikiTaxonomyPlannerRetriesMissingSlugsAndCachesCompletePlan(t *testing.T) {
	repo := &stageCheckpointFakeRepo{}
	claim := stageCheckpointClaim()
	kb := &types.KnowledgeBase{ID: "kb-1"}
	m := newWikiPageRetryModel()
	m.respond = func(_ context.Context, purpose, prompt string, _ int) (string, error) {
		if purpose != "wiki_taxonomy_plan" {
			return "", fmt.Errorf("unexpected purpose %q", purpose)
		}
		if strings.Contains(prompt, "omitted these slugs") {
			return `{"assignments":[{"slug":"entity/a","path":["人物"]},{"slug":"entity/b","path":["地点"]}]}`, nil
		}
		return `{"assignments":[{"slug":"entity/a","path":["人物"]}]}`, nil
	}

	cp := newWikiStageCheckpoint(context.Background(), repo, claim)
	plan, complete := (&wikiIngestService{}).planBatchTaxonomy(
		context.Background(), m, kb, taxonomyCoverageUpdates(), "zh-CN", cp,
	)
	cp.Flush()
	require.True(t, complete, "the retry completed the chunk")
	require.Len(t, plan, 2)
	require.Equal(t, []string{"人物"}, plan["entity/a"])
	require.Equal(t, []string{"地点"}, plan["entity/b"])
	require.Equal(t, 2, m.count("wiki_taxonomy_plan"))
	require.Equal(t, 1, taxonomyCheckpointRows(repo), "the merged complete plan is cached")

	// A second pass reuses the cached complete plan without calling the model.
	next := newWikiStageCheckpoint(context.Background(), repo, claim)
	again, complete := (&wikiIngestService{}).planBatchTaxonomy(
		context.Background(), m, kb, taxonomyCoverageUpdates(), "zh-CN", next,
	)
	require.True(t, complete)
	require.Equal(t, plan, again)
	require.Equal(t, 2, m.count("wiki_taxonomy_plan"))
}

// If the retry still omits a slug the chunk is not cached and the pass stays
// incomplete, so a later delivery re-runs it instead of freezing the gap.
func TestWikiTaxonomyPlannerRejectsChunkStillMissingSlugs(t *testing.T) {
	repo := &stageCheckpointFakeRepo{}
	claim := stageCheckpointClaim()
	m := newWikiPageRetryModel()
	m.respond = func(_ context.Context, purpose, _ string, _ int) (string, error) {
		if purpose != "wiki_taxonomy_plan" {
			return "", fmt.Errorf("unexpected purpose %q", purpose)
		}
		return `{"assignments":[{"slug":"entity/a","path":["人物"]}]}`, nil
	}

	cp := newWikiStageCheckpoint(context.Background(), repo, claim)
	plan, complete := (&wikiIngestService{}).planBatchTaxonomy(
		context.Background(), m, &types.KnowledgeBase{ID: "kb-1"}, taxonomyCoverageUpdates(), "zh-CN", cp,
	)
	cp.Flush()
	require.False(t, complete)
	require.NotContains(t, plan, "entity/b")
	require.Equal(t, 2, m.count("wiki_taxonomy_plan"), "one initial call + one coverage retry")
	require.Equal(t, 0, taxonomyCheckpointRows(repo), "an incomplete chunk must not be cached")
}

// A checkpoint row written before coverage validation may omit slugs. It must
// not be trusted; the chunk is replanned and the row rewritten.
func TestWikiTaxonomyCachedReplyMissingSlugIsReplanned(t *testing.T) {
	updates := taxonomyCoverageUpdates()
	items := collectTaxonomyItems(updates)
	var itemsBlock strings.Builder
	for _, it := range items {
		fmt.Fprintf(&itemsBlock, "- slug: %s | title: %s | type: %s | about: %s\n",
			it.slug, it.title, it.pageType, previewText(it.about, 120))
	}
	params := map[string]string{
		"ExistingTaxonomy": wikiTaxonomyEmptyTreeHint,
		"Items":            itemsBlock.String(),
		"Language":         "zh-CN",
	}
	hash := wikiStageInputHash(agent.WikiTaxonomyPlanPrompt, params)
	payload, err := json.Marshal(`{"assignments":[{"slug":"entity/a","path":["人物"]}]}`)
	require.NoError(t, err)
	repo := &stageCheckpointFakeRepo{stored: []types.WikiIngestStageCheckpoint{{
		Stage: types.WikiStageTaxonomyPlan, InputHash: hash, Payload: payload,
	}}}

	m := newWikiPageRetryModel()
	m.respond = func(_ context.Context, purpose, prompt string, _ int) (string, error) {
		if purpose != "wiki_taxonomy_plan" {
			return "", fmt.Errorf("unexpected purpose %q", purpose)
		}
		var sb strings.Builder
		sb.WriteString(`{"assignments":[`)
		first := true
		for _, line := range strings.Split(prompt, "\n") {
			const marker = "- slug: "
			at := strings.Index(line, marker)
			if at < 0 {
				continue
			}
			slug := strings.TrimSpace(strings.Split(line[at+len(marker):], " |")[0])
			if !first {
				sb.WriteString(",")
			}
			first = false
			fmt.Fprintf(&sb, `{"slug":%q,"path":["人物"]}`, slug)
		}
		sb.WriteString("]}")
		return sb.String(), nil
	}

	cp := newWikiStageCheckpoint(context.Background(), repo, stageCheckpointClaim())
	plan, complete := (&wikiIngestService{}).planBatchTaxonomy(
		context.Background(), m, &types.KnowledgeBase{ID: "kb-1"}, updates, "zh-CN", cp,
	)
	require.True(t, complete)
	require.Len(t, plan, 2)
	require.Equal(t, 1, m.count("wiki_taxonomy_plan"), "an incomplete cached row must be replanned")
}

// The planner's explicit empty path must resolve to the unfiled folder instead
// of leaving the page at the root.
func TestResolvePlannedFoldersFilesEmptyPathUnderUnfiledFolder(t *testing.T) {
	t.Setenv(wikiUnfiledFolderEnv, "待分类")
	wikiSvc := &refileFakeWikiService{moved: map[string]string{}}
	s := &wikiIngestService{wikiService: wikiSvc}
	kb := &types.KnowledgeBase{ID: "kb-1", TenantID: 1}
	out := s.resolvePlannedFolders(context.Background(), kb, map[string][]string{
		"entity/unclassified": {},
		"entity/person":       {"人物"},
	})
	require.Equal(t, "folder-待分类", out["entity/unclassified"])
	require.Equal(t, "folder-人物", out["entity/person"])
	require.Contains(t, wikiSvc.resolvedPaths, "待分类")
}
