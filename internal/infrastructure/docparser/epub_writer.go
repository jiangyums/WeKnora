package docparser

import (
	"archive/zip"
	"bytes"
	"fmt"
	"html"
	"regexp"
	"sort"
	"strings"
)

// MaxEpubSourceBytes bounds the Markdown a single EPUB may be built from.
// Beyond it the artifact is refused rather than silently truncated: a
// half-book with the last pages missing is worse than no book.
const MaxEpubSourceBytes = 5 << 20

// EPUBPage is one page of the original document: its 1-based page number in
// the source file, the heading used as its title, and the Markdown text
// belonging to that page.
type EPUBPage struct {
	PageNumber int
	Title      string
	Markdown  string
}

// BuildEPUB packs pages into an EPUB 3 container (ZIP). It performs no I/O
// beyond the returned bytes: the caller persists them, so generation stays
// testable and storage failures stay the caller's business.
//
// The book is organized by original page number: one XHTML file per page,
// a nav page-list mapping "N" to page-N.xhtml, and the spine in page order.
// Pages inside [min,max] that carry no text (image-only pages) are emitted
// empty so numbering stays faithful to the source.
func BuildEPUB(bookTitle, identifier string, pages []EPUBPage) ([]byte, error) {
	if len(pages) == 0 {
		return nil, fmt.Errorf("epub: no pages")
	}
	// Pages must arrive in ascending order; sort defensively so a caller
	// mistake cannot silently reorder the book.
	sorted := append([]EPUBPage(nil), pages...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].PageNumber < sorted[j].PageNumber })

	sourceBytes := 0
	for _, p := range sorted {
		sourceBytes += len(p.Markdown)
	}
	if sourceBytes > MaxEpubSourceBytes {
		return nil, fmt.Errorf("epub: source markdown is %d bytes, limit %d", sourceBytes, MaxEpubSourceBytes)
	}

	bookTitle = escapeAttr(bookTitle)
	if bookTitle == "" {
		bookTitle = "Document"
	}
	if identifier == "" {
		identifier = "weknora-unknown"
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	// mimetype must be the first entry, stored uncompressed — the EPUB
	// spec requires readers to find it at a fixed offset.
	mimetype, err := zw.CreateHeader(&zip.FileHeader{Name: "mimetype", Method: zip.Store})
	if err != nil {
		return nil, fmt.Errorf("epub: create mimetype: %w", err)
	}
	if _, err := mimetype.Write([]byte("application/epub+zip")); err != nil {
		return nil, fmt.Errorf("epub: write mimetype: %w", err)
	}

	writeZip := func(name, content string) error {
		w, err := zw.Create(name)
		if err != nil {
			return fmt.Errorf("epub: create %s: %w", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			return fmt.Errorf("epub: write %s: %w", name, err)
		}
		return nil
	}

	if err := writeZip("META-INF/container.xml", containerXML); err != nil {
		return nil, err
	}
	if err := writeZip("OEBPS/style.css", epubCSS); err != nil {
		return nil, err
	}

	// Fill gaps between the first and last page so numbering stays faithful.
	byPage := make(map[int]EPUBPage, len(sorted))
	for _, p := range sorted {
		byPage[p.PageNumber] = p
	}
	full := make([]EPUBPage, 0, sorted[len(sorted)-1].PageNumber-sorted[0].PageNumber+1)
	for n := sorted[0].PageNumber; n <= sorted[len(sorted)-1].PageNumber; n++ {
		if p, ok := byPage[n]; ok {
			full = append(full, p)
		} else {
			full = append(full, EPUBPage{PageNumber: n, Title: fmt.Sprintf("原文第 %d 页", n)})
		}
	}

	manifest := make([]string, 0, len(full)+2)
	spine := make([]string, 0, len(full))
	for _, p := range full {
		id := fmt.Sprintf("page-%d", p.PageNumber)
		manifest = append(manifest, fmt.Sprintf(
			`<item id="%s" href="%s.xhtml" media-type="application/xhtml+xml"/>`, id, id))
		spine = append(spine, fmt.Sprintf(`<itemref idref="%s"/>`, id))
		if err := writeZip(fmt.Sprintf("OEBPS/%s.xhtml", id), pageXHTML(p)); err != nil {
			return nil, err
		}
	}
	manifest = append(manifest,
		`<item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>`,
		`<item id="css" href="style.css" media-type="text/css"/>`)
	if err := writeZip("OEBPS/nav.xhtml", navXHTML(full)); err != nil {
		return nil, err
	}
	if err := writeZip("OEBPS/content.opf", opfXML(bookTitle, identifier, manifest, spine)); err != nil {
		return nil, err
	}

	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("epub: close zip: %w", err)
	}
	return buf.Bytes(), nil
}

