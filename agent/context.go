package agentv3

import (
	"context"
	"csust-got/log"
	"csust-got/orm"
	"slices"
	"strings"

	"go.uber.org/zap"
	tb "gopkg.in/telebot.v3"
)

const (
	contextMessageTypeText     = "text"
	contextMessageTypePhoto    = "photo"
	contextMessageTypeSticker  = "sticker"
	contextMessageTypeDocument = "document"
)

// ContextMessage 用于存储格式化后的上下文消息
type ContextMessage struct {
	ID          int // 消息ID
	Unixtime    int64
	ReplyTo     *int
	User        string
	UserNames   userNames
	Text        string
	Type        string
	PhotoFileID string
	Media       *ContextMedia
}

// userNames represents a user's first and last name
type userNames struct {
	First string
	Last  string
}

// ShowName returns the formatted display name
func (u *userNames) ShowName() string {
	bs := strings.Builder{}

	if u.First != "" {
		bs.WriteString(u.First)
	}

	if u.Last != "" {
		if u.First != "" {
			bs.WriteString(" ")
		}
		bs.WriteString(u.Last)
	}

	return bs.String()
}

func (u *userNames) String() string {
	return u.ShowName()
}

func contextMessageFromTelegram(msg *tb.Message) *ContextMessage {
	if msg == nil {
		return nil
	}

	contextMsg := &ContextMessage{
		ID:       msg.ID,
		Unixtime: msg.Unixtime,
		Text:     getMessageTextWithEntities(msg, false),
		Type:     contextMessageTypeText,
	}
	if msg.ReplyTo != nil {
		contextMsg.ReplyTo = &msg.ReplyTo.ID
	}
	if msg.Sender != nil {
		contextMsg.User = msg.Sender.Username
		contextMsg.UserNames = userNames{
			First: msg.Sender.FirstName,
			Last:  msg.Sender.LastName,
		}
	}

	switch {
	case msg.Photo != nil:
		contextMsg.Type = contextMessageTypePhoto
		contextMsg.PhotoFileID = msg.Photo.FileID
	case msg.Voice != nil:
		contextMsg.Type = contextMessageTypeVoice
		contextMsg.Media = primaryMessageMedia(msg)
	case msg.Audio != nil:
		contextMsg.Type = contextMessageTypeAudio
		contextMsg.Media = primaryMessageMedia(msg)
		if contextMsg.Text == "" {
			contextMsg.Text = mediaFallbackText(contextMsg.Media)
		}
	case msg.Video != nil:
		contextMsg.Type = contextMessageTypeVideo
		contextMsg.Media = primaryMessageMedia(msg)
		if contextMsg.Text == "" {
			contextMsg.Text = mediaFallbackText(contextMsg.Media)
		}
	case msg.VideoNote != nil:
		contextMsg.Type = contextMessageTypeVideoNote
		contextMsg.Media = primaryMessageMedia(msg)
	case msg.Sticker != nil:
		contextMsg.Type = contextMessageTypeSticker
		if contextMsg.Text == "" {
			contextMsg.Text = msg.Sticker.Emoji
		}
	case msg.Document != nil:
		contextMsg.Type = contextMessageTypeDocument
		contextMsg.Media = primaryMessageMedia(msg)
		if contextMsg.Text == "" {
			contextMsg.Text = msg.Document.FileName
		}
	}

	if contextMsg.Text == "" && contextMsg.Type == contextMessageTypeText {
		return nil
	}
	return contextMsg
}

// GetMessageContext 获取消息的上下文
// 返回的消息数组按照时间顺序排列，最早的消息在前，最新的消息在后
func GetMessageContext(bot *tb.Bot, msg *tb.Message, maxContext int) ([]*ContextMessage, error) {
	return getMessageContext(context.Background(), bot, msg, maxContext)
}

func getMessageContext(ctx context.Context, bot *tb.Bot, msg *tb.Message, maxContext int) ([]*ContextMessage, error) {
	messages, _, err := getMessageContextWithFull(ctx, bot, msg, maxContext)
	return messages, err
}

