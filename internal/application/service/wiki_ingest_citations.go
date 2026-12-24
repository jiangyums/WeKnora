package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

// citationMarkerRegex matches the inline page marker the page editor may emit
// for PDF-backed chunks, e.g. [第12页]. Chunk handles such as [c003] remain
// forbidden separately (stripWikiInlineChunkCitations).
var citationMarkerRegex = regexp.MustCompile(`\[第(\d+)页\]`)

// citedChunk is one resolved source chunk plus the provenance Reduce needs
// from it: the content (with image/OCR enrichment), the source document id,
// the PDF pages its locators point at, and a short locator fingerprint.
type citedChunk struct {
	Content     string
	DocID       string
	Pages       []int
	LocatorHash string
}

type citationMarker struct {
	Index int
	Page  int
	Start int
	End   int
}

// citedChunkPages extracts the sorted, distinct PDF page numbers from a
// chunk's source locators.
func citedChunkPages(c *types.Chunk) []int {
	if c == nil || len(c.SourceLocators) == 0 {
		return nil
	}
	seen := make(map[int]bool)
	var pages []int
	for _, loc := range c.SourceLocators {
		if loc.Type == types.SourceLocatorPDF && loc.Page > 0 && !seen[loc.Page] {
			seen[loc.Page] = true
			pages = append(pages, loc.Page)
		}
	}
	sort.Ints(pages)
	return pages
}

