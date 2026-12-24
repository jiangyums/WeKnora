package service

import (
	"context"
	"errors"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
)

// ErrWikiCitationNotFound is returned when a page has no citation matching the
// requested index or doc_id+page pair.
var ErrWikiCitationNotFound = errors.New("wiki citation not found")

// reconcileCitationsWithContent keeps a citation sidecar only when it still
// lines up with the inline [第N页] markers in content. A manual edit that adds,
// removes, or reorders markers invalidates the sidecar rather than leaving
// chips pointing at the wrong passage.
func reconcileCitationsWithContent(citations types.WikiPageCitations, content string) types.WikiPageCitations {
	markers := extractCitationMarkers(content)
	if len(markers) == 0 || len(citations) == 0 || len(citations) != len(markers) {
		return nil
	}
	for i := range citations {
		if citations[i].Index != i || citations[i].Page != markers[i].Page {
			return nil
		}
	}
	return citations
}

// ResolveCitationSource maps one inline citation chip back to its source
// document, page and locator evidence. The page's own source_refs / citation
// candidates are the authorization boundary: a document outside them can never
// be resolved through this endpoint.
func (s *wikiPageService) ResolveCitationSource(
	ctx context.Context, kbID, slug string, req types.WikiPageCitationSourceRequest,
) (*types.WikiPageCitationSource, error) {
	if strings.TrimSpace(slug) == "" {
		return nil, ErrWikiCitationNotFound
	}
	page, err := s.GetPageBySlug(ctx, kbID, slug)
	if err != nil {
		return nil, err
	}
	if page == nil || len(page.Citations) == 0 {
		return nil, ErrWikiCitationNotFound
	}
	allowedDocs := make(map[string]bool)
	for _, ref := range page.SourceRefs {
		if id := types.WikiSourceKnowledgeID(ref); id != "" {
			allowedDocs[id] = true
		}
	}
	docAllowed := func(docID string) bool {
		if docID == "" {
			return false
		}
		if allowedDocs[docID] {
			return true
		}
		for _, entry := range page.Citations {
			for _, cand := range entry.Candidates {
				if cand.DocID == docID {
					return true
				}
			}
		}
		return false
	}

	var entry *types.WikiPageCitation
	if req.HasIndex {
		for i := range page.Citations {
			if page.Citations[i].Index == req.Index {
				entry = &page.Citations[i]
				break
			}
		}
	} else if req.DocID != "" && req.Page > 0 {
		for i := range page.Citations {
			c := &page.Citations[i]
			if c.Page != req.Page {
				continue
			}
			if c.DocID == req.DocID || candidateDocMatches(c, req.DocID) {
				entry = c
				break
			}
		}
	}
	if entry == nil {
		return nil, ErrWikiCitationNotFound
	}

	chosen := &types.WikiPageCitationCandidate{
		DocID:    entry.DocID,
		Page:     entry.Page,
		ChunkIDs: entry.ChunkIDs,
	}
	if req.DocID != "" {
		for i := range entry.Candidates {
			if entry.Candidates[i].DocID == req.DocID {
				chosen = &entry.Candidates[i]
				break
			}
		}
	} else if len(entry.Candidates) > 0 {
		chosen = &entry.Candidates[0]
	}
	if !docAllowed(chosen.DocID) {
		return nil, ErrWikiCitationNotFound
	}

	out := &types.WikiPageCitationSource{
		Slug:     page.Slug,
		Index:    entry.Index,
		Page:     entry.Page,
		DocID:    chosen.DocID,
		ChunkIDs: append([]string(nil), chosen.ChunkIDs...),
	}
	if s.chunkRepo == nil || len(chosen.ChunkIDs) == 0 {
		return out, nil
	}
	chunks, err := s.chunkRepo.ListChunksByID(ctx, page.TenantID, chosen.ChunkIDs)
	if err != nil {
		return nil, err
	}
	wantPage := chosen.Page
	if wantPage <= 0 {
		wantPage = entry.Page
	}
	var pageLocators types.SourceLocators
	var otherLocators types.SourceLocators
	for _, chunk := range chunks {
		if chunk == nil || chunk.KnowledgeID != chosen.DocID {
			continue
		}
		for _, loc := range chunk.SourceLocators {
			if loc.Type == types.SourceLocatorPDF && loc.Page == wantPage && wantPage > 0 {
				pageLocators = append(pageLocators, loc)
			} else {
				otherLocators = append(otherLocators, loc)
			}
		}
	}
	out.Locators = pageLocators
	if len(out.Locators) == 0 {
		out.Locators = otherLocators
	}
	for _, loc := range out.Locators {
		if q := strings.TrimSpace(loc.Quote); q != "" {
			out.Quote = q
			break
		}
	}
	return out, nil
}

func candidateDocMatches(entry *types.WikiPageCitation, docID string) bool {
	if entry == nil {
		return false
	}
	for _, cand := range entry.Candidates {
		if cand.DocID == docID {
			return true
		}
	}
	return false
}
