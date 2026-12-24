package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func citationTestRepo(t *testing.T, chunks ...*types.Chunk) (*wikiPageService, *citedChunkRepo, types.WikiPageCitationSourceRequest) {
	t.Helper()
	repo := &citedChunkRepo{byID: map[string][]*types.Chunk{}, byParent: map[string][]*types.Chunk{}}
	for _, c := range chunks {
		repo.byID[c.ID] = append(repo.byID[c.ID], c)
	}
	pageRepo := &citationFakePageRepo{
		pages: map[string]*types.WikiPage{
			"concept/alpha": {
				ID:              "page-1",
				TenantID:        7,
				KnowledgeBaseID: "kb-1",
				Slug:            "concept/alpha",
				SourceRefs:      types.StringArray{"kn-1|Alpha.pdf"},
				Citations: types.WikiPageCitations{
					{
						Index: 0, Marker: "第12页", Page: 12, DocID: "kn-1",
						ChunkIDs: []string{"chunk-12"}, LocatorHash: "h12",
						Candidates: []types.WikiPageCitationCandidate{
							{DocID: "kn-1", Page: 12, ChunkIDs: []string{"chunk-12"}},
							{DocID: "kn-2", Page: 12, ChunkIDs: []string{"chunk-other"}},
						},
					},
				},
			},
		},
	}
	svc := &wikiPageService{repo: pageRepo, chunkRepo: repo}
	return svc, repo, types.WikiPageCitationSourceRequest{HasIndex: true, Index: 0}
}

func TestResolveCitationSourceByIndex(t *testing.T) {
	chunk := &types.Chunk{
		ID: "chunk-12", TenantID: 7, KnowledgeID: "kn-1", ChunkType: types.ChunkTypeText, IsEnabled: true,
		SourceLocators: types.SourceLocators{
			{Type: types.SourceLocatorPDF, Page: 12, Quote: "第十二页的引文"},
			{Type: types.SourceLocatorPDF, Page: 13, Quote: "第十三页的引文"},
		},
	}
	svc, _, req := citationTestRepo(t, chunk)
	got, err := svc.ResolveCitationSource(context.Background(), "kb-1", "concept/alpha", req)
	require.NoError(t, err)
	require.Equal(t, "kn-1", got.DocID)
	require.Equal(t, 12, got.Page)
	require.Equal(t, []string{"chunk-12"}, got.ChunkIDs)
	require.Equal(t, "第十二页的引文", got.Quote)
	require.Len(t, got.Locators, 1)
	require.Equal(t, 12, got.Locators[0].Page)
}

func TestResolveCitationSourceByDocAndPage(t *testing.T) {
	chunk := &types.Chunk{
		ID: "chunk-12", TenantID: 7, KnowledgeID: "kn-1", ChunkType: types.ChunkTypeText, IsEnabled: true,
		SourceLocators: types.SourceLocators{
			{Type: types.SourceLocatorPDF, Page: 12, Quote: "第十二页的引文"},
		},
	}
	svc, _, _ := citationTestRepo(t, chunk)
	got, err := svc.ResolveCitationSource(context.Background(), "kb-1", "concept/alpha",
		types.WikiPageCitationSourceRequest{DocID: "kn-1", Page: 12})
	require.NoError(t, err)
	require.Equal(t, 0, got.Index)
	require.Equal(t, "kn-1", got.DocID)
	require.Equal(t, 12, got.Page)
}

func TestResolveCitationSourceRejectsUnknownDoc(t *testing.T) {
	svc, _, _ := citationTestRepo(t)
	_, err := svc.ResolveCitationSource(context.Background(), "kb-1", "concept/alpha",
		types.WikiPageCitationSourceRequest{DocID: "kn-evil", Page: 12})
	require.ErrorIs(t, err, ErrWikiCitationNotFound)
}

func TestResolveCitationSourceRejectsUnknownIndex(t *testing.T) {
	svc, _, _ := citationTestRepo(t)
	_, err := svc.ResolveCitationSource(context.Background(), "kb-1", "concept/alpha",
		types.WikiPageCitationSourceRequest{HasIndex: true, Index: 5})
	require.ErrorIs(t, err, ErrWikiCitationNotFound)
}

func TestResolveCitationSourceRequiresSidecar(t *testing.T) {
	svc, _, _ := citationTestRepo(t)
	page := &types.WikiPage{
		ID: "page-2", TenantID: 7, KnowledgeBaseID: "kb-1", Slug: "concept/legacy",
		SourceRefs: types.StringArray{"kn-1|Alpha.pdf"},
	}
	repo := svc.repo.(*citationFakePageRepo)
	repo.pages["concept/legacy"] = page
	_, err := svc.ResolveCitationSource(context.Background(), "kb-1", "concept/legacy",
		types.WikiPageCitationSourceRequest{HasIndex: true, Index: 0})
	require.ErrorIs(t, err, ErrWikiCitationNotFound)
}

// citationFakePageRepo is a minimal WikiPageRepository over an in-memory map.
// Unused methods stay on the embedded interface and panic if reached.
type citationFakePageRepo struct {
	interfaces.WikiPageRepository
	pages map[string]*types.WikiPage
}

func (r *citationFakePageRepo) GetBySlug(_ context.Context, kbID, slug string) (*types.WikiPage, error) {
	page, ok := r.pages[slug]
	if !ok || page.KnowledgeBaseID != kbID {
		return nil, repository.ErrWikiPageNotFound
	}
	return page, nil
}