const containerXML = `<?xml version="1.0" encoding="UTF-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>
`

const epubCSS = `body { font-family: serif; line-height: 1.6; margin: 0.5em; }
table { border-collapse: collapse; }
th, td { border: 1px solid #999; padding: 0.3em 0.6em; }
pre { background: #f6f6f6; padding: 0.5em; overflow-x: auto; }
`

func pageXHTML(p EPUBPage) string {
	title := escapeAttr(p.Title)
	if title == "" {
		title = fmt.Sprintf("原文第 %d 页", p.PageNumber)
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE html>
<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops" xml:lang="zh">
<head><title>%s</title><link rel="stylesheet" type="text/css" href="style.css"/></head>
<body>
<section id="page-%d">
<h2>%s</h2>
%s
</section>
</body>
</html>
`, title, p.PageNumber, title, markdownToHTML(p.Markdown))
}

func navXHTML(pages []EPUBPage) string {
	var toc, pageList strings.Builder
	toc.WriteString(`<nav epub:type="toc" id="toc"><h1>目录</h1><ol>`)
	pageList.WriteString(`<nav epub:type="page-list" id="page-list"><h2>原文页码</h2><ol>`)
	for _, p := range pages {
		title := escapeAttr(p.Title)
		if title == "" {
			title = fmt.Sprintf("原文第 %d 页", p.PageNumber)
		}
		toc.WriteString(fmt.Sprintf(`<li><a href="page-%d.xhtml">%s</a></li>`+"\n", p.PageNumber, title))
		pageList.WriteString(fmt.Sprintf(`<li><a href="page-%d.xhtml#page-%d">%d</a></li>`+"\n",
			p.PageNumber, p.PageNumber, p.PageNumber))
	}
	toc.WriteString(`</ol></nav>`)
	pageList.WriteString(`</ol></nav>`)
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE html>
<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops" xml:lang="zh">
<head><title>目录</title></head>
<body>
%s
%s
</body>
</html>
`, toc.String(), pageList.String())
}

func opfXML(bookTitle, identifier string, manifest, spine []string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="bookid" xml:lang="zh">` + "\n")
	b.WriteString(`  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">` + "\n")
	b.WriteString(fmt.Sprintf("    <dc:identifier id=\"bookid\">%s</dc:identifier>\n", escapeAttr(identifier)))
	b.WriteString(fmt.Sprintf("    <dc:title>%s</dc:title>\n", bookTitle))
	b.WriteString("    <dc:language>zh</dc:language>\n")
	b.WriteString("  </metadata>\n  <manifest>\n")
	for _, m := range manifest {
		b.WriteString("    " + m + "\n")
	}
	b.WriteString("  </manifest>\n  <spine toc=\"nav\">\n")
	for _, s := range spine {
		b.WriteString("    " + s + "\n")
	}
	b.WriteString("  </spine>\n</package>\n")
	return b.String()
}

func escapeAttr(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}

