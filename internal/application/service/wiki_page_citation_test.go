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

func TestListPageEvidenceOrdersBySourceRefThenPage(t *testing.T) {
	chunkB5 := &types.Chunk{
		ID: "c-b5", TenantID: 7, KnowledgeID: "doc-b", IsEnabled: true, Content: "B 第 5 页正文",
		SourceLocators: types.SourceLocators{{Type: types.SourceLocatorPDF, Page: 5, Quote: "第5页引文"}},
	}
	chunkB2 := &types.Chunk{
		ID: "c-b2", TenantID: 7, KnowledgeID: "doc-b", IsEnabled: true, Content: "B 第 2 页正文",
		SourceLocators: types.SourceLocators{{Type: types.SourceLocatorPDF, Page: 2, Quote: "第2页引文"}},
	}
	chunkA9 := &types.Chunk{
		ID: "c-a9", TenantID: 7, KnowledgeID: "doc-a", IsEnabled: true, Content: "A 第 9 页正文",
		SourceLocators: types.SourceLocators{{Type: types.SourceLocatorPDF, Page: 9, Quote: "第9页引文"}},
	}
	chunkPlain := &types.Chunk{ID: "c-plain", TenantID: 7, KnowledgeID: "doc-c", IsEnabled: true, Content: "无定位正文"}
	repo := &citedChunkRepo{
		byID: map[string][]*types.Chunk{
			"c-b5":    {chunkB5},
			"c-b2":    {chunkB2},
			"c-a9":    {chunkA9},
			"c-plain": {chunkPlain},
		},
	}
	pageRepo := &citationFakePageRepo{pages: map[string]*types.WikiPage{
		"concept/ev": {
			ID: "page-ev", TenantID: 7, KnowledgeBaseID: "kb-1", Slug: "concept/ev",
			SourceRefs: types.StringArray{"doc-b|B.pdf", "doc-a|A.pdf"},
			ChunkRefs:  types.StringArray{"c-a9", "c-b5", "c-b2", "c-plain"},
		},
	}}
	svc := &wikiPageService{repo: pageRepo, chunkRepo: repo}
	got, err := svc.ListPageEvidence(context.Background(), "kb-1", "concept/ev")
	require.NoError(t, err)
	require.True(t, got.HasChunkRefs)
	require.Equal(t, 4, got.Total)
	require.Len(t, got.Items, 4)
	// doc-b comes first (source_refs order), then page 2 before page 5, then doc-a.
	require.Equal(t, "c-b2", got.Items[0].ChunkID)
	require.Equal(t, 2, got.Items[0].Page)
	require.Equal(t, "第2页引文", got.Items[0].Quote)
	require.Equal(t, "c-b5", got.Items[1].ChunkID)
	require.Equal(t, 5, got.Items[1].Page)
	require.Equal(t, "c-a9", got.Items[2].ChunkID)
	require.Equal(t, "c-plain", got.Items[3].ChunkID)
	require.Zero(t, got.Items[3].Page)
	require.Equal(t, "无定位正文", got.Items[3].Quote)
}

func TestListPageEvidenceEmptyWithoutChunkRefs(t *testing.T) {
	pageRepo := &citationFakePageRepo{pages: map[string]*types.WikiPage{
		"concept/legacy": {
			ID: "page-legacy", TenantID: 7, KnowledgeBaseID: "kb-1", Slug: "concept/legacy",
			SourceRefs: types.StringArray{"doc-a|A.pdf"},
		},
	}}
	svc := &wikiPageService{repo: pageRepo, chunkRepo: &citedChunkRepo{}}
	got, err := svc.ListPageEvidence(context.Background(), "kb-1", "concept/legacy")
	require.NoError(t, err)
	require.False(t, got.HasChunkRefs)
	require.Empty(t, got.Items)
	require.Zero(t, got.Total)
}

func TestListPageEvidenceMissingPage(t *testing.T) {
	svc := &wikiPageService{repo: &citationFakePageRepo{pages: map[string]*types.WikiPage{}}, chunkRepo: &citedChunkRepo{}}
	_, err := svc.ListPageEvidence(context.Background(), "kb-1", "concept/nope")
	require.ErrorIs(t, err, repository.ErrWikiPageNotFound)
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
