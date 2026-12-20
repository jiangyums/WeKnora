package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/infrastructure/docparser"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/sourceloc"
	"github.com/Tencent/WeKnora/internal/types"
	werrors "github.com/Tencent/WeKnora/internal/errors"
)

// Metadata keys recorded on the knowledge row for the text-only EPUB
// artifact and its page attribution. All ebook state lives here — no
// schema change is needed.
const (
	ebookMetaFilePath     = "ebook_file_path"
	ebookMetaGeneratedAt = "ebook_generated_at"
	ebookMetaPageCount   = "ebook_page_count"
	ebookMetaPageBased   = "ebook_page_based"
	ebookMetaError       = "ebook_error"
	pageTextsMetaPath    = "page_texts_path"
	ebookMetaTxtPath     = "ebook_txt_path"
)

// segmentPagesByLocator splits final Markdown into per-page segments using
// the page locators the parser recorded (MinerU content_list page_idx, aligned
// to Markdown ranges by sourceloc). Text that falls between two locators —
// or before the first one — belongs to the page before it, per the artifact
// contract: an unmatched fragment is closer to its neighbours than to nothing.
//
// A nil index (parser gave no page geometry, e.g. office files) degrades to
// a single page: the book is still produced, just without page structure.
func segmentPagesByLocator(markdown string, idx *sourceloc.Index) []docparser.EPUBPage {
	if strings.TrimSpace(markdown) == "" {
		return []docparser.EPUBPage{{PageNumber: 1}}
	}
	blocks := idx.Blocks()
	if len(blocks) == 0 {
		return []docparser.EPUBPage{{PageNumber: 1, Markdown: markdown}}
	}
	runes := []rune(markdown)
	texts := make(map[int]*strings.Builder)
	current := 1
	cursor := 0
	for _, b := range blocks {
		if b.Locator.Type != types.SourceLocatorPDF || b.Locator.Page <= 0 {
			continue
		}
		if b.Start > cursor && b.Start <= len(runes) {
			appendPageText(texts, current, string(runes[cursor:b.Start]))
		}
		current = b.Locator.Page
		if b.End > b.Start && b.End <= len(runes) {
			appendPageText(texts, current, string(runes[b.Start:b.End]))
		}
		if b.End > cursor {
			cursor = b.End
		}
	}
	if cursor < len(runes) {
		appendPageText(texts, current, string(runes[cursor:]))
	}
	if len(texts) == 0 {
		// No block carried page geometry (office documents, or a parser
		// that reported no locators): one page holding the whole text.
		return []docparser.EPUBPage{{PageNumber: 1, Markdown: markdown}}
	}
	pages := make([]docparser.EPUBPage, 0, len(texts))
	for n, sb := range texts {
		pages = append(pages, docparser.EPUBPage{PageNumber: n, Markdown: sb.String()})
	}
	sortPages(pages)
	for i := range pages {
		pages[i].Title = firstHeading(pages[i].Markdown)
	}
	return pages
}

// pagesFromPageTexts builds EPUB pages straight from parser-attributed page
// text (MinerU content_list page_idx grouping). This is the faithful path:
// every passage stays on the page MinerU's layout analysis assigned it to,
// with no text alignment that could cascade-skip a whole run of pages.
func pagesFromPageTexts(pageTexts []types.PageText) []docparser.EPUBPage {
	pages := make([]docparser.EPUBPage, 0, len(pageTexts))
	for _, pt := range pageTexts {
		if strings.TrimSpace(pt.Text) == "" {
			continue
		}
		pages = append(pages, docparser.EPUBPage{
			PageNumber: pt.Page,
			Markdown:   pt.Text,
			Title:      firstHeading(pt.Text),
		})
	}
	return pages
}

func appendPageText(texts map[int]*strings.Builder, page int, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	sb := texts[page]
	if sb == nil {
		sb = &strings.Builder{}
		texts[page] = sb
	}
	sb.WriteString(text)
}

func sortPages(pages []docparser.EPUBPage) {
	for i := 1; i < len(pages); i++ {
		for j := i; j > 0 && pages[j].PageNumber < pages[j-1].PageNumber; j-- {
			pages[j], pages[j-1] = pages[j-1], pages[j]
		}
	}
}

// firstHeading returns the page's first Markdown heading text (without the
// hashes), used as the EPUB section title. Empty when the page starts with
// body text — the writer then falls back to "原文第 N 页".
func firstHeading(markdown string) string {
	for _, line := range strings.Split(markdown, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !strings.HasPrefix(trimmed, "#") {
			continue
		}
		if i := strings.Index(trimmed, " "); i > 0 {
			return strings.TrimSpace(trimmed[i:])
		}
	}
	return ""
}

