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

// A round that dies after Map (here: every page rewrite fails) must leave the
// frozen Map artifact behind, so the next delivery skips Map entirely instead of
// walking Pass 0 / citations / summaries again.
func TestWikiEarlyPlanPersistsSoTheNextDeliverySkipsMap(t *testing.T) {
	s, db, _, m, _ := newMeteredWikiBatch(t, nil)
	task := seedWikiLookupTask(t, s, db, "kb-1", "k-1")
	ctx := t.Context()

	// First delivery: Map succeeds, every page rewrite fails, so the round ends
	// incomplete with no plan written by prepare().
	m.respond = func(_ context.Context, purpose, _ string, _ int) (string, error) {
		if purpose == "wiki_page_modify" {
			return "", errors.New("editor unavailable")
		}
		return wikiCostFixtureResponse(purpose, 2)
	}
	require.NoError(t, s.ProcessWikiIngest(ctx, task))

	var plans int64
	require.NoError(t, db.Model(&types.WikiIngestPlan{}).Count(&plans).Error)
	require.EqualValues(t, 1, plans, "the Map artifact must survive a Reduce failure")
	var receipts int64
	require.NoError(t, db.Model(&types.WikiIngestPageProgress{}).Count(&receipts).Error)
	require.Positive(t, receipts, "the frozen plan must carry its page receipts")

	// Second delivery: the frozen plan lets the batch skip Map AND the planner
	// (the plan already carries its folder mapping), so neither extraction nor
	// taxonomy may reach the model again.
	extractions := m.count("wiki_candidate_slug")
	taxonomy := m.count("wiki_taxonomy_plan")
	m.respond = func(_ context.Context, purpose, _ string, _ int) (string, error) {
		return wikiCostFixtureResponse(purpose, 2)
	}
	require.NoError(t, s.ProcessWikiIngest(ctx, task))
	require.Equal(t, extractions, m.count("wiki_candidate_slug"),
		"a frozen plan must let the next delivery skip Map")
	require.Equal(t, taxonomy, m.count("wiki_taxonomy_plan"),
		"a plan that already carries its mapping must skip the planner")

	var result types.WikiIngestResult
	require.NoError(t, db.First(&result).Error)
	require.Equal(t, "completed", result.Status)
}

// A round that fails taxonomy but still freezes its Map plan must not let the
// next (Map-skipped) round stamp TaxonomyDone on an empty slug set. The planner
// has to resume from the frozen plan's updates and only mark done once it has
// actually planned every chunk.
func TestWikiTaxonomyResumesFromFrozenPlanAfterMapSkipped(t *testing.T) {
	s, db, _, m, _ := newMeteredWikiBatch(t, nil)
	task := seedWikiLookupTask(t, s, db, "kb-1", "k-1")
	ctx := t.Context()

	firstRound := true
	m.respond = func(_ context.Context, purpose, prompt string, _ int) (string, error) {
		switch purpose {
		case "wiki_taxonomy_plan":
			if firstRound {
				return "", errors.New("taxonomy unavailable")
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
		case "wiki_page_modify":
			if firstRound {
				return "", errors.New("editor unavailable")
			}
		}
		return wikiCostFixtureResponse(purpose, 2)
	}

	require.NoError(t, s.ProcessWikiIngest(ctx, task))
	var planRow types.WikiIngestPlan
	require.NoError(t, db.First(&planRow).Error)
	plan, err := decodeWikiDurablePlan(&types.WikiIngestPlanState{Plan: &planRow})
	require.NoError(t, err)
	require.False(t, plan.TaxonomyDone, "a failed planner pass must not mark the plan done")
	extractions := m.count("wiki_candidate_slug")
	taxonomyCalls := m.count("wiki_taxonomy_plan")
	require.Positive(t, taxonomyCalls)

	// Second delivery: Map is skipped, so this round has no fresh slugUpdates.
	// The planner must still receive the frozen plan's updates and complete the
	// pass instead of reporting a vacuously complete empty set.
	firstRound = false
	require.NoError(t, s.ProcessWikiIngest(ctx, task))
	require.Equal(t, extractions, m.count("wiki_candidate_slug"),
		"a frozen plan must let the next delivery skip Map")
	require.Greater(t, m.count("wiki_taxonomy_plan"), taxonomyCalls,
		"the Map-skipped round must re-run the planner with the frozen plan's updates")
	prompts := m.captured("wiki_taxonomy_plan")
	require.NotEmpty(t, prompts)
	require.Contains(t, prompts[len(prompts)-1], "entity/topic-0",
		"the resumed planner prompt must list the frozen plan's slugs")

	var result types.WikiIngestResult
	require.NoError(t, db.First(&result).Error)
	require.Equal(t, "completed", result.Status)

	var page types.WikiPage
	require.NoError(t, db.Where("slug = ?", "entity/topic-0").First(&page).Error)
	require.NotEmpty(t, page.FolderID, "the resumed taxonomy mapping must be applied to pages")
}
