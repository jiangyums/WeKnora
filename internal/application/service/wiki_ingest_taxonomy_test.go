package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/types"
)

// Directory planning must survive a delivery that only fits part of the batch:
// each planned chunk is cached, so a rerun reuses the finished chunks and pays
// only for the ones that never completed. Without this a large batch (593 items
// = 10 chunks) restarts at chunk 1 on every retry.
func TestWikiTaxonomyPlanChunksAreCheckpointed(t *testing.T) {
	const itemCount = 2*wikiTaxonomyPlanChunkSize + 10 // three chunks
	updates := make(map[string][]SlugUpdate, itemCount)
	for i := 0; i < itemCount; i++ {
		slug := fmt.Sprintf("entity/e-%03d", i)
		updates[slug] = []SlugUpdate{{
			Slug: slug, Type: types.WikiPageTypeEntity, Item: extractedItem{Name: slug},
		}}
	}

	s := &wikiIngestService{}
	kb := &types.KnowledgeBase{ID: "kb-1"}
	repo := &stageCheckpointFakeRepo{}
	claim := stageCheckpointClaim()

	m := newWikiPageRetryModel()
	var rowsBeforeCall []int // checkpoint rows already persisted when each chunk call started
	// Answer each chunk with one assignment per slug it was given, so a reused
	// chunk produces exactly the same map as a freshly planned one.
	m.respond = func(_ context.Context, purpose, prompt string, _ int) (string, error) {
		if purpose != "wiki_taxonomy_plan" {
			return "", fmt.Errorf("unexpected purpose %q", purpose)
		}
		rowsBeforeCall = append(rowsBeforeCall, len(repo.stored))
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

	// First delivery: every chunk calls the model and is cached as it completes.
	// The first chunk must already be on disk before the second one starts, so a
	// hard interruption between chunks keeps everything planned so far.
	first := newWikiStageCheckpoint(context.Background(), repo, claim)
	plan, complete := s.planBatchTaxonomy(context.Background(), m, kb, updates, "zh-CN", first)
	first.Flush()
	require.Len(t, plan, itemCount)
	require.True(t, complete, "a pass that planned every chunk is complete")
	require.Equal(t, 3, m.count("wiki_taxonomy_plan"))
	require.Equal(t, []int{0, 1, 2}, rowsBeforeCall,
		"each chunk must see the previously planned chunks already persisted")
	if _, saved := first.Stats(); saved != 3 {
		t.Fatalf("saved checkpoints = %d, want 3", saved)
	}

	// Second delivery: all chunks come from the cache, no new model calls, and
	// the plan is identical to the one the first delivery produced.
	second := newWikiStageCheckpoint(context.Background(), repo, claim)
	replan, complete := s.planBatchTaxonomy(context.Background(), m, kb, updates, "zh-CN", second)
	require.Len(t, replan, itemCount)
	require.True(t, complete)
	require.Equal(t, 3, m.count("wiki_taxonomy_plan"))
	if reused, _ := second.Stats(); reused != 3 {
		t.Fatalf("reused checkpoints = %d, want 3", reused)
	}
	require.Equal(t, plan, replan)
}

// A partial pass (a failed chunk) must report incomplete: the durable plan may
// not be marked "taxonomy done", or the chunks that were never planned would be
// skipped in every later round and their slugs would never be filed.
func TestWikiTaxonomyPlanReportsIncompleteWhenAChunkFails(t *testing.T) {
	const itemCount = wikiTaxonomyPlanChunkSize + 5 // exactly two chunks
	updates := make(map[string][]SlugUpdate, itemCount)
	for i := 0; i < itemCount; i++ {
		slug := fmt.Sprintf("entity/e-%03d", i)
		updates[slug] = []SlugUpdate{{
			Slug: slug, Type: types.WikiPageTypeEntity, Item: extractedItem{Name: slug},
		}}
	}

	m := newWikiPageRetryModel()
	m.respond = func(_ context.Context, purpose, prompt string, _ int) (string, error) {
		if purpose != "wiki_taxonomy_plan" {
			return "", fmt.Errorf("unexpected purpose %q", purpose)
		}
		// The second chunk starts at item 60; fail only that one.
		if strings.Contains(prompt, "e-060") {
			return "", errors.New("provider exploded")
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

	s := &wikiIngestService{}
	kb := &types.KnowledgeBase{ID: "kb-1"}
	plan, complete := s.planBatchTaxonomy(t.Context(), m, kb, updates, "zh-CN", nil)
	require.False(t, complete, "a failed chunk must leave the pass incomplete")
	require.Len(t, plan, wikiTaxonomyPlanChunkSize,
		"the planned chunk is still returned so its folders can be persisted")
	require.Contains(t, plan, "entity/e-000")
	require.NotContains(t, plan, "entity/e-060")
}

func TestFormatExistingTaxonomyForPrompt(t *testing.T) {
	got := formatExistingTaxonomyForPrompt([][]string{
		{"春节", "传统习俗"},
		{"春节", "文化习俗", "节日习俗"},
		{"春节习俗"},
		{"产品定位"},
	})
	want := "产品定位\n" +
		"春节\n" +
		"  传统习俗\n" +
		"  文化习俗\n" +
		"    节日习俗\n" +
		"春节习俗"
	if got != want {
		t.Fatalf("formatExistingTaxonomyForPrompt():\n%q\nwant:\n%q", got, want)
	}
}

func TestFormatExistingTaxonomyForPromptEmpty(t *testing.T) {
	if got := formatExistingTaxonomyForPrompt(nil); got != "" {
		t.Fatalf("formatExistingTaxonomyForPrompt(nil) = %q, want empty", got)
	}
}

func TestParseTaxonomyAssignments(t *testing.T) {
	raw := "```json\n{\"assignments\":[" +
		"{\"slug\":\"entity/zhang-san\",\"path\":[\"人物\"]}," +
		"{\"slug\":\"concept/spring\",\"path\":[\"节日\",\"传统节日\"]}," +
		"{\"slug\":\"  \",\"path\":[\"X\"]}," +
		"{\"slug\":\"entity/unclassified\",\"path\":[]}" +
		"]}\n```"

	got := parseTaxonomyAssignments(raw)
	if len(got) != 3 {
		t.Fatalf("parseTaxonomyAssignments() returned %d entries, want 3 (blank slug dropped): %v", len(got), got)
	}
	if strings.Join(got["entity/zhang-san"], "/") != "人物" {
		t.Fatalf("zhang-san path = %v, want [人物]", got["entity/zhang-san"])
	}
	if strings.Join(got["concept/spring"], "/") != "节日/传统节日" {
		t.Fatalf("spring path = %v, want [节日 传统节日]", got["concept/spring"])
	}
	if p, ok := got["entity/unclassified"]; !ok || len(p) != 0 {
		t.Fatalf("unclassified path = %v (ok=%v), want empty slice present", p, ok)
	}
}

func TestParseTaxonomyAssignmentsMalformed(t *testing.T) {
	if got := parseTaxonomyAssignments("not json at all"); got != nil {
		t.Fatalf("parseTaxonomyAssignments(garbage) = %v, want nil", got)
	}
}

func TestCosineSimilarity(t *testing.T) {
	if got := cosineSimilarity([]float32{1, 0}, []float32{1, 0}); got < 0.999 {
		t.Fatalf("identical vectors sim = %v, want ~1", got)
	}
	if got := cosineSimilarity([]float32{1, 0}, []float32{0, 1}); got != 0 {
		t.Fatalf("orthogonal vectors sim = %v, want 0", got)
	}
	if got := cosineSimilarity([]float32{1, 0}, nil); got != 0 {
		t.Fatalf("mismatched length sim = %v, want 0", got)
	}
	if got := cosineSimilarity([]float32{0, 0}, []float32{1, 1}); got != 0 {
		t.Fatalf("zero-norm sim = %v, want 0", got)
	}
}

func TestSelectFoldersByVectors(t *testing.T) {
	deeper := [][]string{
		{"AI", "厂商"}, // 0
		{"AI", "模型"}, // 1
		{"地理", "城市"}, // 2
	}
	folderVecs := [][]float32{
		{1, 0, 0},
		{0.9, 0.1, 0},
		{0, 0, 1},
	}
	// Item closest to folder 0 (and 1 as runner-up); far from 2.
	itemVecs := [][]float32{{1, 0, 0}}

	got := selectFoldersByVectors(deeper, folderVecs, itemVecs, 2)
	if len(got) != 2 {
		t.Fatalf("selectFoldersByVectors() returned %d folders, want 2: %v", len(got), got)
	}
	// Input order preserved: folders 0 and 1, not the orthogonal 2.
	if strings.Join(got[0], "/") != "AI/厂商" || strings.Join(got[1], "/") != "AI/模型" {
		t.Fatalf("selectFoldersByVectors() = %v, want [[AI 厂商] [AI 模型]]", got)
	}
}

func TestSelectFoldersByVectorsGuards(t *testing.T) {
	if got := selectFoldersByVectors([][]string{{"a"}}, [][]float32{{1}, {2}}, [][]float32{{1}}, 1); got != nil {
		t.Fatalf("mismatched lengths should return nil, got %v", got)
	}
	if got := selectFoldersByVectors([][]string{{"a"}}, [][]float32{{1}}, nil, 1); got != nil {
		t.Fatalf("no items should return nil, got %v", got)
	}
}

func TestCollectTaxonomyItems(t *testing.T) {
	slugUpdates := map[string][]SlugUpdate{
		"entity/b": {{Type: types.WikiPageTypeEntity, Item: extractedItem{Name: "B", Description: "about B"}}},
		"entity/a": {{Type: types.WikiPageTypeConcept, Item: extractedItem{Name: "A"}}},
		"sum/x":    {{Type: "summary"}},
		"ret/y":    {{Type: "retract"}},
	}
	items := collectTaxonomyItems(slugUpdates)
	if len(items) != 2 {
		t.Fatalf("collectTaxonomyItems() = %d items, want 2 (summary/retract skipped): %+v", len(items), items)
	}
	// Deterministic slug order so chunk boundaries are stable.
	if items[0].slug != "entity/a" || items[1].slug != "entity/b" {
		t.Fatalf("collectTaxonomyItems() order = [%s, %s], want [entity/a, entity/b]", items[0].slug, items[1].slug)
	}
	if items[1].about != "about B" {
		t.Fatalf("items[1].about = %q, want %q", items[1].about, "about B")
	}
}
