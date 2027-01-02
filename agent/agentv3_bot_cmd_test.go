package agentv3

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"sync"
	"sync/atomic"
	"testing"

	"csust-got/config"
	"csust-got/orm"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v4"
)

func newBotCmdTestFixture(t *testing.T) (*TurnContext, *[]string, *sync.Mutex) {
	t.Helper()
	setupReplySessionRedis(t)

	var mu sync.Mutex
	var telegramCalls []string
	var nextID atomic.Int32
	nextID.Store(776)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		telegramCalls = append(telegramCalls, path.Base(r.URL.Path))
		mu.Unlock()
		id := nextID.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"chat":{"id":-100,"type":"supergroup"},"from":{"id":999,"is_bot":true,"username":"test_bot"}}}`, id)
	}))
	t.Cleanup(server.Close)

	bot, err := tb.NewBot(tb.Settings{
		URL:     server.URL,
		Token:   "123:test",
		Offline: true,
		Client:  server.Client(),
	})
	require.NoError(t, err)
	bot.Me = &tb.User{ID: 999, Username: "test_bot"}

	oldBot := config.BotConfig.Bot
	config.BotConfig.Bot = bot
	t.Cleanup(func() { config.BotConfig.Bot = oldBot })

	tc := &TurnContext{
		Bot:    bot,
		ChatID: -100,
		Message: &tb.Message{
			ID:     42,
			Text:   "/chat 帮我查一下状态",
			Chat:   &tb.Chat{ID: -100, Type: tb.ChatSuperGroup},
			Sender: &tb.User{ID: 1001, Username: "alice"},
		},
	}
	return tc, &telegramCalls, &mu
}

func TestBotSlashCommandCapturesTextAndRespectsAllowlist(t *testing.T) {
	tc, calls, mu := newBotCmdTestFixture(t)
	ctx := WithTurnContext(t.Context(), tc)

	out := runBotSlashCommand(ctx, "", botCommand{args: []string{"info"}})
	assert.Contains(t, out, "----- Bot Info -----")
	assert.Contains(t, out, "test_bot")
	mu.Lock()
	assert.Empty(t, *calls, "text replies must stay out of the Telegram chat")
	mu.Unlock()

	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{args: []string{"shutdown"}}), "unknown command")
	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{args: []string{"ban", "123"}}), "unknown command")
	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{}), "missing command name")
}

func TestBotSlashCommandRunsAsRequesterAndBlocksPack(t *testing.T) {
	tc, calls, mu := newBotCmdTestFixture(t)
	ctx := WithTurnContext(t.Context(), tc)

	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{args: []string{"setiwant", "pack"}}), "not allowed")
	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{args: []string{"setiwant", "p=true"}}), "not allowed")
	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{args: []string{"setiwant", "pf=zip"}}), "not allowed")
	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{args: []string{"setiwant", "f=png pack"}}), "not allowed")
	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{args: []string{"setiwant", "f=png\tpack"}}), "not allowed")
	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{args: []string{"setiwant", "f=png\npf=zip"}}), "not allowed")
	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{args: []string{"iwant", "pack"}}), "not allowed")
	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{args: []string{"iwant", "555 pack"}}), "not allowed")

	setOut := runBotSlashCommand(ctx, "", botCommand{args: []string{"setiwant", "f=png"}})
	assert.Contains(t, setOut, "iwant config set")
	saved, err := orm.GetIWantConfig(1001)
	require.NoError(t, err)
	assert.Equal(t, "png", saved["format"])
	assert.Empty(t, saved["pack"])

	showOut := runBotSlashCommand(ctx, "", botCommand{args: []string{"setiwant", "~show"}})
	assert.Contains(t, showOut, "iwant config:")
	assert.Contains(t, showOut, "png")

	mu.Lock()
	assert.Empty(t, *calls)
	mu.Unlock()
}

func TestBotSlashCommandIwantByMessageIDOverridesSavedPackAndSendsMedia(t *testing.T) {
	tc, calls, mu := newBotCmdTestFixture(t)
	ctx := WithTurnContext(t.Context(), tc)

	require.NoError(t, orm.SetIWantConfig(1001, map[string]string{"pack": "true"}))
	require.NoError(t, orm.SetMessage(&tb.Message{
		ID:      555,
		Chat:    &tb.Chat{ID: -100, Type: tb.ChatSuperGroup},
		Sender:  &tb.User{ID: 2002, Username: "bob"},
		Sticker: &tb.Sticker{File: tb.File{FileID: "sticker-file-id"}, SetName: "demo_pack", Emoji: "😀"},
	}))

	old := botSlashCommands["iwant"]
	t.Cleanup(func() { botSlashCommands["iwant"] = old })
	var seenText string
	var seenReplyStickerID string
	var seenSenderID int64
	botSlashCommands["iwant"] = func(c tb.Context) error {
		seenText = c.Message().Text
		seenSenderID = c.Sender().ID
		if c.Message().ReplyTo != nil && c.Message().ReplyTo.Sticker != nil {
			seenReplyStickerID = c.Message().ReplyTo.Sticker.FileID
		}
		return c.Reply(&tb.Document{File: tb.File{FileID: "doc-1"}, FileName: "demo.webp"})
	}

	out := runBotSlashCommand(ctx, "", botCommand{args: []string{"iwant", "555 f=webp"}})
	assert.Contains(t, out, "Media was sent directly to the chat")
	assert.Equal(t, "/iwant f=webp !pack", seenText)
	assert.Equal(t, "sticker-file-id", seenReplyStickerID)
	assert.Equal(t, int64(1001), seenSenderID)
	mu.Lock()
	assert.Equal(t, []string{"sendDocument"}, *calls)
	mu.Unlock()
	media := tc.botCmdDeliveredMedia()
	require.Len(t, media, 1)
	assert.Equal(t, 777, media[0].ID)
	assert.False(t, tc.answer.begun(), "bot cmd media must not prematurely mark final answer as begun")

	missingOut := runBotSlashCommand(ctx, "", botCommand{args: []string{"iwant", "99999"}})
	assert.Contains(t, missingOut, "message not found")
}

func TestBotSlashCommandGetVoiceErrorReturnsTextWithoutErrorAudio(t *testing.T) {
	tc, calls, mu := newBotCmdTestFixture(t)
	ctx := WithTurnContext(t.Context(), tc)

	oldEnable := config.BotConfig.Enable
	oldErrAudio := config.BotConfig.ErrAudioUrl
	config.BotConfig.Enable = true
	config.BotConfig.ErrAudioUrl = "https://example.invalid/error.ogg"
	t.Cleanup(func() {
		config.BotConfig.Enable = oldEnable
		config.BotConfig.ErrAudioUrl = oldErrAudio
	})

	out := runBotSlashCommand(ctx, "", botCommand{args: []string{"getvoice", "nonexistent_query_xyz"}})
	assert.Equal(t, "未找到匹配的语音", out)
	mu.Lock()
	assert.Empty(t, *calls, "getvoice miss via bot cmd must not send error audio")
	mu.Unlock()
}

func TestBotSlashCommandGuardsBackgroundPanicAndPerTurnLimit(t *testing.T) {
	tc, _, _ := newBotCmdTestFixture(t)
	bgTC := &TurnContext{Bot: tc.Bot, ChatID: tc.ChatID, Message: tc.Message, Background: true}
	assert.Contains(t, runBotSlashCommand(WithTurnContext(t.Context(), bgTC), "", botCommand{args: []string{"info"}}), "background")

	old := botSlashCommands["info"]
	t.Cleanup(func() { botSlashCommands["info"] = old })
	botSlashCommands["info"] = func(tb.Context) error { panic("boom") }

	ctx := WithTurnContext(t.Context(), tc)
	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{args: []string{"info"}}), "internal error")

	botSlashCommands["info"] = func(c tb.Context) error { return c.Reply("ok") }
	for range maxBotSlashCommandsPerTurn - 1 {
		assert.Equal(t, "ok", runBotSlashCommand(ctx, "", botCommand{args: []string{"info"}}))
	}
	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{args: []string{"info"}}), "per-turn command limit")
}

func TestBotCmdSkillIncludesCronGuidanceOnlyWhenEnabled(t *testing.T) {
	withoutCron := agentV3BotCmdSkill(&config.AgentV3Config{})
	assert.NotContains(t, withoutCron.Content, "cron delegate")

	withCron := agentV3BotCmdSkill(&config.AgentV3Config{
		Cron: config.AgentV3CronConfig{RunnerAgent: "cron-runner"},
	})
	assert.Contains(t, withCron.Content, "cron delegate")
}

func TestBotSlashCommandMediaRegisteredInSessionReceiptAndSaved(t *testing.T) {
	f := newAgentSessionFixture(t)
	cfg := &config.AgentConfig{Name: "bot-cmd-media", ContextMode: "reply_chain"}
	compiled := f.compile(t, cfg, &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("已发送", nil)}}})

	tc := &TurnContext{Bot: f.bot, BotUser: f.bot.Me, Message: sessionMessage(10, 7, 0, "发语音"), ChatID: -100, Config: cfg}
	ctx := WithTurnContext(t.Context(), tc)
	setupAgentV3SessionTurn(tc)
	defer closeAgentV3SessionTurn(tc)

	oldVoice := botSlashCommands["getvoice"]
	oldIWant := botSlashCommands[botCmdIWant]
	t.Cleanup(func() {
		botSlashCommands["getvoice"] = oldVoice
		botSlashCommands[botCmdIWant] = oldIWant
	})
	botSlashCommands["getvoice"] = func(c tb.Context) error {
		return c.Send(&tb.Voice{File: tb.File{FileID: "voice-1"}, Caption: "voice"})
	}
	botSlashCommands[botCmdIWant] = func(c tb.Context) error {
		return c.Reply(&tb.Document{File: tb.File{FileID: "doc-1"}, FileName: "sticker.png"})
	}

	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{args: []string{"getvoice"}}), "Media was sent directly")
	assert.Contains(t, runBotSlashCommand(ctx, "", botCommand{args: []string{"iwant"}}), "Media was sent directly")
	media := tc.botCmdDeliveredMedia()
	require.Len(t, media, 2)
	assert.Equal(t, []int{1001, 1002}, []int{media[0].ID, media[1].ID})

	messages, err := prepareAgentV3Turn(ctx, compiled, tc, nil)
	require.NoError(t, err)
	_, err = compiled.Agent.Generate(WithSessionCapture(ctx, tc.Session.capture), messages)
	require.NoError(t, err)

	answerMsg := &tb.Message{
		ID:     1003,
		Chat:   tc.Message.Chat,
		Sender: tc.BotUser,
		Text:   "已发送",
	}
	delivery := telegramResponseResult{response: "已发送", sent: answerMsg, deliveredAll: []*tb.Message{answerMsg}}
	visible := commitAgentV3Delivery(tc, delivery, delivery.response)
	saveAgentV3Delivery(ctx, f.bot.NewContext(tb.Update{Message: tc.Message}), tc, delivery.deliveredAll, answerMsg, visible)

	primaryNode := f.node(t, 1003)
	require.Equal(t, []int{1003, 1001, 1002}, primaryNode.ReplyMessageIDs)
	require.Equal(t, primaryNode.Ref, f.node(t, 1001).Ref)
	require.Equal(t, primaryNode.Ref, f.node(t, 1002).Ref)

	for _, id := range []int{1001, 1002} {
		savedMsg, getErr := orm.GetMessageContext(t.Context(), tc.ChatID, id)
		require.NoError(t, getErr)
		require.NotNil(t, savedMsg)
		require.NotNil(t, savedMsg.ReplyTo)
		assert.Equal(t, tc.Message.ID, savedMsg.ReplyTo.ID)
	}
}
