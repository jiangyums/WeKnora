package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/service/chat_pipeline"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// cancellingGraphChat cancels its context (the way a graceful shutdown does)
// and then returns a truncated reply, whose parse error looks like an
// unparseable model output.
type cancellingGraphChat struct {
	cancel context.CancelFunc
	reply  string
}

func (c cancellingGraphChat) Chat(context.Context, []chat.Message, *chat.ChatOptions) (*types.ChatResponse, error) {
	c.cancel()
	return &types.ChatResponse{Content: c.reply, FinishReason: "length"}, nil
}

func (c cancellingGraphChat) ChatStream(
	context.Context, []chat.Message, *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	return nil, errors.New("not implemented")
}

func (c cancellingGraphChat) GetModelName() string { return "cancelling-graph" }
func (c cancellingGraphChat) GetModelID() string   { return "cancelling-graph" }

// Regression: a cancelled context must not be reported as errGraphSkipped.
// The handler treats errGraphSkipped as a successful skip, drains its finalizing
// slot and returns nil — then asynq redelivers the interrupted task and the
// rerun drains a second slot, promoting the document while a sibling subtask
// (the Wiki build) is still unfinished.
func TestExtractGraphResilientSurfacesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	model := cancellingGraphChat{cancel: cancel, reply: `{"nodes": [`}
	extractor := chatpipeline.NewExtractor(model, &types.PromptTemplateStructured{Description: "extract"})

	graph, err := extractGraphResilient(ctx, extractor, strings.Repeat("Alice pays Bob. ", 60))

	require.Nil(t, graph)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, errors.Is(err, errGraphSkipped),
		"an interrupted extraction must be retried, not counted as a completed batch")
}

// A genuinely truncated reply on an uncancelled context still resolves to
// errGraphSkipped so the batch is not dead-lettered forever.
func TestExtractGraphResilientKeepsSkipForUnparseableOutput(t *testing.T) {
	model := graphReplyChat{resp: &types.ChatResponse{Content: `{"nodes": [`, FinishReason: "stop"}}
	extractor := chatpipeline.NewExtractor(model, &types.PromptTemplateStructured{Description: "extract"})

	graph, err := extractGraphResilient(context.Background(), extractor, strings.Repeat("a", 100))

	require.Nil(t, graph)
	require.ErrorIs(t, err, errGraphSkipped)
}
