package agentv3

import (
	"context"
	"csust-got/orm"
	"errors"

	"go.uber.org/zap"
	tb "gopkg.in/telebot.v3"
)

const defaultHistoryContext = 10

// LoadHistory retrieves both the rendered text context and the underlying
// Telegram messages in a single pass so agent v3 can recover images without N+1 Redis lookups.
func LoadHistory(ctx context.Context, bot *tb.Bot, msg *tb.Message, maxContext int) (*RichHistory, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if maxContext <= 0 {
		maxContext = defaultHistoryContext
	}

	contextMsgs, fullMsgs, err := getMessageContextWithFull(ctx, bot, msg, maxContext)
	if err != nil {
		return nil, err
	}

	return &RichHistory{
		ContextMessages: contextMsgs,
		FullMessages:    fullMsgs,
	}, nil
}

// SaveResponse stores the delivered bot reply so GetMessage and the chat stream can serve it as reply-chain context.
func SaveResponse(botMsg *tb.Message, userMsg *tb.Message) error {
	if botMsg == nil || botMsg.Chat == nil {
		return nil
	}
	stored := responseWithParent(botMsg, userMsg)
	var finalErr error
	if stored.Sender != nil && stored.Sender.IsBot {
		finalErr = orm.StoreBotMessageLifecycle(stored, stored.Sender.ID, true)
	}
	if err := errors.Join(finalErr, orm.SetMessage(stored), orm.PushMessageToStream(stored)); err != nil {
		zap.L().Error("agentv3: failed to store response message",
			zap.Error(err),
			zap.Int64("chat_id", stored.Chat.ID),
			zap.Int("msg_id", stored.ID),
		)
		return err
	}
	return nil
}
