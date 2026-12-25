package agentv3

import (
	"testing"
	"time"

	"csust-got/config"
	"csust-got/log"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
)

func TestGetEditInterval(t *testing.T) {
	tests := []struct {
		name   string
		format *config.AgentOutputConfig
		want   time.Duration
	}{
		{
			name:   "empty defaults to one second",
			format: &config.AgentOutputConfig{},
			want:   time.Second,
		},
		{
			name: "invalid duration defaults to one second",
			format: &config.AgentOutputConfig{
				EditInterval: "not-a-duration",
			},
			want: time.Second,
		},
		{
			name: "custom duration is respected",
			format: &config.AgentOutputConfig{
				EditInterval: "2.5s",
			},
			want: 2500 * time.Millisecond,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, getEditInterval(tt.format))
		})
	}
}

func TestUnquoteJSONString(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "plain text unchanged",
			input: "hello world",
			want:  "hello world",
		},
		{
			name:  "json quoted single char",
			input: `"用"`,
			want:  "用",
		},
		{
			name:  "json quoted with escaped newline",
			input: `"\n"`,
			want:  "\n",
		},
		{
			name:  "json quoted text with escapes",
			input: `"用户在对话\n中提到"`,
			want:  "用户在对话\n中提到",
		},
		{
			name:  "empty json string",
			input: `""`,
			want:  "",
		},
		{
			name:  "already unquoted text",
			input: "用户在对话中提到",
			want:  "用户在对话中提到",
		},
		{
			name:  "single quote char not treated as json",
			input: `"`,
			want:  `"`,
		},
		{
			name:  "invalid json string passthrough",
			input: `"unterminated`,
			want:  `"unterminated`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, unquoteJSONString(tt.input))
		})
	}
}

func TestProcessChunkClearsAccumulatedOutputOnToolBoundary(t *testing.T) {
	sp := &streamProcessor{}

	sp.processChunk(&schema.Message{Role: schema.Assistant, Content: "搜索今日金价。\n\n"})
	assert.Equal(t, "搜索今日金价。\n\n", sp.getResponse())

	sp.processChunk(&schema.Message{Extra: map[string]any{"csust-got:clear-stream-output": true}})
	assert.Empty(t, sp.getResponse())

	sp.processChunk(&schema.Message{Role: schema.Assistant, Content: "已获取到今日金价。"})
	assert.Equal(t, "已获取到今日金价。", sp.getResponse())
}

func TestStreamProcessorReturnsEmptyResponseAfterClearThenError(t *testing.T) {
	bot, err := tb.NewBot(tb.Settings{Token: "test-token", Offline: true})
	require.NoError(t, err)
	sr, sw := schema.Pipe[*schema.Message](3)
	go func() {
		defer sw.Close()
		sw.Send(schema.AssistantMessage("partial", nil), nil)
		sw.Send(newClearStreamOutputMessage(), nil)
		sw.Send(nil, errRetryStubUpstream500)
	}()
	sp := &streamProcessor{
		ctx:            t.Context(),
		tbCtx:          &mockStreamingContext{bot: bot},
		reader:         sr,
		format:         &config.AgentOutputConfig{},
		editInterval:   time.Hour,
		placeholderMsg: &tb.Message{ID: 7, Chat: &tb.Chat{ID: 100}},
		done:           make(chan struct{}),
	}

	response, reasoning, sentMsg, err := sp.process(sp.placeholderMsg)

	assert.ErrorIs(t, err, errRetryStubUpstream500)
	assert.Empty(t, response)
	assert.Empty(t, reasoning)
	assert.Nil(t, sentMsg)
	assert.Nil(t, sp.placeholderMsg)
}

func TestStreamPostClearErrorsDeleteOldPlaceholder(t *testing.T) {
	tests := []struct {
		name    string
		mode    string
		wantErr error
	}{
		{name: "stream content error before edit", mode: "stream", wantErr: errRetryStubUpstream500},
		{name: "finalize edit failure", mode: "finalize_edit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bot, err := tb.NewBot(tb.Settings{Token: "test-token", Offline: true})
			require.NoError(t, err)
			cfg := withBotConfig(t, nil)
			cfg.Bot = bot
			log.InitLogger()
			placeholder := &tb.Message{ID: 7, Chat: &tb.Chat{ID: 100}}
			sp := &streamProcessor{
				ctx:            t.Context(),
				tbCtx:          &mockStreamingContext{bot: bot, chat: &tb.Chat{ID: 100}},
				format:         &config.AgentOutputConfig{},
				editInterval:   time.Hour,
				placeholderMsg: placeholder,
				tc:             &TurnContext{},
				done:           make(chan struct{}),
			}
			var response, reasoning string
			var sentMsg *tb.Message
			switch tt.mode {
			case "stream":
				sr, sw := schema.Pipe[*schema.Message](3)
				go func() {
					defer sw.Close()
					sw.Send(newClearStreamOutputMessage(), nil)
					sw.Send(schema.AssistantMessage("new partial before next tick", nil), nil)
					sw.Send(nil, errRetryStubUpstream500)
				}()
				sp.reader = sr
				response, reasoning, sentMsg, err = sp.process(sp.placeholderMsg)
			case "finalize_edit":
				sp.processChunk(newClearStreamOutputMessage())
				sp.processChunk(schema.AssistantMessage("new final before edit failure", nil))
				response, reasoning, sentMsg, err = sp.finalize()

			}
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			} else {
				require.Error(t, err)
			}
			assert.Empty(t, response)
			assert.Empty(t, reasoning)
			assert.Nil(t, sentMsg)
			assert.Nil(t, sp.placeholderMsg)
		})
	}
}

type mockStreamingContext struct {
	tb.Context
	bot  *tb.Bot
	chat *tb.Chat
}

func (m *mockStreamingContext) Bot() *tb.Bot {
	return m.bot
}

func (m *mockStreamingContext) Message() *tb.Message {
	return nil
}

func (m *mockStreamingContext) Chat() *tb.Chat {
	if m.chat != nil {
		return m.chat
	}
	return &tb.Chat{ID: 100}
}
