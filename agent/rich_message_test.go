package agentv3

import (
	"encoding/json"
	"errors"
	"testing"

	"csust-got/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errTelegramRichRawTestFailure = errors.New("raw failed")

func TestSplitOutputWithReasonMatchesExistingThinkBehavior(t *testing.T) {
	useNative := true
	noNative := false

	tests := []struct {
		name         string
		text         string
		nativeReason string
		format       *config.AgentOutputConfig
		want         outputParts
	}{
		{
			name:         "native reasoning uses protocol field",
			text:         "answer",
			nativeReason: "native reason",
			format:       &config.AgentOutputConfig{UseNativeReasoning: &useNative},
			want:         outputParts{reason: "native reason", payload: "answer"},
		},
		{
			name:   "think tag is split when native reasoning disabled",
			text:   "<think>reason</think>answer",
			format: &config.AgentOutputConfig{UseNativeReasoning: &noNative},
			want:   outputParts{reason: "reason", payload: "answer"},
		},
		{
			name:   "plain payload has no reason",
			text:   "answer",
			format: &config.AgentOutputConfig{UseNativeReasoning: &noNative},
			want:   outputParts{payload: "answer"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, splitOutputWithReason(tt.text, tt.nativeReason, tt.format))
		})
	}
}

func TestSendTelegramRichMessageUsesRawMethodAndPayload(t *testing.T) {
	raw := &stubTelegramRawCaller{body: []byte(`{"result":{"message_id":123,"chat":{"id":456}}}`)}

	message, err := sendTelegramRichMessage(raw, 456, 99, inputRichMessage{Markdown: "**hello**"})

	require.NoError(t, err)
	assert.Equal(t, 123, message.ID)
	assert.Equal(t, telegramSendRichMessageMethod, raw.method)
	require.IsType(t, telegramSendRichMessagePayload{}, raw.payload)
	payload := raw.payload.(telegramSendRichMessagePayload)
	assert.Equal(t, int64(456), payload.ChatID)
	assert.Equal(t, "**hello**", payload.RichMessage.Markdown)
	require.NotNil(t, payload.ReplyParameters)
	assert.Equal(t, 99, payload.ReplyParameters.MessageID)
	assert.Zero(t, payload.MessageThreadID)
	assert.False(t, payload.ReplyParameters.AllowSendingWithoutReply)
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "message_thread_id")
	assert.NotContains(t, string(encoded), "allow_sending_without_reply")
}

func TestSendTelegramRichMessageCronOptions(t *testing.T) {
	raw := &stubTelegramRawCaller{body: []byte(`{"result":{"message_id":123}}`)}
	_, err := sendTelegramRichMessageWithOptions(raw, -100, 50, inputRichMessage{Markdown: "**body**"}, telegramRichSendOptions{ThreadID: 77, AllowWithoutReply: true})
	require.NoError(t, err)
	encoded, err := json.Marshal(raw.payload)
	require.NoError(t, err)
	assert.JSONEq(t, `{"chat_id":-100,"message_thread_id":77,"rich_message":{"markdown":"**body**"},"reply_parameters":{"message_id":50,"allow_sending_without_reply":true}}`, string(encoded))
}

func TestTelegramRichRawFailureIsReturned(t *testing.T) {
	raw := &stubTelegramRawCaller{err: errTelegramRichRawTestFailure}

	message, err := sendTelegramRichMessage(raw, 1, 0, inputRichMessage{Markdown: "hello"})

	assert.ErrorIs(t, err, errTelegramRichRawTestFailure)
	assert.Nil(t, message)
}

type stubTelegramRawCaller struct {
	method  string
	payload any
	body    []byte
	err     error
}

func (s *stubTelegramRawCaller) Raw(method string, payload any) ([]byte, error) {
	s.method = method
	s.payload = payload
	if s.err != nil {
		return nil, s.err
	}
	return s.body, nil
}
