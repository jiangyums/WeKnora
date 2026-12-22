package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/types"
)

func TestWikiTaxonomyParallelDefaultAndClamp(t *testing.T) {
	t.Setenv(wikiTaxonomyParallelEnv, "")
	require.Equal(t, 3, wikiTaxonomyParallel(), "unset parallel must fall back to the small default")
	t.Setenv(wikiTaxonomyParallelEnv, "0")
	require.Equal(t, 3, wikiTaxonomyParallel())
	t.Setenv(wikiTaxonomyParallelEnv, "wrong")
	require.Equal(t, 3, wikiTaxonomyParallel())
	t.Setenv(wikiTaxonomyParallelEnv, "2")
	require.Equal(t, 2, wikiTaxonomyParallel())
	t.Setenv(wikiTaxonomyParallelEnv, "99")
	require.Equal(t, 8, wikiTaxonomyParallel(), "parallelism must stay bounded near the model pool")
}

func taxonomyPlanAssignments(prompt string) (string, error) {
	var slugs []string
	for _, line := range strings.Split(prompt, "\n") {
		const marker = "- slug: "
		at := strings.Index(line, marker)
		if at < 0 {
			continue
		}
		slugs = append(slugs, strings.TrimSpace(strings.Split(line[at+len(marker):], " |")[0]))
	}
	var sb strings.Builder
	sb.WriteString(`{"assignments":[`)
	for i, slug := range slugs {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, `{"slug":%q,"path":["人物"]}`, slug)
	}
	sb.WriteString(`]}`)
	return sb.String(), nil
}

func taxonomyParallelSlugUpdates(n int) map[string][]SlugUpdate {
	updates := make(map[string][]SlugUpdate, n)
	for i := 0; i < n; i++ {
		slug := fmt.Sprintf("entity/topic-%03d", i)
		updates[slug] = []SlugUpdate{{
			Slug: slug, Type: types.WikiPageTypeEntity,
			Item: extractedItem{Name: fmt.Sprintf("Topic %d", i), Description: "facts"},
		}}
	}
	return updates
}

func taxonomyCheckpointRows(repo *stageCheckpointFakeRepo) int {
	seen := make(map[string]bool)
	for _, row := range repo.stored {
		if row.Stage == types.WikiStageTaxonomyPlan {
			seen[row.InputHash] = true
		}
	}
	return len(seen)
}

// With the base tree frozen before the first chunk, filling in a missing prefix
// chunk must not invalidate its siblings: the later chunks keep the same
// content-addressed key and stay reused instead of being replanned.
func TestWikiTaxonomyParallelFreezesTreeSoSiblingsStayReused(t *testing.T) {
	repo := &stageCheckpointFakeRepo{}
	claim := stageCheckpointClaim()
	ctx := context.Background()
	kb := &types.KnowledgeBase{ID: "kb-1"}
	updates := taxonomyParallelSlugUpdates(130) // 3 chunks of 60/60/10

	m := newWikiPageRetryModel()
	var mu sync.Mutex
	var prompts []string
	m.respond = func(_ context.Context, purpose, prompt string, _ int) (string, error) {
		if purpose != "wiki_taxonomy_plan" {
			return wikiCostFixtureResponse(purpose, 2)
		}
		mu.Lock()
		prompts = append(prompts, prompt)
		mu.Unlock()
		return taxonomyPlanAssignments(prompt)
	}

	first := newWikiStageCheckpoint(ctx, repo, claim)
	plan, complete := (&wikiIngestService{}).planBatchTaxonomy(ctx, m, kb, updates, "Chinese (Simplified)", first)
	require.True(t, complete, "all three chunks were planned")
	require.Len(t, plan, 130)
	mu.Lock()
	require.Len(t, prompts, 3, "three chunks plan in parallel")
	mu.Unlock()
	require.Equal(t, 3, taxonomyCheckpointRows(repo))

	// Second delivery: chunk 1 fails. Its siblings must still be cache hits.
	var early string
	for _, p := range prompts {
		if strings.Contains(p, "entity/topic-000") {
			early = p
			break
		}
	}
	require.NotEmpty(t, early)
	before := len(prompts)
	second := newWikiStageCheckpoint(ctx, repo, claim)
	m.respond = func(_ context.Context, purpose, prompt string, _ int) (string, error) {
		if purpose == "wiki_taxonomy_plan" {
			mu.Lock()
			prompts = append(prompts, prompt)
			mu.Unlock()
			if prompt == early {
				return "", fmt.Errorf("chunk 1 unavailable")
			}
			return "", fmt.Errorf("a sibling chunk was replanned unexpectedly")
		}
		return wikiCostFixtureResponse(purpose, 2)
	}
	_, complete = (&wikiIngestService{}).planBatchTaxonomy(ctx, m, kb, updates, "Chinese (Simplified)", second)
	require.False(t, complete, "a failed chunk leaves the pass incomplete")
	mu.Lock()
	require.Equal(t, before+1, len(prompts), "only the failed prefix chunk may reach the model")
	mu.Unlock()
}

