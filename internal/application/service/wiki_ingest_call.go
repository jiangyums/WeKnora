package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
)

// wikiChatAttempt runs one provider request under the per-call deadline
// (wikiLLMCallTimeout). A hung external call then fails with a deadline error
// instead of freezing the whole batch: isTransientLLMError treats it as
// retryable, and the model pool backs the slot off and tries another.
func wikiChatAttempt(
	ctx context.Context,
	chatModel chat.Chat,
	msgs []chat.Message,
	opts *chat.ChatOptions,
) (*types.ChatResponse, error) {
	attemptCtx, cancelAttempt := context.WithTimeout(ctx, wikiLLMCallTimeout)
	defer cancelAttempt()
	return chatModel.Chat(attemptCtx, msgs, opts)
}