// citedChunkLocatorHash fingerprints a chunk's locator list so a citation can
// detect that its source mapping changed rather than silently pointing at a
// stale page.
func citedChunkLocatorHash(c *types.Chunk) string {
	if c == nil || len(c.SourceLocators) == 0 {
		return ""
	}
	raw, err := json.Marshal(c.SourceLocators)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// formatCitedChunkPageLabel renders the page range prefix injected before a
// chunk's verbatim text in the Reduce prompt. Chunks without PDF page
// locators get no label (and therefore cannot be cited with [第N页]).
func formatCitedChunkPageLabel(pages []int) string {
	if len(pages) == 0 {
		return ""
	}
	if len(pages) == 1 {
		return fmt.Sprintf("〔第%d页〕", pages[0])
	}
	contiguous := true
	for i := 1; i < len(pages); i++ {
		if pages[i] != pages[i-1]+1 {
			contiguous = false
			break
		}
	}
	if contiguous {
		return fmt.Sprintf("〔第%d–%d页〕", pages[0], pages[len(pages)-1])
	}
	parts := make([]string, len(pages))
	for i, page := range pages {
		parts[i] = strconv.Itoa(page)
	}
	return "〔第" + strings.Join(parts, "、") + "页〕"
}

// collectCitedChunkContent materializes the verbatim content of every
// referenced chunk, concatenated in the order provided. Chunks with PDF page
// locators are prefixed with their page label so the editor knows which page
// numbers it may cite. Chunk IDs that can't be resolved are dropped.
func collectCitedChunkContent(chunkIDs []string, byID map[string]citedChunk) string {
	if len(chunkIDs) == 0 || len(byID) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, id := range chunkIDs {
		chunk, ok := byID[id]
		if !ok || strings.TrimSpace(chunk.Content) == "" {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		if label := formatCitedChunkPageLabel(chunk.Pages); label != "" {
			sb.WriteString(label)
			sb.WriteString("\n")
		}
		sb.WriteString(chunk.Content)
	}
	return sb.String()
}

// allowedCitationPages returns the set of PDF pages that may legally appear
// in a [第N页] marker on this page: every page from chunks supplied as
// additions plus the pages of chunks already attached to the page.
func allowedCitationPages(evidence map[string]citedChunk) map[int]bool {
	allowed := make(map[int]bool)
	for _, chunk := range evidence {
		for _, page := range chunk.Pages {
			allowed[page] = true
		}
	}
	return allowed
}

// extractCitationMarkers returns every inline page marker in content order.
func extractCitationMarkers(content string) []citationMarker {
	matches := citationMarkerRegex.FindAllStringSubmatchIndex(content, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]citationMarker, 0, len(matches))
	for i, m := range matches {
		page, err := strconv.Atoi(content[m[2]:m[3]])
		if err != nil {
			continue
		}
		out = append(out, citationMarker{
			Index: i,
			Page:  page,
			Start: m[0],
			End:   m[1],
		})
	}
	return out
}

// invalidCitationPages lists the distinct, sorted page numbers in content
// markers that are not in the allowed set.
func invalidCitationPages(content string, allowed map[int]bool) []int {
	var invalid []int
	seen := make(map[int]bool)
	for _, marker := range extractCitationMarkers(content) {
		if allowed[marker.Page] || seen[marker.Page] {
			continue
		}
		seen[marker.Page] = true
		invalid = append(invalid, marker.Page)
	}
	sort.Ints(invalid)
	return invalid
}

// stripInvalidCitationMarkers removes every marker whose page is not allowed
// and reports how many markers were removed. Valid markers are left byte-for-
// byte intact so they line up with the sidecar.
func stripInvalidCitationMarkers(content string, allowed map[int]bool) (string, int) {
	markers := extractCitationMarkers(content)
	if len(markers) == 0 {
		return content, 0
	}
	var sb strings.Builder
	last := 0
	removed := 0
	for _, marker := range markers {
		if allowed[marker.Page] {
			continue
		}
		sb.WriteString(content[last:marker.Start])
		last = marker.End
		removed++
	}
	if removed == 0 {
		return content, 0
	}
	sb.WriteString(content[last:])
	return sb.String(), removed
}

// pageCitationEvidence merges the additions' resolved chunks with the chunks
// already recorded on the page. Existing chunk refs are only resolved when the
// stored body actually carries [第N页] markers (legacy pages never do), which
// keeps the common update path free of an extra chunk lookup. Chunks whose
// source document is being retracted are dropped unless the same chunk id is
// being re-cited by this round's additions.
func (s *wikiIngestService) pageCitationEvidence(
	ctx context.Context,
	tenantID uint64,
	page *types.WikiPage,
	additionEvidence map[string]citedChunk,
	additions, retracts []SlugUpdate,
) map[string]citedChunk {
	retractKIDs := make(map[string]bool, len(retracts))
	for _, r := range retracts {
		if r.KnowledgeID != "" {
			retractKIDs[r.KnowledgeID] = true
		}
	}
	additionChunkIDs := make(map[string]bool)
	for _, a := range additions {
		for _, id := range a.SourceChunks {
			if id != "" {
				additionChunkIDs[id] = true
			}
		}
	}
	out := make(map[string]citedChunk, len(additionEvidence)+len(page.ChunkRefs))
	for id, chunk := range additionEvidence {
		out[id] = chunk
	}
	if page == nil || len(page.ChunkRefs) == 0 {
		return out
	}
	if len(extractCitationMarkers(page.Content)) == 0 {
		// Legacy body without page markers: the sidecar is rebuilt purely
		// from this round's additions.
		return out
	}
	missing := make([]string, 0, len(page.ChunkRefs))
	for _, id := range page.ChunkRefs {
		if id == "" || additionChunkIDs[id] {
			continue
		}
		if _, ok := out[id]; ok {
			continue
		}
		missing = append(missing, id)
	}
	if len(missing) == 0 || s.chunkRepo == nil {
		return out
	}
	chunks, err := s.chunkRepo.ListChunksByID(ctx, tenantID, missing)
	if err != nil {
		logger.Warnf(ctx, "wiki ingest: resolve existing citation chunks: %v", err)
		return out
	}
	for _, c := range chunks {
		if c == nil || !c.IsEnabled {
			continue
		}
		if retractKIDs[c.KnowledgeID] {
			continue
		}
		out[c.ID] = citedChunk{
			DocID:       c.KnowledgeID,
			Pages:       citedChunkPages(c),
			LocatorHash: citedChunkLocatorHash(c),
		}
	}
	return out
}

// buildPageCitations resolves every remaining [第N页] marker against the
// chunk evidence and returns the sidecar array in marker order. docOrder is
// the page's source_refs order; candidates are sorted so the first candidate
// matches the first source document, matching the consumption contract.
func buildPageCitations(content string, evidence map[string]citedChunk, docOrder []string) types.WikiPageCitations {
	markers := extractCitationMarkers(content)
	if len(markers) == 0 || len(evidence) == 0 {
		return nil
	}
	docRank := make(map[string]int, len(docOrder))
	for i, id := range docOrder {
		if _, ok := docRank[id]; !ok {
			docRank[id] = i
		}
	}
	// Group chunks by page first so every marker resolves in O(1) and the
	// candidate ordering stays deterministic.
	chunkIDs := make([]string, 0, len(evidence))
	for id := range evidence {
		chunkIDs = append(chunkIDs, id)
	}
	sort.Strings(chunkIDs)
	allCandidates := make(map[int][]types.WikiPageCitationCandidate)
	for _, id := range chunkIDs {
		chunk := evidence[id]
		for _, page := range chunk.Pages {
			cands := allCandidates[page]
			idx := -1
			for i := range cands {
				if cands[i].DocID == chunk.DocID {
					idx = i
					break
				}
			}
			if idx < 0 {
				cands = append(cands, types.WikiPageCitationCandidate{
					DocID:    chunk.DocID,
					Page:     page,
					ChunkIDs: []string{id},
				})
			} else {
				cands[idx].ChunkIDs = append(cands[idx].ChunkIDs, id)
			}
			allCandidates[page] = cands
		}
	}
	for page, cands := range allCandidates {
		sort.SliceStable(cands, func(i, j int) bool {
			ri, rj := docRank[cands[i].DocID], docRank[cands[j].DocID]
			if ri != rj {
				return ri < rj
			}
			return cands[i].DocID < cands[j].DocID
		})
		allCandidates[page] = cands
	}

	out := make(types.WikiPageCitations, 0, len(markers))
	for i, marker := range markers {
		cands, ok := allCandidates[marker.Page]
		if !ok || len(cands) == 0 {
			continue
		}
		primary := cands[0]
		locatorHash := ""
		if len(primary.ChunkIDs) > 0 {
			locatorHash = evidence[primary.ChunkIDs[0]].LocatorHash
		}
		out = append(out, types.WikiPageCitation{
			Index:       i,
			Marker:      fmt.Sprintf("第%d页", marker.Page),
			Page:        marker.Page,
			DocID:       primary.DocID,
			ChunkIDs:    append([]string(nil), primary.ChunkIDs...),
			LocatorHash: locatorHash,
			Candidates:  cands,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// applyWikiCitationDegradation records the explicit degrade state on the
// page's metadata so a stripped-citation write is visible instead of silent.
func applyWikiCitationDegradation(page *types.WikiPage, removed int) {
	if page == nil || removed <= 0 {
		return
	}
	meta := map[string]any{}
	if len(page.PageMetadata) > 0 {
		if err := json.Unmarshal(page.PageMetadata, &meta); err != nil || meta == nil {
			meta = map[string]any{}
		}
	}
	meta["citation_degraded"] = true
	meta["citation_invalid_removed"] = removed
	if raw, err := json.Marshal(meta); err == nil {
		page.PageMetadata = types.JSON(raw)
	}
}

// clearWikiCitationDegradation removes stale degrade markers when a later
// clean write replaces the sidecar.
func clearWikiCitationDegradation(page *types.WikiPage) {
	if page == nil || len(page.PageMetadata) == 0 {
		return
	}
	meta := map[string]any{}
	if err := json.Unmarshal(page.PageMetadata, &meta); err != nil {
		return
	}
	if _, has := meta["citation_degraded"]; !has {
		if _, has = meta["citation_invalid_removed"]; !has {
			return
		}
	}
	delete(meta, "citation_degraded")
	delete(meta, "citation_invalid_removed")
	if raw, err := json.Marshal(meta); err == nil {
		page.PageMetadata = types.JSON(raw)
	}
}

// Repairs: a page with invalid markers gets one targeted correction call
// before invalid markers are stripped and the write degrades explicitly.

func formatAllowedPagesForPrompt(allowed map[int]bool) string {
	if len(allowed) == 0 {
		return "(none)"
	}
	pages := make([]int, 0, len(allowed))
	for page := range allowed {
		pages = append(pages, page)
	}
	sort.Ints(pages)
	parts := make([]string, len(pages))
	for i, page := range pages {
		parts[i] = fmt.Sprintf("第%d页", page)
	}
	return strings.Join(parts, "、")
}

func formatInvalidPagesForPrompt(invalid []int) string {
	parts := make([]string, len(invalid))
	for i, page := range invalid {
		parts[i] = fmt.Sprintf("[第%d页]", page)
	}
	return strings.Join(parts, "、")
}

// Index of a marker in the sidecar must match its order of appearance even
// after invalid markers are stripped; buildPageCitations assigns Index from
// the final content so the two stay aligned.