// A malformed taxonomy reply must not be frozen into the checkpoint: the pass
// stays incomplete and a later delivery replans it, while parseable siblings
// are still reused.
func TestWikiTaxonomyUnparseableChunkIsNotCached(t *testing.T) {
	repo := &stageCheckpointFakeRepo{}
	claim := stageCheckpointClaim()
	ctx := context.Background()
	kb := &types.KnowledgeBase{ID: "kb-1"}
	updates := taxonomyParallelSlugUpdates(130)

	m := newWikiPageRetryModel()
	var mu sync.Mutex
	var prompts []string
	badFirst := true
	m.respond = func(_ context.Context, purpose, prompt string, _ int) (string, error) {
		if purpose != "wiki_taxonomy_plan" {
			return wikiCostFixtureResponse(purpose, 2)
		}
		mu.Lock()
		prompts = append(prompts, prompt)
		mu.Unlock()
		if badFirst && strings.Contains(prompt, "entity/topic-000") {
			return "this is not json", nil
		}
		return taxonomyPlanAssignments(prompt)
	}

	cp := newWikiStageCheckpoint(ctx, repo, claim)
	_, complete := (&wikiIngestService{}).planBatchTaxonomy(ctx, m, kb, updates, "Chinese (Simplified)", cp)
	require.False(t, complete, "an unparseable chunk must leave the pass incomplete")
	require.Equal(t, 2, taxonomyCheckpointRows(repo), "only the parseable siblings may be cached")

	before := len(prompts)
	badFirst = false
	next := newWikiStageCheckpoint(ctx, repo, claim)
	_, complete = (&wikiIngestService{}).planBatchTaxonomy(ctx, m, kb, updates, "Chinese (Simplified)", next)
	require.True(t, complete, "the replanned chunk completes the pass")
	require.Equal(t, before+1, len(prompts), "siblings stay reused while the bad chunk is replanned")
	require.Equal(t, 3, taxonomyCheckpointRows(repo), "the repaired chunk is now cached")
}

func TestWikiTaxonomyTopLevelCanonicalization(t *testing.T) {
	result := map[string][]string{
		"a": {"Person", "one"},
		"b": {"person", "two"},
		"c": {"人物", "three"},
	}
	got := canonicalizeTaxonomyTopLevels(result, [][]string{{"人物"}})
	require.Equal(t, []string{"Person", "one"}, got["a"])
	require.Equal(t, []string{"Person", "two"}, got["b"], "case-only variant folds onto the first planned spelling")
	require.Equal(t, []string{"人物", "three"}, got["c"])
}

func TestWikiTaxonomyAssignmentsJSONShape(t *testing.T) {
	out, err := taxonomyPlanAssignments("- slug: entity/x | title: X | type: entity | about: a")
	require.NoError(t, err)
	var parsed struct {
		Assignments []struct {
			Slug string   `json:"slug"`
			Path []string `json:"path"`
		} `json:"assignments"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &parsed))
	require.Len(t, parsed.Assignments, 1)
	require.Equal(t, "entity/x", parsed.Assignments[0].Slug)
}