func getMessageContextWithFull(ctx context.Context, bot *tb.Bot, msg *tb.Message, maxContext int) ([]*ContextMessage, []*tb.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	ctx, done := withContextMessageResolver(ctx)
	defer done()
	var messages []*ContextMessage
	var fullMessages []*tb.Message

	// 如果存在回复链，收集回复链上的消息
	if msg.ReplyTo != nil {
		parent, _ := replySessionEmbeddedParent(msg.ReplyTo, msg.Chat)
		replyChain, replyFull, err := getReplyChainContextWithFull(ctx, bot, parent, maxContext+1)
		if err != nil {
			log.Error("[MessageContext] Failed to get reply chain", zap.Error(err))
		} else {
			messages = append(replyChain, messages...)
			fullMessages = append(replyFull, fullMessages...)
		}
	}

	// 如果消息数量不足maxContext，通过消息ID向前查找
	curMsgID := msg.ID
	if len(messages) > 0 {
		curMsgID = messages[0].ID
	}
	if len(messages) < maxContext {
		additionalMessages, additionalFull, err := getPreviousMessagesContext(ctx, msg.Chat.ID, curMsgID, maxContext-len(messages))
		if err != nil {
			log.Error("[MessageContext] Failed to get previous messages", zap.Error(err))
		} else {
			messages = append(additionalMessages, messages...)
			fullMessages = append(additionalFull, fullMessages...)
		}
	}

	// 取最多maxContext条消息
	if len(messages) > maxContext {
		start := len(messages) - maxContext
		messages = messages[start:]
		fullMessages = fullMessages[start:]
	}

	return messages, fullMessages, ctx.Err()
}

// getReplyChain 获取回复链上的所有消息，按照时间顺序排列（最早的消息在前）
func getReplyChain(bot *tb.Bot, msg *tb.Message, maxContext int) ([]*ContextMessage, error) {
	return getReplyChainContext(context.Background(), bot, msg, maxContext)
}

func getReplyChainContext(ctx context.Context, bot *tb.Bot, msg *tb.Message, maxContext int) ([]*ContextMessage, error) {
	chain, _, err := getReplyChainContextWithFull(ctx, bot, msg, maxContext)
	return chain, err
}

func getReplyChainContextWithFull(ctx context.Context, bot *tb.Bot, msg *tb.Message, maxContext int) ([]*ContextMessage, []*tb.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	ctx, done := withContextMessageResolver(ctx)
	defer done()
	if msg != nil && msg.Chat != nil {
		if err := ctx.Value(contextMessageResolverKey{}).(*contextMessageResolver).prime(msg.Chat.ID, msg); err != nil {
			return nil, nil, err
		}
	}
	var chain []*ContextMessage
	var full []*tb.Message
	currentMsg := msg
	visited := make(map[int]bool)

	for currentMsg != nil && len(chain) < maxContext-1 && len(visited) < replySessionAncestorLimit {
		if visited[currentMsg.ID] {
			break
		}

		visited[currentMsg.ID] = true
		chatID := int64(0)
		if currentMsg.Chat != nil {
			chatID = currentMsg.Chat.ID
		} else if msg.Chat != nil {
			chatID = msg.Chat.ID
		}
		resolved, process, err := resolveContextMessage(ctx, chatID, currentMsg)
		if err != nil {
			return nil, nil, err
		}
		currentMsg = resolved
		if contextMsg := contextMessageFromTelegram(currentMsg); !process && contextMsg != nil {
			chain = append(chain, contextMsg)
			full = append(full, currentMsg)
		}

		if currentMsg.ReplyTo == nil {
			break
		}
		currentMsg = currentMsg.ReplyTo
	}
	slices.Reverse(chain)
	slices.Reverse(full)

	return chain, full, nil
}

// getPreviousMessagesContext 通过消息ID获取之前的消息及其完整结构体
func getPreviousMessagesContext(ctx context.Context, chatID int64, messageID int, count int) ([]*ContextMessage, []*tb.Message, error) {
	ctx, done := withContextMessageResolver(ctx)
	defer done()
	var messages []*ContextMessage
	var full []*tb.Message
	if messageID <= 1 {
		return messages, full, nil
	}

	resolver := ctx.Value(contextMessageResolverKey{}).(*contextMessageResolver)
	msgs, err := resolver.messageReader().GetMessagesFromStream(chatID, orm.MessageStreamQuery{
		MinID:   messageID - 50,
		MaxID:   messageID - 1,
		Reverse: true,
	})
	if err != nil {
		return messages, full, err
	}
	if err := resolver.prime(chatID, msgs...); err != nil {
		return nil, nil, err
	}
	slices.Reverse(msgs)
	for _, msg := range msgs {
		resolved, process, err := resolveContextMessage(ctx, chatID, msg)
		if err != nil {
			return nil, nil, err
		}
		if contextMsg := contextMessageFromTelegram(resolved); !process && contextMsg != nil {
			messages = append(messages, contextMsg)
			full = append(full, resolved)
		}
	}
	if count > 0 && len(messages) > count {
		start := len(messages) - count
		messages = messages[start:]
		full = full[start:]
	}

	return messages, full, nil
}
