package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/infrastructure/docparser"
	"github.com/Tencent/WeKnora/internal/models/asr"
	"github.com/Tencent/WeKnora/internal/types"
)

func TestAttachStructureBlocksForPassThroughText(t *testing.T) {
	content := "# 标题\n\n正文一段\n\n正文二段"
	result := &types.ReadResult{MarkdownContent: content}
	attachStructureBlocks(context.Background(), "md", []byte(content), result)
	require.Len(t, result.SourceBlocks, 3)
	assert.Equal(t, types.SourceLocatorText, result.SourceBlocks[1].Locator.Type)

	// A parser that rewrote the text gets no text locators.
	rewritten := &types.ReadResult{MarkdownContent: "different"}
	attachStructureBlocks(context.Background(), "txt", []byte(content), rewritten)
	assert.Empty(t, rewritten.SourceBlocks)

	// Blocks a parser already reported are kept.
	kept := &types.ReadResult{MarkdownContent: content, SourceBlocks: []types.SourceBlock{{Start: 0, End: 1}}}
	attachStructureBlocks(context.Background(), "md", []byte(content), kept)
	assert.Len(t, kept.SourceBlocks, 1)

	// Viewers decode without the BOM, so text offsets start after it while
	// the blocks still cover the markdown that holds it.
	withBOM := "\ufeff正文一段\n\n正文二段"
	bom := &types.ReadResult{MarkdownContent: withBOM}
	attachStructureBlocks(context.Background(), "txt", []byte(withBOM), bom)
	require.Len(t, bom.SourceBlocks, 2)
	assert.Equal(t, 1, bom.SourceBlocks[0].Start)
	assert.Equal(t, 0, bom.SourceBlocks[0].Locator.Start)
	assert.Equal(t, 6, bom.SourceBlocks[1].Locator.Start)
	assert.Equal(t, 7, bom.SourceBlocks[1].Start)
}

func TestTranscriptWithSegments(t *testing.T) {
	text, blocks := transcriptWithSegments(&asr.TranscriptionResult{
		Text: "你好世界。再见。",
		Segments: []asr.Segment{
			{Start: 0, End: 1.5, Text: " 你好世界。"},
			{Start: 1.5, End: 2.25, Text: "再见。"},
		},
	})
	assert.Equal(t, "你好世界。\n再见。", text)
	require.Len(t, blocks, 2)
	assert.Equal(t, 6, blocks[1].Start)
	assert.Equal(t, int64(1500), blocks[1].Locator.StartMs)
	assert.Equal(t, int64(2250), blocks[1].Locator.EndMs)

	text, blocks = transcriptWithSegments(&asr.TranscriptionResult{Text: "plain"})
	assert.Equal(t, "plain", text)
	assert.Nil(t, blocks)
}

func TestBuildSourceIndexFollowsRewritesAndPlacesImages(t *testing.T) {
	parsed := "第一页文字\r\n\r\n![p2](images/p2.jpg)"
	final := "第一页文字\n\n![p2](local://tenant/p2.jpg)"
	blocks := []types.SourceBlock{
		{Start: 0, End: 5, Locator: types.SourceLocator{Type: types.SourceLocatorPDF, Page: 1}},
		{Start: 9, End: len([]rune(parsed)), Locator: types.SourceLocator{Type: types.SourceLocatorPDF, Page: 2}},
	}
	images := []docparser.StoredImage{{ServingURL: "local://tenant/p2.jpg"}}
	idx := buildSourceIndex(parsed, blocks, final, images)
	require.NotNil(t, idx)
	locs := idx.Locators(0, 5)
	require.Len(t, locs, 1)
	assert.Equal(t, "第一页文字", locs[0].Quote)
	require.Len(t, images[0].SourceLocators, 1)
	assert.Equal(t, 2, images[0].SourceLocators[0].Page)

	assert.Nil(t, buildSourceIndex("x", nil, "x", nil))
}

func TestFillCoarseMarkerLocators(t *testing.T) {
	markdown := "<!-- Original PDF pages 1-50 -->\n\n甲\n\n<!-- Original PDF pages 51-100 -->\n\n乙"
	ranges := coarseMarkerRanges(markdown)
	require.Len(t, ranges, 2)
	assert.Equal(t, 0, ranges[0].start)
	assert.Equal(t, 1, ranges[0].first)
	assert.Equal(t, 50, ranges[0].last)

	// A chunk exact alignment could not place gets the marker page range.
	chunks := []types.ParsedChunk{
		{Start: 20, End: 24}, // inside part 1
		{Start: 60, End: 61}, // inside part 2
	}
	fillCoarseMarkerLocators(chunks, nil, markdown)
	require.Len(t, chunks[0].SourceLocators, 1)
	assert.Equal(t, 1, chunks[0].SourceLocators[0].Page)
	assert.Equal(t, "marker:pages-1-50", chunks[0].SourceLocators[0].SourceID)
	assert.Equal(t, "coarse", chunks[0].SourceLocators[0].Mapping)
	assert.Equal(t, 51, chunks[1].SourceLocators[0].Page)

	// Exact locators always win; nothing is overwritten.
	withExact := []types.ParsedChunk{{
		Start: 20, End: 24,
		SourceLocators: types.SourceLocators{{Type: types.SourceLocatorPDF, Page: 7}},
	}}
	fillCoarseMarkerLocators(withExact, nil, markdown)
	require.Len(t, withExact[0].SourceLocators, 1)
	assert.Equal(t, 7, withExact[0].SourceLocators[0].Page)

	// A chunk before the first marker and markdown without markers stay empty.
	before := []types.ParsedChunk{{Start: 0, End: 1}}
	fillCoarseMarkerLocators(before, nil, "no markers here")
	assert.Empty(t, before[0].SourceLocators)

	// Parent chunks are filled too.
	parents := []types.ParsedParentChunk{{Start: 60, End: 61}}
	fillCoarseMarkerLocators(nil, parents, markdown)
	require.Len(t, parents[0].SourceLocators, 1)
	assert.Equal(t, 51, parents[0].SourceLocators[0].Page)
}
