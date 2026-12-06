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
		name     string
		mode     string
		wantErr  error
		wantRich bool
	}{
		{name: "stream content error before edit", mode: "stream", wantErr: errRetryStubUpstream500},
		{name: "finalize edit failure", mode: "finalize_edit"},
		{name: "finalize rich send failure", mode: "finalize_rich", wantErr: errTelegramRichRawTestFailure, wantRich: true},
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
				richEnabled:    tt.wantRich,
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
			case "finalize_rich":
				sp.rawCaller = &stubTelegramRawCaller{err: errTelegramRichRawTestFailure}
				authorizeRichMessageForFinal(t, sp.tc)
				sp.processChunk(newClearStreamOutputMessage())
				sp.processChunk(schema.AssistantMessage(mustTelegramRichEnvelope("# rich final"), nil))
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

func TestUpdateMessageSuppressesCompleteRichEnvelopeUntilFinalize(t *testing.T) {
	const rawMarkdown = "# Title\n\n**Body**"

	bot, err := tb.NewBot(tb.Settings{Token: "test-token", Offline: true})
	require.NoError(t, err)
	raw := &stubTelegramRawCaller{body: []byte(`{"result":{"message_id":7,"chat":{"id":100}}}`)}
	tc := &TurnContext{}
	sp := &streamProcessor{
		ctx:         t.Context(),
		tbCtx:       &mockStreamingContext{bot: bot},
		format:      &config.AgentOutputConfig{Format: "markdown", Payload: "markdown-block"},
		richEnabled: true,
		rawCaller:   raw,
		tc:          tc,
	}
	sp.processChunk(schema.AssistantMessage(mustTelegramRichEnvelope(rawMarkdown), nil))
	sp.updateMessage()

	assert.Empty(t, raw.method)
	assert.Nil(t, raw.payload)
	assert.Equal(t, int64(0), tc.lastEditAt.Load())
}

func TestRichDeliveryFormattingAndFallback(t *testing.T) {
	const rawMarkdown = "# Title\n\n**Body**"
	const wantFallback = "Title\n\nBody"

	for _, streaming := range []bool{false, true} {
		for _, mode := range []string{"rich_ok", "plain_markdown", "rich_fail"} {
			t.Run(mode+"/stream="+map[bool]string{false: "false", true: "true"}[streaming], func(t *testing.T) {
				bot, err := tb.NewBot(tb.Settings{Token: "test-token", Offline: true})
				require.NoError(t, err)
				cfg := withBotConfig(t, nil)
				cfg.Bot = bot
				raw := &stubTelegramRawCaller{body: []byte(`{"result":{"message_id":8,"chat":{"id":100}}}`)}
				if mode == "rich_fail" {
					raw.err = errTelegramRichRawTestFailure
				}
				input := rawMarkdown
				if mode != "plain_markdown" {
					input = mustTelegramRichEnvelope(rawMarkdown)
				}
				format := &config.AgentOutputConfig{Format: "markdown", Payload: "markdown-block"}
				placeholder := &tb.Message{ID: 7, Chat: &tb.Chat{ID: 100}}

				var visible string
				var sentMsg *tb.Message
				var tc *TurnContext
				if streaming {
					tc = &TurnContext{}
					authorizeRichMessageForFinal(t, tc)
					sp := &streamProcessor{
						ctx:            t.Context(),
						tbCtx:          &mockStreamingContext{bot: bot},
						format:         format,
						richEnabled:    true,
						rawCaller:      raw,
						placeholderMsg: placeholder,
						tc:             tc,
					}
					if mode == "plain_markdown" {
						sp.placeholderMsg = nil
					}
					sp.processChunk(schema.AssistantMessage(input, nil))
					visible, _, sentMsg, err = sp.finalize()
				} else {
					sentMsg, visible, err = nonStreamResponseWithCaller(raw, &mockStreamingContext{bot: bot}, input, "", format, placeholder, true, true)
				}

				switch mode {
				case "rich_ok":
					require.NoError(t, err)
					assert.Equal(t, wantFallback, visible)
					require.NotNil(t, sentMsg)
					assert.Equal(t, 8, sentMsg.ID)
					assert.Equal(t, telegramSendRichMessageMethod, raw.method)
					payload := raw.payload.(telegramSendRichMessagePayload)
					assert.Equal(t, rawMarkdown, payload.RichMessage.Markdown)
					assert.NotContains(t, payload.RichMessage.Markdown, "```")
				case "plain_markdown":
					assert.Equal(t, rawMarkdown, visible)
					assert.Empty(t, raw.method)
					assert.Nil(t, raw.payload)
				case "rich_fail":
					require.ErrorIs(t, err, errTelegramRichRawTestFailure)
					assert.Equal(t, wantFallback, visible)
					assert.Equal(t, placeholder, sentMsg)
					assert.Equal(t, telegramSendRichMessageMethod, raw.method)
					if tc != nil {
						assert.NotZero(t, tc.lastEditAt.Load())
						assert.False(t, tc.finalized.Load())
					}
				}
			})
		}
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

func authorizeRichMessageForFinal(t *testing.T, tc *TurnContext) {
	t.Helper()
	old := config.BotConfig
	config.BotConfig = &config.Config{AgentV3: &config.AgentV3Config{Enable: true}}
	t.Cleanup(func() { config.BotConfig = old })
	tc.Config = richAgentV3ChatConfig()
	tc.V3 = &AgentV3TurnState{}
	tc.markSkillLoaded("rich-message")
}
