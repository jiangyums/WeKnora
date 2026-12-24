package service

import (
	"context"
	"sort"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
)

const wikiEvidenceLocatorCap = 4

// ListPageEvidence returns the referenced source chunks of a page (built from
// its chunk_refs) so legacy pages without inline [第N页] markers still expose a
// clickable page-level evidence list. Pages without chunk_refs return an empty
// list (their document-level source_refs remain the only provenance).
func (s *wikiPageService) ListPageEvidence(
	ctx context.Context, kbID, slug string,
) (*types.WikiPageEvidenceList, error) {
	page, err := s.GetPageBySlug(ctx, kbID, slug)
	if err != nil {
		return nil, err
	}
	out := &types.WikiPageEvidenceList{
		Slug:         page.Slug,
		HasChunkRefs: len(page.ChunkRefs) > 0,
		Items:        []types.WikiPageEvidenceItem{},
	}
	if len(page.ChunkRefs) == 0 || s.chunkRepo == nil {
		return out, nil
	}
	chunks, err := s.chunkRepo.ListChunksByID(ctx, page.TenantID, page.ChunkRefs)
	if err != nil {
		return nil, err
	}
	docRank := make(map[string]int)
	for _, ref := range page.SourceRefs {
		if id := types.WikiSourceKnowledgeID(ref); id != "" {
			if _, ok := docRank[id]; !ok {
				docRank[id] = len(docRank)
			}
		}
	}
	rankOf := func(docID string) int {
		if r, ok := docRank[docID]; ok {
			return r
		}
		return len(docRank) + 1
	}
	chunkOrder := make(map[string]int, len(page.ChunkRefs))
	for i, id := range page.ChunkRefs {
		if _, ok := chunkOrder[id]; !ok {
			chunkOrder[id] = i
		}
	}
	seen := make(map[string]bool, len(chunks))
	for _, chunk := range chunks {
		if chunk == nil || chunk.ID == "" || seen[chunk.ID] {
			continue
		}
		seen[chunk.ID] = true
		item := wikiEvidenceItemFromChunk(chunk)
		out.Items = append(out.Items, item)
	}
	sort.SliceStable(out.Items, func(i, j int) bool {
		ri, rj := rankOf(out.Items[i].DocID), rankOf(out.Items[j].DocID)
		if ri != rj {
			return ri < rj
		}
		if out.Items[i].Page != out.Items[j].Page {
			return out.Items[i].Page < out.Items[j].Page
		}
		return chunkOrder[out.Items[i].ChunkID] < chunkOrder[out.Items[j].ChunkID]
	})
	out.Total = len(out.Items)
	return out, nil
}

func wikiEvidenceItemFromChunk(chunk *types.Chunk) types.WikiPageEvidenceItem {
	item := types.WikiPageEvidenceItem{
		ChunkID: chunk.ID,
		DocID:   chunk.KnowledgeID,
	}
	page := 0
	for _, loc := range chunk.SourceLocators {
		if loc.Type == types.SourceLocatorPDF && loc.Page > 0 {
			page = loc.Page
			break
		}
	}
	item.Page = page
	var locs types.SourceLocators
	for _, loc := range chunk.SourceLocators {
		if len(locs) >= wikiEvidenceLocatorCap {
			break
		}
		if page > 0 && loc.Type == types.SourceLocatorPDF && loc.Page != page {
			continue
		}
		locs = append(locs, loc)
		if item.Quote == "" {
			if q := strings.TrimSpace(loc.Quote); q != "" {
				item.Quote = previewWikiEvidenceQuote(q)
			}
		}
	}
	if len(locs) == 0 {
		for _, loc := range chunk.SourceLocators {
			if len(locs) >= wikiEvidenceLocatorCap {
				break
			}
			locs = append(locs, loc)
		}
	}
	if item.Quote == "" {
		item.Quote = previewWikiEvidenceQuote(chunk.Content)
	}
	item.Locators = locs
	return item
}

func previewWikiEvidenceQuote(raw string) string {
	text := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	runes := []rune(text)
	const maxRunes = 180
	if len(runes) <= maxRunes {
		return text
	}
	return string(runes[:maxRunes]) + "…"
}
