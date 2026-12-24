package types

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
)

// WikiPageCitationCandidate names one document/page/chunk-set that can
// support a citation marker in a wiki page body. Multiple candidates appear
// when the same page number exists in more than one source document.
type WikiPageCitationCandidate struct {
	DocID    string   `json:"doc_id"`
	Page     int      `json:"page"`
	ChunkIDs []string `json:"chunk_ids"`
}

// WikiPageCitation is one inline [第N页] marker resolved against the source
// chunks that were actually given to the page editor. Index is the marker's
// zero-based order of appearance in the page body.
type WikiPageCitation struct {
	Index       int                         `json:"index"`
	Marker      string                      `json:"marker"`
	Page        int                         `json:"page"`
	DocID       string                      `json:"doc_id"`
	ChunkIDs    []string                    `json:"chunk_ids"`
	LocatorHash string                      `json:"locator_hash,omitempty"`
	Candidates  []WikiPageCitationCandidate `json:"candidates"`
}

// WikiPageCitations is the JSON sidecar stored in wiki_pages.citations.
type WikiPageCitations []WikiPageCitation

// Value implements driver.Valuer. A nil/empty slice is stored as [] rather
// than NULL because the column is NOT NULL DEFAULT '[]'.
func (c WikiPageCitations) Value() (driver.Value, error) {
	if len(c) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal([]WikiPageCitation(c))
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// Scan implements sql.Scanner.
func (c *WikiPageCitations) Scan(value interface{}) error {
	if value == nil {
		*c = nil
		return nil
	}
	var raw []byte
	switch v := value.(type) {
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		return fmt.Errorf("WikiPageCitations: unsupported scan type %T", value)
	}
	if len(raw) == 0 || string(raw) == "null" {
		*c = nil
		return nil
	}
	var out []WikiPageCitation
	if err := json.Unmarshal(raw, &out); err != nil {
		return err
	}
	*c = out
	return nil
}

// Clone deep-copies the citation sidecar so write snapshots cannot observe or
// collide with mutations of the live page value.
func (c WikiPageCitations) Clone() WikiPageCitations {
	if c == nil {
		return nil
	}
	out := make(WikiPageCitations, len(c))
	for i, entry := range c {
		cloned := entry
		cloned.ChunkIDs = append([]string(nil), entry.ChunkIDs...)
		if entry.Candidates != nil {
			cloned.Candidates = make([]WikiPageCitationCandidate, len(entry.Candidates))
			for j, cand := range entry.Candidates {
				cloned.Candidates[j] = cand
				cloned.Candidates[j].ChunkIDs = append([]string(nil), cand.ChunkIDs...)
			}
		}
		out[i] = cloned
	}
	return out
}

// WikiPageCitationSource is the resolved link target for one inline citation
// chip: the source document, page number, supporting chunks and the locators
// the document preview uses to scroll and highlight the cited passage.
type WikiPageCitationSource struct {
	Slug     string         `json:"slug"`
	Index    int            `json:"index"`
	Page     int            `json:"page"`
	DocID    string         `json:"doc_id"`
	ChunkIDs []string       `json:"chunk_ids"`
	Locators SourceLocators `json:"locators,omitempty"`
	Quote    string         `json:"quote,omitempty"`
}

// WikiPageCitationSourceRequest selects a citation chip target on one page:
// either by sidecar index (has_index=true) or by doc_id + page.
type WikiPageCitationSourceRequest struct {
	HasIndex bool
	Index    int
	DocID    string
	Page     int
}

// WikiPageEvidenceItem is one referenced source chunk of a page, used to show
// page-level evidence for legacy pages that have no inline [第N页] markers.
type WikiPageEvidenceItem struct {
	ChunkID  string         `json:"chunk_id"`
	DocID    string         `json:"doc_id"`
	Page     int            `json:"page,omitempty"`
	Quote    string         `json:"quote,omitempty"`
	Locators SourceLocators `json:"locators,omitempty"`
}

// WikiPageEvidenceList is the page-level evidence list response.
type WikiPageEvidenceList struct {
	Slug         string                 `json:"slug"`
	HasChunkRefs bool                   `json:"has_chunk_refs"`
	Items        []WikiPageEvidenceItem `json:"items"`
	Total        int                    `json:"total"`
}
