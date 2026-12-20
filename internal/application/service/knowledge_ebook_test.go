package service

import (
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/sourceloc"
	"github.com/Tencent/WeKnora/internal/infrastructure/docparser"
	"github.com/Tencent/WeKnora/internal/types"
)

func TestSegmentPagesByLocator(t *testing.T) {
	markdown := "intro\n\npage1 text\n\npage2 text\n\ntail\n"
	blocks := []types.SourceBlock{
		{Start: 7, End: 17, Locator: types.SourceLocator{Type: types.SourceLocatorPDF, Page: 1}},
		{Start: 19, End: 29, Locator: types.SourceLocator{Type: types.SourceLocatorPDF, Page: 2}},
	}
	idx := sourceloc.NewIndex(markdown, blocks)
	pages := segmentPagesByLocator(markdown, idx)

	if len(pages) != 2 {
		t.Fatalf("pages = %d, want 2", len(pages))
	}
	if pages[0].PageNumber != 1 || pages[1].PageNumber != 2 {
		t.Errorf("page numbers = %d,%d, want 1,2", pages[0].PageNumber, pages[1].PageNumber)
	}
	// Leading text before the first block joins page 1; the gap between the
	// two blocks belongs to page 1 as well (碎块归前一页), and the trailing
	// text after the last block joins page 2.
	if !strings.Contains(pages[0].Markdown, "intro") || !strings.Contains(pages[0].Markdown, "page1 text") {
		t.Errorf("page 1 markdown = %q", pages[0].Markdown)
	}
	if strings.Contains(pages[0].Markdown, "page2 text") {
		t.Errorf("page 1 swallowed page 2 text: %q", pages[0].Markdown)
	}
	if !strings.Contains(pages[1].Markdown, "page2 text") || !strings.Contains(pages[1].Markdown, "tail") {
		t.Errorf("page 2 markdown = %q", pages[1].Markdown)
	}
}

func TestSegmentPagesHeadingTitle(t *testing.T) {
	markdown := "# 标题甲\n\n甲文\n\n乙文\n"
	blocks := []types.SourceBlock{
		{Start: 0, End: 9, Locator: types.SourceLocator{Type: types.SourceLocatorPDF, Page: 1}},
		{Start: 11, End: 13, Locator: types.SourceLocator{Type: types.SourceLocatorPDF, Page: 2}},
	}
	pages := segmentPagesByLocator(markdown, sourceloc.NewIndex(markdown, blocks))
	if len(pages) != 2 {
		t.Fatalf("pages = %d, want 2", len(pages))
	}
	if pages[0].Title != "标题甲" {
		t.Errorf("page 1 title = %q, want 标题甲", pages[0].Title)
	}
	if pages[1].Title != "" {
		t.Errorf("page 2 title = %q, want empty (writer falls back)", pages[1].Title)
	}
}

func TestSegmentPagesDegradesWithoutIndex(t *testing.T) {
	markdown := "全文\n"
	if pages := segmentPagesByLocator(markdown, nil); len(pages) != 1 || pages[0].PageNumber != 1 {
		t.Errorf("nil index must degrade to one page, got %+v", pages)
	}
	if pages := segmentPagesByLocator(markdown, sourceloc.NewIndex(markdown, nil)); len(pages) != 1 {
		t.Errorf("no blocks must degrade to one page, got %+v", pages)
	}
	// Blocks without page geometry (office documents) carry no page signal.
	blocks := []types.SourceBlock{
		{Start: 0, End: 4, Locator: types.SourceLocator{Type: types.SourceLocatorDocx, Block: 1}},
	}
	if pages := segmentPagesByLocator(markdown, sourceloc.NewIndex(markdown, blocks)); len(pages) != 1 {
		t.Errorf("non-pdf blocks must degrade to one page, got %+v", pages)
	}
}

func TestPagesFromPageTexts(t *testing.T) {
	// Parser-attributed pages keep every passage on its original page —
	// the faithful path that does not depend on text alignment.
	pts := []types.PageText{
		{Page: 1, Text: "# 编者按\n\n正文1" },
		{Page: 10, Text: "第十页正文" },
		{Page: 50, Text: "   " }, // blank page dropped
	}
	pages := pagesFromPageTexts(pts)
	if len(pages) != 2 {
		t.Fatalf("pages = %d, want 2 (blank dropped)", len(pages))
	}
	if pages[0].PageNumber != 1 || pages[0].Title != "编者按" {
		t.Errorf("page 1 = %+v", pages[0])
	}
	if pages[1].PageNumber != 10 {
		t.Errorf("page numbers not preserved: %+v", pages)
	}
}

func TestPagesToTextMarkers(t *testing.T) {
	pages := []docparser.EPUBPage{
		{PageNumber: 10, Markdown: "第十页正文" },
		{PageNumber: 25, Markdown: "# 标题\\n\\n第二十五页" },
	}
	got := pagesToText(pages)
	want := "【第 10 页】\\n\\n第十页正文\\n\\n【第 25 页】\\n\\n# 标题\\n\\n第二十五页\\n\\n"
	if got != want {
		t.Errorf("pagesToText = %q, want %q", got, want)
	}
	if n := strings.Count(got, "【第"); n != 2 {
		t.Errorf("marker count = %d, want 2", n)
	}
}

func TestEbookTxtFileName(t *testing.T) {
	if got := ebookTxtFileName("书.pdf"); got != "书.txt" {
		t.Errorf("ebookTxtFileName = %q, want 书.txt", got)
	}
}
