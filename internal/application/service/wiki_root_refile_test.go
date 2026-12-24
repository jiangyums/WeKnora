package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

type refileFakeRepo struct {
	interfaces.WikiPageRepository
	pages     []*types.WikiPage
	lastAfter string
	lastLimit int
}

func (f *refileFakeRepo) ListRootPagesForRefile(
	_ context.Context, _ string, afterSlug string, limit int,
) ([]*types.WikiPage, error) {
	f.lastAfter = afterSlug
	f.lastLimit = limit
	out := make([]*types.WikiPage, 0, limit)
	for _, p := range f.pages {
		if afterSlug != "" && p.Slug <= afterSlug {
			continue
		}
		out = append(out, p)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

type refileFakeKBService struct {
	interfaces.KnowledgeBaseService
	kb *types.KnowledgeBase
}

func (f refileFakeKBService) GetKnowledgeBaseByID(context.Context, string) (*types.KnowledgeBase, error) {
	return f.kb, nil
}

type refileFakeWikiService struct {
	interfaces.WikiPageService
	mu            sync.Mutex
	resolvedPaths []string
	moved         map[string]string
}

func (f *refileFakeWikiService) ListDistinctCategoryPaths(context.Context, string, int) ([][]string, error) {
	return nil, nil
}

func (f *refileFakeWikiService) FindOrCreateFolderPath(
	_ context.Context, _ string, _ uint64, path []string,
) (string, []string, error) {
	clean := types.CleanWikiCategoryPath(path)
	key := strings.Join(clean, "/")
	f.mu.Lock()
	f.resolvedPaths = append(f.resolvedPaths, key)
	f.mu.Unlock()
	return "folder-" + key, clean, nil
}

func (f *refileFakeWikiService) MovePage(
	_ context.Context, _ string, slug, folderID string,
) (*types.WikiPage, error) {
	f.mu.Lock()
	f.moved[slug] = folderID
	f.mu.Unlock()
	return &types.WikiPage{Slug: slug, FolderID: folderID}, nil
}

func taxonomyCoverageAnswer(prompt string, emptySlugs ...string) string {
	empty := make(map[string]bool, len(emptySlugs))
	for _, slug := range emptySlugs {
		empty[slug] = true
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
		if empty[slug] {
			fmt.Fprintf(&sb, `{"slug":%q,"path":[]}`, slug)
		} else {
			fmt.Fprintf(&sb, `{"slug":%q,"path":["人物"]}`, slug)
		}
	}
	sb.WriteString("]}")
	return sb.String()
}

func newRefilerFixture(pages []*types.WikiPage, model *wikiPageRetryModel) (
	*WikiRootRefiler, *refileFakeWikiService, *refileFakeRepo,
) {
	wikiSvc := &refileFakeWikiService{moved: map[string]string{}}
	repo := &refileFakeRepo{pages: pages}
	refiler := NewWikiRootRefiler(
		wikiSvc,
		refileFakeKBService{kb: &types.KnowledgeBase{ID: "kb-1", TenantID: 7, SummaryModelID: "m"}},
		wikiPageRetryModelService{model: model},
		repo,
	)
	return refiler, wikiSvc, repo
}

func TestWikiRootRefilerAppliesPlannedAndUnfiledFolders(t *testing.T) {
	pages := []*types.WikiPage{
		{Slug: "entity/a", Title: "A", PageType: types.WikiPageTypeEntity, LastEditSource: types.WikiEditSourcePipeline},
		{Slug: "entity/b", Title: "B", PageType: types.WikiPageTypeConcept, LastEditSource: ""},
	}
	m := newWikiPageRetryModel()
	m.respond = func(_ context.Context, purpose, prompt string, _ int) (string, error) {
		if purpose != "wiki_taxonomy_plan" {
			return "", fmt.Errorf("unexpected purpose %q", purpose)
		}
		return taxonomyCoverageAnswer(prompt, "entity/b"), nil
	}
	refiler, wikiSvc, repo := newRefilerFixture(pages, m)

	res, err := refiler.RefileRootPages(context.Background(), 7, "kb-1", WikiRootRefileRequest{})
	require.NoError(t, err)
	require.True(t, res.Complete)
	require.Equal(t, 2, res.Processed)
	require.Equal(t, 2, res.Planned)
	require.Equal(t, 1, res.Unfiled)
	require.Equal(t, 2, res.Applied)
	require.Zero(t, res.Failed)
	require.Equal(t, "entity/b", res.NextCursor)
	require.Equal(t, refileRootMaxLimit, repo.lastLimit)
	require.Equal(t, "folder-人物", wikiSvc.moved["entity/a"])
	require.Equal(t, "folder-待分类", wikiSvc.moved["entity/b"])
}

func TestWikiRootRefilerDryRunSkipsUserEditedPages(t *testing.T) {
	pages := []*types.WikiPage{
		{Slug: "entity/a", Title: "A", PageType: types.WikiPageTypeEntity, LastEditSource: types.WikiEditSourceUser},
		{Slug: "entity/b", Title: "B", PageType: types.WikiPageTypeEntity, LastEditSource: types.WikiEditSourcePipeline},
	}
	m := newWikiPageRetryModel()
	m.respond = func(_ context.Context, purpose, prompt string, _ int) (string, error) {
		if purpose != "wiki_taxonomy_plan" {
			return "", fmt.Errorf("unexpected purpose %q", purpose)
		}
		return taxonomyCoverageAnswer(prompt), nil
	}
	refiler, wikiSvc, _ := newRefilerFixture(pages, m)

	res, err := refiler.RefileRootPages(context.Background(), 7, "kb-1", WikiRootRefileRequest{DryRun: true})
	require.NoError(t, err)
	require.True(t, res.DryRun)
	require.True(t, res.Complete)
	require.Equal(t, 2, res.Processed)
	require.Equal(t, 1, res.Skipped)
	require.Equal(t, 1, res.Planned)
	require.Zero(t, res.Applied)
	require.Equal(t, "entity/b", res.NextCursor)
	require.Empty(t, wikiSvc.resolvedPaths, "dry run must not create folders")
	require.Empty(t, wikiSvc.moved, "dry run must not move pages")
}

func TestWikiRootRefilerIncompletePlanKeepsCursorAndMovesNothing(t *testing.T) {
	pages := []*types.WikiPage{
		{Slug: "entity/a", Title: "A", PageType: types.WikiPageTypeEntity},
		{Slug: "entity/b", Title: "B", PageType: types.WikiPageTypeEntity},
	}
	m := newWikiPageRetryModel()
	m.respond = func(_ context.Context, purpose, _ string, _ int) (string, error) {
		if purpose != "wiki_taxonomy_plan" {
			return "", fmt.Errorf("unexpected purpose %q", purpose)
		}
		return `{"assignments":[{"slug":"entity/a","path":["人物"]}]}`, nil
	}
	refiler, wikiSvc, _ := newRefilerFixture(pages, m)

	res, err := refiler.RefileRootPages(context.Background(), 7, "kb-1", WikiRootRefileRequest{Cursor: "entity/0"})
	require.NoError(t, err)
	require.False(t, res.Complete)
	require.Equal(t, "entity/0", res.NextCursor, "an incomplete plan must not advance the cursor")
	require.Equal(t, 1, res.Planned)
	require.Equal(t, 1, res.Applied, "planned pages still make progress")
	require.Equal(t, map[string]string{"entity/a": "folder-人物"}, wikiSvc.moved,
		"only the covered slug is moved; the uncovered one stays at root")
	require.Equal(t, 2, m.count("wiki_taxonomy_plan"), "one initial call + one coverage retry")
}
