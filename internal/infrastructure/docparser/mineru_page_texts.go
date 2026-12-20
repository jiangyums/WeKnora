package docparser

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
)

// minerUPageTexts groups content_list blocks by their page_idx, giving the
// pipeline parser-attributed page text without any text alignment. Blocks
// without a page (or with a page outside the document) are skipped. Both
// the legacy content_list and MiddleJson 2.0 layouts are accepted.
func minerUPageTexts(contentList []byte, fileType string) []types.PageText {
	ft := strings.ToLower(strings.TrimPrefix(fileType, "."))
	if ft != "pdf" && !IsImageFormat(ft) {
		return nil
	}
	raw := bytes.TrimSpace(contentList)
	if len(raw) == 0 {
		return nil
	}
	if raw[0] == '"' {
		var inner string
		if json.Unmarshal(raw, &inner) != nil {
			return nil
		}
		raw = []byte(inner)
	}
	if raw[0] == '{' {
		return minerUMiddlePageTexts(raw)
	}
	items := decodeMinerUContentList(raw)
	if len(items) == 0 {
		return nil
	}
	byPage := make(map[int]*strings.Builder)
	for _, it := range items {
		if it.PageIdx == nil || *it.PageIdx < 0 {
			continue
		}
		text := strings.TrimSpace(it.text())
		if text == "" {
			continue
		}
		page := *it.PageIdx + 1
		sb := byPage[page]
		if sb == nil {
			sb = &strings.Builder{}
			byPage[page] = sb
		}
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(text)
	}
	return collectMinerUPages(byPage)
}

func minerUMiddlePageTexts(raw []byte) []types.PageText {
	var doc minerUMiddle
	if json.Unmarshal(raw, &doc) != nil || doc.Schema != "docvortex.middle" || doc.Version != "2.0" {
		return nil
	}
	byPage := make(map[int]*strings.Builder)
	var walk func(blocks []minerUMiddleBlock, page int)
	walk = func(blocks []minerUMiddleBlock, page int) {
		for _, block := range blocks {
			text := strings.TrimSpace(minerUMiddleText(block.Content))
			if block.Type == "table_body" || block.Type == "chart_body" {
				text = minerUHTMLTagRe.ReplaceAllString(text, " ")
			}
			if text == "" {
				continue
			}
			sb := byPage[page]
			if sb == nil {
				sb = &strings.Builder{}
				byPage[page] = sb
			}
			if sb.Len() > 0 {
				sb.WriteString("\n\n")
			}
			sb.WriteString(text)
			switch block.Type {
			case "list", "index", "table", "image", "chart", "code":
				var children []minerUMiddleBlock
				if json.Unmarshal(block.Content, &children) == nil {
					walk(children, page)
				}
			}
		}
	}
	for _, page := range doc.Pages {
		if page.PageIdx == nil {
			continue
		}
		walk(page.Blocks, *page.PageIdx+1)
	}
	return collectMinerUPages(byPage)
}

func collectMinerUPages(byPage map[int]*strings.Builder) []types.PageText {
	if len(byPage) == 0 {
		return nil
	}
	pages := make([]types.PageText, 0, len(byPage))
	for page, sb := range byPage {
		pages = append(pages, types.PageText{Page: page, Text: sb.String()})
	}
	sort.Slice(pages, func(i, j int) bool { return pages[i].Page < pages[j].Page })
	return pages
}
