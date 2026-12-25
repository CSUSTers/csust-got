package agentv3

import (
	"encoding/json"
	"errors"
	"strings"

	tb "gopkg.in/telebot.v3"
)

const telegramSendRichMessageMethod = "sendRichMessage"

var errTelegramRichMissingResult = errors.New("agentv3: telegram api result missing")

type inputRichMessage struct {
	Markdown string                  `json:"markdown,omitempty"`
	Media    []inputRichMessageMedia `json:"media,omitempty"`
}

type inputRichMessageMedia struct {
	ID    string                   `json:"id"`
	Media inputRichMessagePhotoRef `json:"media"`
}

type inputRichMessagePhotoRef struct {
	Type  string `json:"type"`
	Media string `json:"media"`
}

type telegramRawCaller interface {
	Raw(method string, payload any) ([]byte, error)
}

type telegramReplyParameters struct {
	MessageID                int  `json:"message_id"`
	AllowSendingWithoutReply bool `json:"allow_sending_without_reply,omitempty"`
}

type telegramSendRichMessagePayload struct {
	ChatID          int64                    `json:"chat_id"`
	MessageThreadID int64                    `json:"message_thread_id,omitempty"`
	RichMessage     inputRichMessage         `json:"rich_message"`
	ReplyParameters *telegramReplyParameters `json:"reply_parameters,omitempty"`
}

func sendTelegramRichMessage(raw telegramRawCaller, chatID int64, replyToMessageID int, rich inputRichMessage) (*tb.Message, error) {
	return sendTelegramRichMessageWithOptions(raw, chatID, replyToMessageID, rich, telegramRichSendOptions{})
}

type telegramRichSendOptions struct {
	ThreadID          int64
	AllowWithoutReply bool
}

func sendTelegramRichMessageWithOptions(raw telegramRawCaller, chatID int64, replyToMessageID int, rich inputRichMessage, opts telegramRichSendOptions) (*tb.Message, error) {
	payload := telegramSendRichMessagePayload{
		ChatID:          chatID,
		MessageThreadID: opts.ThreadID,
		RichMessage:     rich,
	}
	if replyToMessageID != 0 {
		payload.ReplyParameters = &telegramReplyParameters{MessageID: replyToMessageID, AllowSendingWithoutReply: opts.AllowWithoutReply}
	}

	body, err := raw.Raw(telegramSendRichMessageMethod, payload)
	if err != nil {
		return nil, err
	}
	return unwrapTelegramResult(body)
}

func unwrapTelegramResult(body []byte) (*tb.Message, error) {
	var response struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(response.Result))
	if trimmed == "" || strings.EqualFold(trimmed, "null") {
		return nil, errTelegramRichMissingResult
	}

	var message tb.Message
	if err := json.Unmarshal(response.Result, &message); err != nil {
		return nil, err
	}
	return &message, nil
}