// markdownToHTML converts the Markdown subset WeKnora's own parsers emit
// (headings, paragraphs, GFM tables, fenced and inline code, links) into
// XHTML. It is deliberately not a general Markdown renderer: inputs outside
// the subset degrade to escaped paragraphs rather than failing the book.
// Images are dropped — the artifact is a text-only edition.
func markdownToHTML(md string) string {
	md = strings.ReplaceAll(md, "\r\n", "\n")
	lines := strings.Split(md, "\n")
	var out strings.Builder
	var para []string
	flush := func() {
		if len(para) == 0 {
			return
		}
		out.WriteString("<p>")
		out.WriteString(inlineToHTML(strings.Join(para, " ")))
		out.WriteString("</p>\n")
		para = nil
	}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		switch {
		case strings.TrimSpace(line) == "":
			flush()
		case strings.HasPrefix(line, "```"):
			flush()
			end := i + 1
			for end < len(lines) && !strings.HasPrefix(lines[end], "```") {
				end++
			}
			out.WriteString("<pre><code>")
			out.WriteString(html.EscapeString(strings.Join(lines[i+1:end], "\n")))
			out.WriteString("</code></pre>\n")
			i = end
		case isHeadingLine(line):
			flush()
			level := 1
			for line[level] == '#' {
				level++
			}
			if level > 6 {
				level = 6
			}
			out.WriteString(fmt.Sprintf("<h%d>%s</h%d>\n", level, inlineToHTML(strings.TrimSpace(line[level:])), level))
		case isTableRow(line) && i+1 < len(lines) && isTableSeparator(lines[i+1]):
			flush()
			end := i + 2
			for end < len(lines) && isTableRow(lines[end]) {
				end++
			}
			out.WriteString(tableToHTML(lines[i:end]))
			i = end - 1
		default:
			para = append(para, strings.TrimSpace(line))
		}
	}
	flush()
	return out.String()
}

func isHeadingLine(line string) bool {
	i := 0
	for i < len(line) && line[i] == '#' {
		i++
	}
	return i > 0 && i <= 6 && i < len(line) && line[i] == ' ' && strings.TrimSpace(line[i+1:]) != ""
}

func isTableRow(line string) bool {
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, "|") && strings.HasSuffix(trimmed, "|")
}

func isTableSeparator(line string) bool {
	trimmed := strings.TrimSpace(strings.Trim(line, "|"))
	if trimmed == "" {
		return false
	}
	for _, r := range trimmed {
		if r != '-' && r != ':' && r != ' ' && r != '|' {
			return false
		}
	}
	return true
}

func splitRow(line string) []string {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "|")
	trimmed = strings.TrimSuffix(trimmed, "|")
	return strings.Split(trimmed, "|")
}

func tableToHTML(rows []string) string {
	if len(rows) < 2 {
		return ""
	}
	header := splitRow(rows[0])
	body := make([][]string, 0, len(rows)-2)
	for _, r := range rows[2:] {
		body = append(body, splitRow(r))
	}
	var b strings.Builder
	b.WriteString("<table>\n<thead>\n<tr>")
	for _, cell := range header {
		b.WriteString("<th>" + inlineToHTML(strings.TrimSpace(cell)) + "</th>")
	}
	b.WriteString("</tr>\n</thead>\n<tbody>\n")
	for _, r := range body {
		b.WriteString("<tr>")
		for i, cell := range r {
			if i < len(header) {
				b.WriteString("<td>" + inlineToHTML(strings.TrimSpace(cell)) + "</td>")
			}
		}
		b.WriteString("</tr>\n")
	}
	b.WriteString("</tbody>\n</table>\n")
	return b.String()
}

var (
	imageRe   = regexp.MustCompile(`!\[[^\]\n]*\]\([^)\n]*\)`)
	linkRe    = regexp.MustCompile(`\[([^\]\n]+)\]\(([^)\n]+)\)`)
	boldRe    = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	italicRe  = regexp.MustCompile(`\*([^*\n]+)\*`)
	codeRe    = regexp.MustCompile("`([^`\n]+)`")
	entityEsc = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
)

// inlineToHTML escapes first, then applies inline formatting on the escaped
// text so markup in the source can never leak through.
func inlineToHTML(s string) string {
	s = entityEsc.Replace(s)
	s = imageRe.ReplaceAllString(s, "")
	s = linkRe.ReplaceAllString(s, `<a href="$2">$1</a>`)
	s = boldRe.ReplaceAllString(s, "<strong>$1</strong>")
	s = italicRe.ReplaceAllString(s, "<em>$1</em>")
	s = codeRe.ReplaceAllString(s, "<code>$1</code>")
	return s
}
