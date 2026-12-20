package docparser

import (
	"archive/zip"
	"bytes"
	"io"
	"strconv"
	"strings"
	"testing"
)

func readEPUB(t *testing.T, raw []byte) *zip.ReadCloser {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("open epub: %v", err)
	}
	return zr
}

func epubEntry(t *testing.T, zr *zip.ReadCloser, name string) string {
	t.Helper()
	for _, f := range zr.File {
		if f.Name == name {
			rc, err := f.Open()
			if err != nil {
				t.Fatalf("open %s: %v", name, err)
			}
			data, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			return string(data)
		}
	}
	t.Fatalf("entry %s missing from epub", name)
	return ""
}

func TestBuildEPUBStructure(t *testing.T) {
	pages := []EPUBPage{
		{PageNumber: 1, Title: "第一章", Markdown: "# 第一章\n\n正文一\n"},
		{PageNumber: 3, Title: "第三章", Markdown: "正文三\n"},
	}
	raw, err := BuildEPUB("书名", "book-1", pages)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	zr := readEPUB(t, raw)
	defer zr.Close()

	if len(zr.File) == 0 {
		t.Fatal("empty zip")
	}
	// mimetype: first entry, stored, correct content.
	first := zr.File[0]
	if first.Name != "mimetype" {
		t.Errorf("first entry = %q, want mimetype", first.Name)
	}
	if first.Method != zip.Store {
		t.Errorf("mimetype method = %v, want Store", first.Method)
	}
	if got := epubEntry(t, zr, "mimetype"); got != "application/epub+zip" {
		t.Errorf("mimetype = %q", got)
	}

	if got := epubEntry(t, zr, "META-INF/container.xml"); !strings.Contains(got, "OEBPS/content.opf") {
		t.Errorf("container.xml does not point at the opf: %s", got)
	}

	// Page 2 carries no text (image-only page) but must exist so numbering
	// stays faithful: page files cover 1..3.
	for _, n := range []int{1, 2, 3} {
		name := "OEBPS/page-" + strconv.Itoa(n) + ".xhtml"
		if got := epubEntry(t, zr, name); !strings.Contains(got, `id="page-`+strconv.Itoa(n)+`"`) {
			t.Errorf("%s missing its anchor", name)
		}
	}

	opf := epubEntry(t, zr, "OEBPS/content.opf")
	for _, id := range []string{"page-1", "page-2", "page-3", "nav", "css"} {
		if !strings.Contains(opf, `id="`+id+`"`) {
			t.Errorf("opf manifest missing %s", id)
		}
	}
	for i := 1; i <= 3; i++ {
		if !strings.Contains(opf, `<itemref idref="page-`+strconv.Itoa(i)+`"/>`) {
			t.Errorf("opf spine missing page-%d", i)
		}
	}
	if !strings.Contains(opf, "<dc:title>书名</dc:title>") {
		t.Errorf("opf title missing: %s", opf)
	}
	if !strings.Contains(opf, "<dc:identifier id=\"bookid\">book-1</dc:identifier>") {
		t.Errorf("opf identifier missing: %s", opf)
	}

	nav := epubEntry(t, zr, "OEBPS/nav.xhtml")
	if !strings.Contains(nav, `epub:type="page-list"`) {
		t.Errorf("nav missing page-list")
	}
	for n := 1; n <= 3; n++ {
		if !strings.Contains(nav, "page-"+strconv.Itoa(n)+".xhtml#page-"+strconv.Itoa(n)) {
			t.Errorf("page-list missing page %d", n)
		}
	}
}

func TestBuildEPUBRejectsBadInput(t *testing.T) {
	if _, err := BuildEPUB("x", "id", nil); err == nil {
		t.Error("empty pages must fail")
	}
	big := EPUBPage{PageNumber: 1, Markdown: strings.Repeat("a", MaxEpubSourceBytes+1)}
	if _, err := BuildEPUB("x", "id", []EPUBPage{big}); err == nil {
		t.Error("oversized source must fail")
	}
}

func TestMarkdownToHTMLSubset(t *testing.T) {
	got := markdownToHTML("# 标题\n\n段落 **粗** `码`\n\n![图](images/x.jpg)\n\n```go\nfmt.Println(1)\n```\n\n| a | b |\n| --- | --- |\n| 1 | 2 |\n")
	for _, want := range []string{
		"<h1>标题</h1>",
		"<p>段落 <strong>粗</strong> <code>码</code></p>",
		"<pre><code>fmt.Println(1)",
		"<table>",
		"<th>a</th>",
		`<td>1</td>`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("markdownToHTML missing %q in %s", want, got)
		}
	}
	if strings.Contains(got, "images/x.jpg") {
		t.Errorf("image reference leaked into html: %s", got)
	}
	if strings.Contains(got, "<img") {
		t.Errorf("img tag produced: %s", got)
	}
}

func TestMarkdownToHTMLEscapesRawMarkup(t *testing.T) {
	got := markdownToHTML("<script>alert(1)</script> & <b>bold</b>")
	for _, bad := range []string{"<script>", "<b>bold</b>", " & "} {
		if strings.Contains(got, bad) {
			t.Errorf("raw markup leaked: got %q, saw %q", got, bad)
		}
	}
	if !strings.Contains(got, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Errorf("escaping missing: %s", got)
	}
}
