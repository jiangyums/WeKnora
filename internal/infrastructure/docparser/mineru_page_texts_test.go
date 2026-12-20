package docparser

import (
	"encoding/json"
	"testing"
)

func TestMinerUPageTextsGroupsByPage(t *testing.T) {
	// Legacy content_list layout: blocks carry page_idx (0-based).
	doc := []minerUContentItem{
		{Type: "text", Text: "第一页文字", PageIdx: intPtr(0)},
		{Type: "text", Text: "第二页文字", PageIdx: intPtr(1)},
		{Type: "text", Text: "同页续文", PageIdx: intPtr(1)},
		{Type: "text", Text: "无页码的块", PageIdx: nil},
	}
	raw, err := json.Marshal(struct {
		Results map[string]struct {
			ContentList []minerUContentItem `json:"content_list"`
		} `json:"results"`
	}{Results: map[string]struct {
		ContentList []minerUContentItem `json:"content_list"`
	}{"document": {ContentList: doc}}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// minerUPageTexts expects the raw content_list array, not the envelope.
	inner, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal inner: %v", err)
	}
	got := minerUPageTexts(inner, "pdf")
	if len(got) != 2 {
		t.Fatalf("pages = %d, want 2 (page-less block skipped)", len(got))
	}
	if got[0].Page != 1 || got[0].Text != "第一页文字" {
		t.Errorf("page 1 = %+v", got[0])
	}
	if got[1].Page != 2 || got[1].Text != "第二页文字\n\n同页续文" {
		t.Errorf("page 2 = %q, want blocks joined", got[1].Text)
	}
}

func TestMinerUPageTextsRejectsNonPdf(t *testing.T) {
	if got := minerUPageTexts([]byte("[]"), "docx"); got != nil {
		t.Errorf("non-pdf must yield no page texts, got %+v", got)
	}
}

func intPtr(i int) *int { return &i }