// generateEbookArtifact is the ingestion-pipeline side of the text-only EPUB
// branch. It runs after source indexing is ready, only for external engines
// (MinerU) on knowledge bases that opted in, and is strictly best-effort:
// every failure is recorded in metadata and logged, never propagated — the
// artifact must never block indexing.
func (s *knowledgeService) generateEbookArtifact(
	ctx context.Context,
	kb *types.KnowledgeBase,
	knowledge *types.Knowledge,
	convertResult *types.ReadResult,
	sourceIndex *sourceloc.Index,
	eff types.EffectiveProcessConfig,
) {
	tenantID, _ := types.TenantIDFromContext(ctx)

	fileType := knowledge.FileType
	engine := eff.ChunkingConfig.ResolveParserEngine(fileType)
	if engine != docparser.MinerUEngineName && engine != docparser.MinerUCloudEngineName {
		return
	}
	rule := eff.ChunkingConfig.ResolveParserEngineRule(fileType)
	if rule == nil || rule.GenerateEbook == nil || !*rule.GenerateEbook {
		return
	}
	if convertResult == nil || strings.TrimSpace(convertResult.MarkdownContent) == "" {
		return
	}

	// Parser-attributed pages win over re-derived alignment: grouping by the
	// parser's own page_idx keeps every passage on its original page even
	// when text alignment would cascade-skip a whole run of pages.
	var pages []docparser.EPUBPage
	if len(convertResult.PageTexts) > 0 {
		pages = pagesFromPageTexts(convertResult.PageTexts)
		s.persistPageTexts(ctx, tenantID, kb, knowledge, convertResult.PageTexts)
	} else {
		pages = segmentPagesByLocator(convertResult.MarkdownContent, sourceIndex)
	}
	if len(pages) == 0 {
		return
	}

	epub, err := docparser.BuildEPUB(knowledge.Title, knowledge.ID, pages)
	if err != nil {
		logger.Warnf(ctx, "[ebook] build failed knowledge=%s: %v", knowledge.ID, err)
		s.recordEbookError(ctx, tenantID, knowledge, err)
		return
	}

	fileSvc := s.resolveFileService(ctx, kb)
	// temp=false: the artifact is a permanent downloadable product, not
	// scratch space a cleanup pass may collect.
	savedPath, err := fileSvc.SaveBytes(ctx, epub, tenantID, ebookFileName(knowledge.FileName), false)
	if err != nil {
		logger.Warnf(ctx, "[ebook] save failed knowledge=%s: %v", knowledge.ID, err)
		s.recordEbookError(ctx, tenantID, knowledge, err)
		return
	}

	// TXT twin: same parser-attributed pages in plain text with page markers,
	// so cross-book exact-phrase search needs no extra tooling. Best-effort:
	// the EPUB stays the primary artifact when the TXT write fails.
	txtPath := ""
	if txt := pagesToText(pages); txt != "" {
		if saved, e := fileSvc.SaveBytes(ctx, []byte(txt), tenantID,
			ebookTxtFileName(knowledge.FileName), false); e == nil {
			txtPath = saved
		} else {
			logger.Warnf(ctx, "[ebook] save txt failed knowledge=%s: %v", knowledge.ID, e)
		}
	}

	meta, err := knowledge.Metadata.Map()
	if err != nil || meta == nil {
		meta = map[string]interface{}{}
	}
	meta[ebookMetaFilePath] = savedPath
	if txtPath != "" {
		meta[ebookMetaTxtPath] = txtPath
	}
	meta[ebookMetaGeneratedAt] = time.Now().UTC().Format(time.RFC3339)
	meta[ebookMetaPageCount] = len(pages)
	meta[ebookMetaPageBased] = true
	delete(meta, ebookMetaError)
	s.persistEbookMetadata(ctx, tenantID, knowledge, meta)

	logger.Infof(ctx, "[ebook] generated knowledge=%s pages=%d path=%s",
		knowledge.ID, len(pages), savedPath)
}

// persistPageTexts stores the parser-attributed page texts as a JSON file so
// the artifact can be rebuilt later without re-parsing: the page attribution
// MinerU produced once would otherwise be consumed and lost. Best-effort —
// a failed persistence only degrades later rebuilds, never the book itself.
func (s *knowledgeService) persistPageTexts(
	ctx context.Context,
	tenantID uint64,
	kb *types.KnowledgeBase,
	knowledge *types.Knowledge,
	pageTexts []types.PageText,
) {
	payload, err := json.Marshal(struct {
		Pages []types.PageText `json:"pages"`
	}{Pages: pageTexts})
	if err != nil {
		logger.Warnf(ctx, "[ebook] marshal page texts failed knowledge=%s: %v", knowledge.ID, err)
		return
	}
	fileSvc := s.resolveFileService(ctx, kb)
	savedPath, err := fileSvc.SaveBytes(ctx, payload, tenantID,
		strings.TrimSuffix(ebookFileName(knowledge.FileName), ".epub")+".pages.json", false)
	if err != nil {
		logger.Warnf(ctx, "[ebook] persist page texts failed knowledge=%s: %v", knowledge.ID, err)
		return
	}
	meta, err := knowledge.Metadata.Map()
	if err != nil || meta == nil {
		meta = map[string]interface{}{}
	}
	meta[pageTextsMetaPath] = savedPath
	s.persistEbookMetadata(ctx, tenantID, knowledge, meta)
}

