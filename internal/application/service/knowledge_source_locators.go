package service

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/infrastructure/docparser"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/asr"
	"github.com/Tencent/WeKnora/internal/sourceloc"
	"github.com/Tencent/WeKnora/internal/types"
)

// attachStructureBlocks gives a parse result source blocks when the parser
// reported none: office files are aligned against their own structure, and
// plain-text files that the parser passed through verbatim map onto
// themselves. Failures only cost the locators, never the parse.
func attachStructureBlocks(ctx context.Context, fileType string, data []byte, result *types.ReadResult) {
	if result == nil || len(result.SourceBlocks) > 0 || result.MarkdownContent == "" || len(data) == 0 {
		return
	}
	ft := strings.ToLower(strings.TrimPrefix(fileType, "."))
	switch {
	case sourceloc.SupportsStructure(ft):
		started := time.Now()
		blocks, err := sourceloc.AlignStructure(ft, data, result.MarkdownContent)
		if err != nil {
			logger.Warnf(ctx, "[SourceLocator] reading %s structure failed: %v", ft, err)
			return
		}
		result.SourceBlocks = blocks
		logger.Infof(ctx, "[SourceLocator] aligned %d %s blocks in %s", len(blocks), ft, time.Since(started))
	case ft == "md" || ft == "markdown" || ft == "txt" || ft == "text":
		if result.MarkdownContent == string(data) {
			result.SourceBlocks = passThroughTextBlocks(result.MarkdownContent)
		}
	}
}

// passThroughTextBlocks maps a verbatim text original onto itself. Text
// locators count from after a UTF-8 BOM, since viewers decode the file
// without it; the blocks still cover the markdown, BOM included.
func passThroughTextBlocks(content string) []types.SourceBlock {
	body, hasBOM := strings.CutPrefix(content, "\ufeff")
	blocks := sourceloc.TextBlocks(body)
	if hasBOM {
		for i := range blocks {
			blocks[i].Start++
			blocks[i].End++
		}
	}
	return blocks
}

// transcriptWithSegments renders an ASR result with one line per timed
// segment, and the time blocks that point each line back into the audio.
// Without segments the plain transcript is returned and no blocks.
func transcriptWithSegments(result *asr.TranscriptionResult) (string, []types.SourceBlock) {
	if result == nil {
		return "", nil
	}
	if len(result.Segments) == 0 {
		return result.Text, nil
	}
	var (
		sb     strings.Builder
		blocks []types.SourceBlock
		pos    int
	)
	for _, seg := range result.Segments {
		text := strings.TrimSpace(seg.Text)
		if text == "" {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteByte('\n')
			pos++
		}
		n := len([]rune(text))
		sb.WriteString(text)
		blocks = append(blocks, types.SourceBlock{
			Start: pos, End: pos + n,
			Locator: types.SourceLocator{
				Type:    types.SourceLocatorTime,
				StartMs: int64(seg.Start * 1000),
				EndMs:   int64(seg.End * 1000),
			},
		})
		pos += n
	}
	if len(blocks) == 0 {
		return result.Text, nil
	}
	return sb.String(), blocks
}

// buildSourceIndex re-aims the parser's source blocks at the markdown the
// chunker will split, and places every stored image in the original file.
// parsed is the markdown the blocks were recorded against.
func buildSourceIndex(
	parsed string, blocks []types.SourceBlock, final string, images []docparser.StoredImage,
) *sourceloc.Index {
	if len(blocks) == 0 {
		return nil
	}
	idx := sourceloc.NewIndex(final, sourceloc.RemapBlocks(blocks, parsed, final))
	if idx == nil {
		return nil
	}
	// Visit the images in document order so rune offsets are counted in one
	// pass over the markdown instead of once per image.
	type placed struct{ image, at int }
	var found []placed
	for i := range images {
		// A parser's explicit image position is stronger evidence than nearby
		// text, which can belong to a different page in sparse drawing sets.
		if len(images[i].SourceLocators) > 0 {
			continue
		}
		if images[i].ServingURL == "" {
			continue
		}
		if at := strings.Index(final, images[i].ServingURL); at >= 0 {
			found = append(found, placed{image: i, at: at})
		}
	}
	sort.Slice(found, func(a, b int) bool { return found[a].at < found[b].at })
	bytePos, runePos := 0, 0
	for _, f := range found {
		runePos += utf8.RuneCountInString(final[bytePos:f.at])
		bytePos = f.at
		images[f.image].SourceLocators = idx.LocatorsAt(runePos)
	}
	return idx
}

// markerPageRange is one parser-written page span of the Markdown: the
// rune offset where it starts and the PDF pages it was parsed from.
type markerPageRange struct {
	start, first, last int
}

// markerPageRangeRe matches the page-range markers the split-PDF reader
// writes at each part boundary.
var markerPageRangeRe = regexp.MustCompile(`<!-- Original PDF pages (\d+)-(\d+) -->`)

// coarseMarkerRanges parses those markers into rune offsets. They are the
// parser's own record of which pages a Markdown segment came from, so a
// chunk that exact alignment could not place still gets an honest coarse
// locator instead of none at all.
func coarseMarkerRanges(markdown string) []markerPageRange {
	var ranges []markerPageRange
	for _, match := range markerPageRangeRe.FindAllStringSubmatchIndex(markdown, -1) {
		first, err1 := strconv.Atoi(markdown[match[2]:match[3]])
		last, err2 := strconv.Atoi(markdown[match[4]:match[5]])
		if err1 != nil || err2 != nil || first < 1 || last < first {
			continue
		}
		ranges = append(ranges, markerPageRange{
			start: utf8.RuneCountInString(markdown[:match[0]]),
			first: first,
			last:  last,
		})
	}
	return ranges
}

// applyCoarseMarkerLocator gives one chunk a coarse locator from the
// page-range marker in effect at its start, unless it already carries
// exact locators. Exact evidence always wins; this only fills chunks that
// would otherwise end up with zero pages.
func applyCoarseMarkerLocator(locs *types.SourceLocators, start int, ranges []markerPageRange) {
	if locs == nil || len(*locs) > 0 || len(ranges) == 0 {
		return
	}
	var chosen *markerPageRange
	for j := range ranges {
		if ranges[j].start <= start {
			chosen = &ranges[j]
			continue
		}
		break
	}
	if chosen == nil {
		return
	}
	*locs = types.SourceLocators{{
		Type:     types.SourceLocatorPDF,
		Page:     chosen.first,
		SourceID: fmt.Sprintf("marker:pages-%d-%d", chosen.first, chosen.last),
		Mapping:  "coarse",
	}}
}

// fillCoarseMarkerLocators applies the marker fallback to every child and
// parent chunk of one parse, so a split-PDF parse never produces a
// page-less chunk even when exact alignment leaves whole gaps.
func fillCoarseMarkerLocators(chunks []types.ParsedChunk, parents []types.ParsedParentChunk, markdown string) {
	ranges := coarseMarkerRanges(markdown)
	if len(ranges) == 0 {
		return
	}
	for i := range chunks {
		applyCoarseMarkerLocator(&chunks[i].SourceLocators, chunks[i].Start, ranges)
	}
	for i := range parents {
		applyCoarseMarkerLocator(&parents[i].SourceLocators, parents[i].Start, ranges)
	}
}
