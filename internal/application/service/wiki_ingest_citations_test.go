package service

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestFormatCitedChunkPageLabel(t *testing.T) {
	require.Empty(t, formatCitedChunkPageLabel(nil))
	require.Equal(t, "〔第12页�?, formatCitedChunkPageLabel([]int{12}))
	require.Equal(t, "〔第12�?4页�?, formatCitedChunkPageLabel([]int{12, 13, 14}))
	require.Equal(t, "〔第3�?页�?, formatCitedChunkPageLabel([]int{3, 9}))
}

func TestExtractAndStripCitationMarkers(t *testing.T) {
	content := "前文[�?2页]，中段[�?9页]，尾段[�?页]�?
	allowed := map[int]bool{12: true, 3: true}
	require.Equal(t, []int{99}, invalidCitationPages(content, allowed))

	stripped, removed := stripInvalidCitationMarkers(content, allowed)
	require.Equal(t, 1, removed)
	require.Equal(t, "前文[�?2页]，中段，尾段[�?页]�?, stripped)
	require.Empty(t, invalidCitationPages(stripped, allowed))

	// No markers: nothing is stripped and no sidecar is produced.
	kept, removed := stripInvalidCitationMarkers("无标记正文�?, allowed)
	require.Equal(t, "无标记正文�?, kept)
	require.Zero(t, removed)
}

func TestAllowedCitationPages(t *testing.T) {
	allowed := allowedCitationPages(map[string]citedChunk{
		"c1": {Pages: []int{2, 5}},
		"c2": {Pages: []int{5, 9}},
	})
	require.True(t, allowed[2])
	require.True(t, allowed[5])
	require.True(t, allowed[9])
	require.False(t, allowed[12])
}

func TestBuildPageCitationsPrefersSourceRefOrder(t *testing.T) {
	evidence := map[string]citedChunk{
		"c-2": {DocID: "doc-b", Pages: []int{12}, LocatorHash: "h2"},
		"c-1": {DocID: "doc-a", Pages: []int{12}, LocatorHash: "h1"},
	}
	got := buildPageCitations("Alpha 事实。[�?2页]", evidence, []string{"doc-b", "doc-a"})
	require.Len(t, got, 1)
	entry := got[0]
	require.Equal(t, 0, entry.Index)
	require.Equal(t, "�?2�?, entry.Marker)
	require.Equal(t, 12, entry.Page)
	require.Equal(t, "doc-b", entry.DocID)
	require.Equal(t, []string{"c-2"}, entry.ChunkIDs)
	require.Equal(t, "h2", entry.LocatorHash)
	require.Len(t, entry.Candidates, 2)
	require.Equal(t, "doc-a", entry.Candidates[1].DocID)
	require.Equal(t, []string{"c-1"}, entry.Candidates[1].ChunkIDs)
}

func TestBuildPageCitationsNoMarkers(t *testing.T) {
	require.Nil(t, buildPageCitations("正文没有标记�?, map[string]citedChunk{
		"c1": {DocID: "doc-a", Pages: []int{1}},
	}, nil))
}

func TestCollectCitedChunkContentAddsPageLabels(t *testing.T) {
	evidence := map[string]citedChunk{
		"c1": {Content: "第一�?, Pages: []int{3}},
		"c2": {Content: "跨页�?, Pages: []int{7, 8, 9}},
		"c3": {Content: "无页"},
	}
	got := collectCitedChunkContent([]string{"c1", "c2", "c3", "missing"}, evidence)
	require.Contains(t, got, "〔第3页〕\n第一�?)
	require.Contains(t, got, "〔第7�?页〕\n跨页�?)
	require.Contains(t, got, "无页")
	require.Equal(t, 2, strings.Count(got, "〔第"))
}

func TestResolveCitedChunksReturnsPDFPages(t *testing.T) {
	chunk := citationChunk("chunk-pages", "正文内容")
	chunk.SourceLocators = types.SourceLocators{
		{Type: types.SourceLocatorPDF, Page: 12},
		{Type: types.SourceLocatorPDF, Page: 14},
		{Type: types.SourceLocatorText, Page: 0},
	}
	repo := &citedChunkRepo{byID: map[string][]*types.Chunk{"chunk-pages": {chunk}}}
	svc := &wikiIngestService{chunkRepo: repo}
	out := svc.resolveCitedChunks(context.Background(), 1, []SlugUpdate{
		{KnowledgeID: "kn-1", SourceChunks: []string{"chunk-pages"}},
	})
	require.Len(t, out, 1)
	got := out["chunk-pages"]
	require.Equal(t, "kn-1", got.DocID)
	require.Equal(t, []int{12, 14}, got.Pages)
	require.NotEmpty(t, got.LocatorHash)
}

func TestValidateWikiRewriteRejectsLeakedReasoning(t *testing.T) {
	err := validateWikiRewrite("Let me analyze this task carefully.\nSUMMARY: x\n# Page", map[string]string{})
	require.ErrorContains(t, err, "leaked model reasoning")
	require.NoError(t, validateWikiRewrite("SUMMARY: ok\n# Page\n正文内容�?, map[string]string{}))
}

func TestValidateSummaryLLMResultRejectsLeakedReasoning(t *testing.T) {
	err := validateSummaryLLMResult("merged summary", wikiTemplateResult{
		Content: "The task: compile the wiki page.\nSUMMARY: x\n# Page",
	})
	require.ErrorContains(t, err, "leaked model reasoning")
	require.NoError(t, validateSummaryLLMResult("merged summary", wikiTemplateResult{
		Content: "SUMMARY: ok\n# Page",
	}))
}

func TestApplyAndClearWikiCitationDegradation(t *testing.T) {
	page := &types.WikiPage{PageMetadata: types.JSON(`{"keep":"me"}`)}
	applyWikiCitationDegradation(page, 3)
	require.Contains(t, string(page.PageMetadata), `"citation_degraded":true`)
	require.Contains(t, string(page.PageMetadata), `"citation_invalid_removed":3`)
	require.Contains(t, string(page.PageMetadata), `"keep":"me"`)

	clearWikiCitationDegradation(page)
	require.Contains(t, string(page.PageMetadata), `"keep":"me"`)
	require.NotContains(t, string(page.PageMetadata), "citation_degraded")
}

func TestPageCitationEvidenceExcludesRetractedDoc(t *testing.T) {
	oldChunk := citationChunk("c-old", "旧来�?)
	oldChunk.KnowledgeID = "kn-old"
	repo := &citedChunkRepo{byID: map[string][]*types.Chunk{"c-old": {oldChunk}}}
	svc := &wikiIngestService{chunkRepo: repo}
	page := &types.WikiPage{
		ChunkRefs: types.StringArray{"c-old"},
		Content:   "旧内容[�?2页]",
	}
	got := svc.pageCitationEvidence(context.Background(), 1, page, nil, nil,
		[]SlugUpdate{{Type: "retract", KnowledgeID: "kn-old"}})
	require.Empty(t, got)
}

func TestPageCitationEvidenceSkipsLookupWithoutMarkers(t *testing.T) {
	repo := &citedChunkRepo{byID: map[string][]*types.Chunk{}}
	svc := &wikiIngestService{chunkRepo: repo}
	page := &types.WikiPage{ChunkRefs: types.StringArray{"c-old"}, Content: "旧内容（无标记）"}
	got := svc.pageCitationEvidence(context.Background(), 1, page, nil, nil, nil)
	require.Empty(t, got)
}

// citationSidecarChunks serves a single PDF-backed chunk so the reduce phase
// can resolve [第N页] markers against real locators.
type citationSidecarChunks struct {
	interfaces.ChunkRepository
}

func (r *citationSidecarChunks) ListChunksByKnowledgeIDAndTypes(
	context.Context, uint64, string, []types.ChunkType,
) ([]*types.Chunk, error) {
	return []*types.Chunk{{
		ID:          "chunk-source",
		TenantID:    7,
		KnowledgeID: "k-1",
		ChunkType:   types.ChunkTypeText,
		IsEnabled:   true,
		Content:     "Alpha 事实内容足够支撑 wiki 抽取�?,
		SourceLocators: types.SourceLocators{
			{Type: types.SourceLocatorPDF, Page: 9},
		},
	}}, nil
}

func (r *citationSidecarChunks) ListChunksByID(
	_ context.Context, tenant uint64, ids []string,
) ([]*types.Chunk, error) {
	var out []*types.Chunk
	for _, id := range ids {
		if id != "chunk-source" {
			continue
		}
		out = append(out, &types.Chunk{
			ID:          id,
			TenantID:    tenant,
			KnowledgeID: "k-1",
			ChunkType:   types.ChunkTypeText,
			IsEnabled:   true,
			Content:     "Alpha 事实内容足够支撑 wiki 抽取�?,
			SourceLocators: types.SourceLocators{
				{Type: types.SourceLocatorPDF, Page: 9},
			},
		})
	}
	return out, nil
}

func (r *citationSidecarChunks) ListChunksByParentIDs(context.Context, uint64, []string) ([]*types.Chunk, error) {
	return nil, nil
}

func runCitationSidecarReduce(t *testing.T, modifyAnswer string) types.WikiPage {
	t.Helper()
	s, db, _, m, _ := newWikiPageRetryBatch(t, nil)
	s.chunkRepo = &citationSidecarChunks{}
	m.respond = func(_ context.Context, purpose, _ string, _ int) (string, error) {
		switch purpose {
		case "wiki_candidate_slug", "wiki_knowledge_extract":
			return `{"entities":[{"name":"Alpha","slug":"entity/alpha","description":"d","details":"d"}],"concepts":[]}`, nil
		case "wiki_summary":
			return "SUMMARY: Alpha\n\nAlpha 摘要�?, nil
		case "wiki_chunk_citation":
			return `{"citations":{"entity/alpha":["c000"]},"new_slugs":[]}`, nil
		case "wiki_taxonomy_plan":
			return `{"assignments":[{"slug":"entity/alpha","path":["人物"]}]}`, nil
		case "wiki_deduplication":
			return `{"decisions":[]}`, nil
		case "wiki_page_modify":
			return modifyAnswer, nil
		default:
			return "", fmt.Errorf("unexpected purpose %s", purpose)
		}
	}
	task := seedWikiLookupTask(t, s, db, "kb-1", "k-1")
	require.NoError(t, s.ProcessWikiIngest(context.Background(), task))
	var page types.WikiPage
	require.NoError(t, db.Where("slug=?", "entity/alpha").First(&page).Error)
	return page
}

func TestWikiReduceWritesCitationSidecar(t *testing.T) {
	page := runCitationSidecarReduce(t, "SUMMARY: Alpha\n\nAlpha 事实。[�?页]")
	require.Len(t, page.Citations, 1)
	entry := page.Citations[0]
	require.Equal(t, 0, entry.Index)
	require.Equal(t, 9, entry.Page)
	require.Equal(t, "k-1", entry.DocID)
	require.Equal(t, []string{"chunk-source"}, entry.ChunkIDs)
	require.NotContains(t, string(page.PageMetadata), "citation_degraded")
}

func TestWikiReduceRepairsInvalidCitationMarker(t *testing.T) {
	var repairCalls int
	page := func() types.WikiPage {
		s, db, _, m, _ := newWikiPageRetryBatch(t, nil)
		s.chunkRepo = &citationSidecarChunks{}
		m.respond = func(_ context.Context, purpose, _ string, _ int) (string, error) {
			switch purpose {
			case "wiki_candidate_slug", "wiki_knowledge_extract":
				return `{"entities":[{"name":"Alpha","slug":"entity/alpha","description":"d","details":"d"}],"concepts":[]}`, nil
			case "wiki_summary":
				return "SUMMARY: Alpha\n\nAlpha 摘要�?, nil
			case "wiki_chunk_citation":
				return `{"citations":{"entity/alpha":["c000"]},"new_slugs":[]}`, nil
			case "wiki_taxonomy_plan":
				return `{"assignments":[{"slug":"entity/alpha","path":["人物"]}]}`, nil
			case "wiki_deduplication":
				return `{"decisions":[]}`, nil
			case "wiki_page_modify":
				return "SUMMARY: Alpha\n\nAlpha 事实。[�?页] 幻觉页。[�?7页]", nil
			case "wiki_citation_repair":
				repairCalls++
				return "Alpha 事实。[�?页] 幻觉页已移除�?, nil
			default:
				return "", fmt.Errorf("unexpected purpose %s", purpose)
			}
		}
		task := seedWikiLookupTask(t, s, db, "kb-1", "k-1")
		require.NoError(t, s.ProcessWikiIngest(context.Background(), task))
		var stored types.WikiPage
		require.NoError(t, db.Where("slug=?", "entity/alpha").First(&stored).Error)
		return stored
	}()
	require.Equal(t, 1, repairCalls, "invalid marker must trigger exactly one repair call")
	require.Len(t, page.Citations, 1)
	require.Equal(t, 9, page.Citations[0].Page)
	require.NotContains(t, page.Content, "�?7�?)
	require.NotContains(t, string(page.PageMetadata), "citation_degraded")
}

func TestWikiReduceDegradesWhenRepairKeepsInvalidMarker(t *testing.T) {
	s, db, _, m, _ := newWikiPageRetryBatch(t, nil)
	s.chunkRepo = &citationSidecarChunks{}
	m.respond = func(_ context.Context, purpose, _ string, _ int) (string, error) {
		switch purpose {
		case "wiki_candidate_slug", "wiki_knowledge_extract":
			return `{"entities":[{"name":"Alpha","slug":"entity/alpha","description":"d","details":"d"}],"concepts":[]}`, nil
		case "wiki_summary":
			return "SUMMARY: Alpha\n\nAlpha 摘要�?, nil
		case "wiki_chunk_citation":
			return `{"citations":{"entity/alpha":["c000"]},"new_slugs":[]}`, nil
		case "wiki_taxonomy_plan":
			return `{"assignments":[{"slug":"entity/alpha","path":["人物"]}]}`, nil
		case "wiki_deduplication":
			return `{"decisions":[]}`, nil
		case "wiki_page_modify":
			return "SUMMARY: Alpha\n\nAlpha 事实。[�?页] 幻觉页。[�?7页]", nil
		case "wiki_citation_repair":
			return "Alpha 事实。[�?页] 幻觉页仍然存在。[�?7页]", nil
		default:
			return "", fmt.Errorf("unexpected purpose %s", purpose)
		}
	}
	task := seedWikiLookupTask(t, s, db, "kb-1", "k-1")
	require.NoError(t, s.ProcessWikiIngest(context.Background(), task))
	var page types.WikiPage
	require.NoError(t, db.Where("slug=?", "entity/alpha").First(&page).Error)
	require.NotContains(t, page.Content, "�?7�?)
	require.Len(t, page.Citations, 1)
	require.Contains(t, string(page.PageMetadata), `"citation_degraded":true`)
	require.Contains(t, string(page.PageMetadata), `"citation_invalid_removed":1`)
}
