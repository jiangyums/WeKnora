package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// stageCheckpointFakeRepo implements only the two cache methods the checkpoint
// object calls. The embedded (nil) interface satisfies the rest of the
// repository contract without over-specifying the test double.
type stageCheckpointFakeRepo struct {
	interfaces.WikiIngestProgressRepository
	stored []types.WikiIngestStageCheckpoint
	saves  int
}

func (f *stageCheckpointFakeRepo) LoadWikiStageCheckpoints(
	context.Context, types.WikiProgressClaim,
) ([]types.WikiIngestStageCheckpoint, error) {
	return append([]types.WikiIngestStageCheckpoint(nil), f.stored...), nil
}

func (f *stageCheckpointFakeRepo) SaveWikiStageCheckpoints(
	_ context.Context, _ types.WikiProgressClaim, rows []types.WikiIngestStageCheckpoint,
) error {
	f.saves++
	f.stored = append(f.stored, rows...)
	return nil
}

func stageCheckpointClaim() types.WikiProgressClaim {
	return types.WikiProgressClaim{
		PendingOpID: 7, Epoch: 3, TenantID: 1,
		KnowledgeBaseID: "kb", KnowledgeID: "doc", Op: "ingest", Attempt: 1,
	}
}

func TestWikiStageInputHashIsOrderStableAndInputSensitive(t *testing.T) {
	a := wikiStageInputHash("p", map[string]string{"X": "1", "Y": "2"})
	b := wikiStageInputHash("p", map[string]string{"Y": "2", "X": "1"})
	require.Equal(t, a, b, "map iteration order must not change the hash")

	c := wikiStageInputHash("p", map[string]string{"X": "1", "Y": "3"})
	require.NotEqual(t, a, c, "changed input must change the hash")

	d := wikiStageInputHash("q", map[string]string{"X": "1", "Y": "2"})
	require.NotEqual(t, a, d, "changed prompt identity must change the hash")
}

func TestWikiStageCheckpointReuseAcrossRestart(t *testing.T) {
	ctx := context.Background()
	repo := &stageCheckpointFakeRepo{}
	claim := stageCheckpointClaim()

	first := newWikiStageCheckpoint(ctx, repo, claim)
	first.Save(types.WikiStageCitation, "h1", []byte(`{"ok":1}`))
	first.Save(types.WikiStageCitation, "h2", []byte(`{"ok":2}`))
	first.Flush()
	require.Equal(t, 1, repo.saves)
	require.Len(t, repo.stored, 2)

	// A fresh handle over the same repo simulates a restart: both rows are hits
	// and nothing new is written.
	second := newWikiStageCheckpoint(ctx, repo, claim)
	raw, ok := second.Get(types.WikiStageCitation, "h1")
	require.True(t, ok)
	require.Equal(t, json.RawMessage(`{"ok":1}`), raw)
	_, ok = second.Get(types.WikiStageCitation, "h2")
	require.True(t, ok)
	_, ok = second.Get(types.WikiStageCitation, "missing")
	require.False(t, ok, "an unknown hash must miss")
	second.Flush()
	require.Equal(t, 1, repo.saves, "nothing added means no extra write")

	reused, _ := second.Stats()
	require.Equal(t, int64(2), reused)
}

func TestWikiStageCheckpointNilIsDisabled(t *testing.T) {
	var cp *wikiStageCheckpoint
	_, ok := cp.Get(types.WikiStagePass0, "h")
	require.False(t, ok)
	cp.Save(types.WikiStagePass0, "h", []byte("x"))
	cp.Flush()
	reused, saved := cp.Stats()
	require.Equal(t, int64(0), reused)
	require.Equal(t, int64(0), saved)
}

// Raw LLM output is not always valid JSON (code fences, prose summaries), yet the
// Postgres column is jsonb. The cache encodes the payload as a JSON string and
// must round-trip the original text verbatim.
func TestWikiStageCheckpointRoundTripsNonJSONPayload(t *testing.T) {
	ctx := context.Background()
	repo := &stageCheckpointFakeRepo{}
	claim := stageCheckpointClaim()

	raw := "```json\n{\"a\":1}\n``` 后面还有散文"
	first := newWikiStageCheckpoint(ctx, repo, claim)
	first.Save(types.WikiStageSummarySegment, "h", []byte(raw))
	first.Flush()

	second := newWikiStageCheckpoint(ctx, repo, claim)
	got, ok := second.Get(types.WikiStageSummarySegment, "h")
	require.True(t, ok)
	require.Equal(t, raw, string(got), "non-JSON payload must survive a JSON-string round-trip")
}

func TestWikiStageCheckpointThresholdFlushes(t *testing.T) {
	ctx := context.Background()
	repo := &stageCheckpointFakeRepo{}
	cp := newWikiStageCheckpoint(ctx, repo, stageCheckpointClaim())
	for i := 0; i < wikiStageCheckpointFlushBatch; i++ {
		cp.Save(types.WikiStagePass0, string(rune('a'+i%26))+string(rune('0'+i/26)), []byte("v"))
	}
	require.GreaterOrEqual(t, repo.saves, 1, "reaching the batch threshold must flush")
}