// persistEbookMetadata writes the ebook metadata keys onto the knowledge row.
// It updates the metadata column only: progress writers (SaveParseProgress)
// never touch metadata, and a full-row save could revert concurrent progress,
// so the artifact pointer must ride a column-scoped write. Failures are
// logged: the artifact is already stored, so a lost metadata write only
// degrades discoverability, not the artifact itself.
func (s *knowledgeService) persistEbookMetadata(
	ctx context.Context,
	tenantID uint64,
	knowledge *types.Knowledge,
	meta map[string]interface{},
) {
	payload, err := json.Marshal(meta)
	if err != nil {
		logger.Warnf(ctx, "[ebook] marshal metadata failed knowledge=%s: %v", knowledge.ID, err)
		return
	}
	if err := s.repo.UpdateKnowledgeMetadata(ctx, tenantID, knowledge.ID, types.JSON(payload)); err != nil {
		logger.Warnf(ctx, "[ebook] persist metadata failed knowledge=%s: %v", knowledge.ID, err)
	}
}

// recordEbookError stores why no artifact exists. Any previously stored
// path is dropped so download 404s instead of serving a stale book.
func (s *knowledgeService) recordEbookError(
	ctx context.Context,
	tenantID uint64,
	knowledge *types.Knowledge,
	cause error,
) {
	meta, err := knowledge.Metadata.Map()
	if err != nil || meta == nil {
		meta = map[string]interface{}{}
	}
	meta[ebookMetaError] = cause.Error()
	delete(meta, ebookMetaFilePath)
	delete(meta, ebookMetaGeneratedAt)
	delete(meta, ebookMetaPageCount)
	delete(meta, ebookMetaPageBased)
	delete(meta, pageTextsMetaPath)
	delete(meta, ebookMetaTxtPath)
	s.persistEbookMetadata(ctx, tenantID, knowledge, meta)
}

// knowledgeEbookPath returns the stored EPUB artifact path, if this knowledge
// has one. Shared by the download service and the delete cleanup.
func knowledgeEbookPath(knowledge *types.Knowledge) (string, bool) {
	if knowledge == nil {
		return "", false
	}
	meta, err := knowledge.Metadata.Map()
	if err != nil || meta == nil {
		return "", false
	}
	scoped, ok := meta[ebookMetaFilePath].(string)
	return strings.TrimSpace(scoped), ok && scoped != ""
}

// GetKnowledgeEbook streams the text-only EPUB artifact recorded for a
// knowledge entry. Missing artifact is a NotFound, not an internal error:
// most documents never generate one.
func (s *knowledgeService) GetKnowledgeEbook(ctx context.Context, id string) (io.ReadCloser, string, error) {
	tenantID, _ := types.TenantIDFromContext(ctx)
	knowledge, err := s.repo.GetKnowledgeByID(ctx, tenantID, id)
	if err != nil {
		return nil, "", err
	}
	artifactPath, ok := knowledgeEbookPath(knowledge)
	if !ok {
		return nil, "", werrors.NewNotFoundError("该文档没有文字版电子书，请确认知识库解析设置已开启电子书生成")
	}
	kb, _ := s.kbService.GetKnowledgeBaseByID(ctx, knowledge.KnowledgeBaseID)
	file, err := s.resolveFileServiceForPath(ctx, kb, artifactPath).GetFile(ctx, artifactPath)
	if err != nil {
		return nil, "", err
	}
	return file, ebookFileName(knowledge.FileName), nil
}

// pagesToText renders the EPUB pages as plain text with a page-marker line
// before each page, so a folder of such TXTs is searchable across books
// while still telling the reader which original page each passage is on.
func pagesToText(pages []docparser.EPUBPage) string {
	if len(pages) == 0 {
		return ""
	}
	var b strings.Builder
	for _, p := range pages {
		b.WriteString(fmt.Sprintf("【第 %d 页】\n\n", p.PageNumber))
		b.WriteString(p.Markdown)
		b.WriteString("\n\n")
	}
	return b.String()
}

// ebookTxtFileName derives the TXT twin's name: the original file name
// without its extension, plus .txt.
func ebookTxtFileName(fileName string) string {
	return strings.TrimSuffix(ebookFileName(fileName), ".epub") + ".txt"
}

// ebookFileName derives the download name: the original file name without
// its extension, plus .epub.
func ebookFileName(fileName string) string {
	stem := strings.TrimSuffix(path.Base(fileName), path.Ext(fileName))
	if stem == "" || stem == "." {
		stem = "document"
	}
	return stem + ".epub"
}
