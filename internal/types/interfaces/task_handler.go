package interfaces

import (
	"context"

	"github.com/hibiken/asynq"
)

// TaskHandler is a interface for handling asynchronous tasks
type TaskHandler interface {
	// Handle handles the task
	Handle(ctx context.Context, t *asynq.Task) error
}

// ChunkExtractTaskHandler is implemented by the graph chunk extraction
// service: the per-chunk task plus the batched variant used by the graph
// backfill.
type ChunkExtractTaskHandler interface {
	TaskHandler
	// ProcessChunkBatchExtract handles a batch graph extraction task over
	// several stored chunks of one knowledge.
	ProcessChunkBatchExtract(ctx context.Context, t *asynq.Task) error
}
