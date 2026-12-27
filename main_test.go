package main

import (
	"csust-got/config"
	"csust-got/log"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/samber/lo"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	. "gopkg.in/telebot.v4"
)

type mainTestContext struct {
	Context
	msg    *Message
	chat   *Chat
	bot    API
	update Update
}

func (m *mainTestContext) Message() *Message { return m.msg }
func (m *mainTestContext) Chat() *Chat {
	if m.chat != nil {
		return m.chat
	}
	if m.msg != nil {
		return m.msg.Chat
	}
	return nil
}
func (m *mainTestContext) Sender() *User {
	if m.msg != nil {
		return m.msg.Sender
	}
	return nil
}
func (m *mainTestContext) Bot() API       { return m.bot }
func (m *mainTestContext) Update() Update { return m.update }

func TestIsAllowedMessageCommand(t *testing.T) {
	tests := []struct {
		name    string
		text    string
		allowed []string
		want    bool
	}{
		{
			name:    "allows info during shutdown",
			text:    "/info",
			allowed: []string{"boot", "info"},
			want:    true,
		},
		{
			name:    "allows boot during shutdown",
			text:    "/boot",
			allowed: []string{"boot", "info"},
			want:    true,
		},
		{
			name:    "does not allow other shutdown commands",
			text:    "/hello",
			allowed: []string{"boot", "info"},
		},
		{
			name:    "allows info during mc dead",
			text:    "/info",
			allowed: []string{"reburn", "info"},
			want:    true,
		},
		{
			name:    "allows reburn during mc dead",
			text:    "/reburn",
			allowed: []string{"reburn", "info"},
			want:    true,
		},
		{
			name:    "supports bot username suffix",
			text:    "/info@csust_got_bot",
			allowed: []string{"boot", "info"},
			want:    true,
		},
		{
			name:    "ignores ordinary text",
			text:    "info",
			allowed: []string{"boot", "info"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := &Message{Text: tt.text}
			require.Equal(t, tt.want, isAllowedMessageCommand(msg, tt.allowed...))
		})
	}
}

func TestIsAllowedMcDeadCommand(t *testing.T) {
	tests := []struct {
		name      string
		command   string
		shutdown  bool
		wantAllow bool
	}{
		{
			name:      "allows info",
			command:   "info",
			wantAllow: true,
		},
		{
			name:      "allows reburn",
			command:   "reburn",
			wantAllow: true,
		},
		{
			name:      "allows boot when shutdown is the first recovery step",
			command:   "boot",
			shutdown:  true,
			wantAllow: true,
		},
		{
			name:    "blocks boot when only mc dead",
			command: "boot",
		},
		{
			name:    "blocks unrelated commands",
			command: "hello",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.wantAllow, isAllowedMcDeadCommand(tt.command, tt.shutdown))
		})
	}
}

func TestCustomHandler_EnabledGlobalWhitelistRejectsUnlistedAgent(t *testing.T) {
	originalConfig := config.BotConfig
	originalRegexHandlers := regexHandlers
	restoreLogger := zap.ReplaceGlobals(zap.NewNop())
	t.Cleanup(func() {
		config.BotConfig = originalConfig
		regexHandlers = originalRegexHandlers
		restoreLogger()
	})

	config.BotConfig = config.NewBotConfig()
	config.BotConfig.AgentV3.Enable = true
	config.BotConfig.WhiteListConfig.Enabled = true
	config.BotConfig.WhiteListConfig.Chats = []int64{300}
	*config.BotConfig.Agents = config.AgentV3Configs{
		&config.AgentConfig{
			Name:    "uncompiled-agent",
			Agent:   &config.AgentOptions{Enable: true},
			Trigger: []*config.AgentTrigger{{Reply: true}},
		},
	}
	regexHandlers = nil

	ctx := &mainTestContext{
		msg: &Message{
			Text:   "hello",
			Chat:   &Chat{ID: 200},
			Sender: &User{ID: 100},
			ReplyTo: &Message{
				Sender: &User{Username: "test_bot"},
			},
		},
		bot: &Bot{Me: &User{Username: "test_bot"}},
	}

	require.NotPanics(t, func() {
		require.NoError(t, customHandler(ctx))
	}, "unlisted agent must be rejected before dispatch")
}

func TestShouldStoreMessageIncludesMediaWithoutText(t *testing.T) {
	tests := []struct {
		name string
		msg  *Message
		want bool
	}{
		{name: "nil"},
		{name: "empty", msg: &Message{}},
		{name: "text", msg: &Message{Text: "hello"}, want: true},
		{name: "caption", msg: &Message{Caption: "caption"}, want: true},
		{name: "photo", msg: &Message{Photo: &Photo{}}, want: true},
		{name: "sticker", msg: &Message{Sticker: &Sticker{}}, want: true},
		{name: "document", msg: &Message{Document: &Document{}}, want: true},
		{name: "voice", msg: &Message{Voice: &Voice{}}, want: true},
		{name: "audio", msg: &Message{Audio: &Audio{}}, want: true},
		{name: "video", msg: &Message{Video: &Video{}}, want: true},
		{name: "video_note", msg: &Message{VideoNote: &VideoNote{}}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, shouldStoreMessage(tt.msg))
		})
	}
}

func TestCustomHandlerReplyToNilSenderDoesNotPanic(t *testing.T) {
	originalConfig := config.BotConfig
	originalRegexHandlers := regexHandlers
	t.Cleanup(func() {
		config.BotConfig = originalConfig
		regexHandlers = originalRegexHandlers
	})

	config.BotConfig = config.NewBotConfig()
	regexHandlers = nil

	ctx := &mainTestContext{
		msg: &Message{
			Text:    "replying to channel post",
			Chat:    &Chat{ID: 200},
			Sender:  &User{ID: 100},
			ReplyTo: &Message{ID: 10},
		},
		bot: &Bot{Me: &User{Username: "test_bot"}},
	}

	require.NotPanics(t, func() {
		require.NoError(t, customHandler(ctx))
	})
}

func TestMcMiddlewareSkipsNilMessageAndEditedUpdates(t *testing.T) {
	originalConfig := config.BotConfig
	t.Cleanup(func() { config.BotConfig = originalConfig })

	config.BotConfig = config.NewBotConfig()
	config.BotConfig.McConfig.Mc2Dead = 3

	called := 0
	mw := mcMiddleware(func(Context) error {
		called++
		return nil
	})

	require.NoError(t, mw(&mainTestContext{
		chat: &Chat{ID: -100, Type: ChatSuperGroup},
		msg:  nil,
	}))
	require.Equal(t, 1, called)

	editedMsg := &Message{
		Chat:     &Chat{ID: -100, Type: ChatSuperGroup},
		Text:     "edited",
		LastEdit: 100,
	}
	require.NoError(t, mw(&mainTestContext{
		msg:    editedMsg,
		update: Update{EditedMessage: editedMsg},
	}))
	require.Equal(t, 2, called)
}

func TestStartupLogsConfigDiagnosticsAfterInitLogger(t *testing.T) {
	originalConfig, originalGlobal := config.BotConfig, zap.L()
	t.Cleanup(func() {
		config.BotConfig = originalConfig
		zap.ReplaceGlobals(originalGlobal)
		viper.Reset()
	})
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(configFile, []byte("token: startup-token\nredis:\n  addr: localhost:6379\nlog:\n  max_size_mbb: 5\nagent_v3:\n  model:\n    prompt_limit: 10\n"), 0o644))

	zap.ReplaceGlobals(zap.NewNop())
	config.InitConfig(configFile, "BOT_STARTUP_TEST")
	require.Equal(t, []config.Diagnostic{
		{Path: "log.max_size_mbb", Kind: config.DiagnosticUnknownKey},
		{Path: "agent_v3.model.prompt_limit", Kind: config.DiagnosticUnimplementedKey},
	}, config.Diagnostics())

	log.InitLogger()
	t.Cleanup(log.Close)
	core, logs := observer.New(zap.WarnLevel)
	zap.ReplaceGlobals(zap.L().WithOptions(zap.WrapCore(func(c zapcore.Core) zapcore.Core { return zapcore.NewTee(c, core) })))
	config.LogDiagnostics()

	paths := func(msg string) []string {
		return lo.Map(logs.FilterMessage(msg).All(), func(e observer.LoggedEntry, _ int) string {
			return e.ContextMap()["path"].(string)
		})
	}
	require.Equal(t, []string{"log.max_size_mbb"}, paths("unknown config key"))
	require.Equal(t, []string{"agent_v3.model.prompt_limit"}, paths("config key is read but not implemented"))
}

func TestMediaEventHandlersAndTriggerFiltering(t *testing.T) {
	originalConfig := config.BotConfig
	originalRegexHandlers := regexHandlers
	restoreLogger := zap.ReplaceGlobals(zap.NewNop())
	t.Cleanup(func() {
		config.BotConfig = originalConfig
		regexHandlers = originalRegexHandlers
		restoreLogger()
	})

	config.BotConfig = config.NewBotConfig()
	config.BotConfig.AgentV3.Enable = true
	*config.BotConfig.Agents = config.AgentV3Configs{{
		Name:    "media-agent",
		Agent:   &config.AgentOptions{Enable: true},
		Trigger: []*config.AgentTrigger{{Command: "chat"}, {Reply: true}},
	}}

	regexCalls := 0
	regexHandlers = []struct {
		Regex *regexp.Regexp
		Func  func(Context) error
	}{
		{Regex: regexp.MustCompile(".*"), Func: func(Context) error {
			regexCalls++
			return nil
		}},
	}

	bot, err := NewBot(Settings{Token: "test-token", Offline: true, Synchronous: true})
	require.NoError(t, err)
	bot.Me = &User{ID: 1, Username: "test_bot", IsBot: true}
	registerEventHandler(bot)

	t.Run("pure media without caption never triggers regex or reply", func(t *testing.T) {
		mediaUpdates := []Update{
			{ID: 1, Message: &Message{ID: 1, Chat: &Chat{ID: -1}, Sender: &User{ID: 2}, Voice: &Voice{File: File{FileID: "v1"}}}},
			{ID: 2, Message: &Message{ID: 2, Chat: &Chat{ID: -1}, Sender: &User{ID: 2}, Audio: &Audio{File: File{FileID: "a1"}}}},
			{ID: 3, Message: &Message{ID: 3, Chat: &Chat{ID: -1}, Sender: &User{ID: 2}, Video: &Video{File: File{FileID: "vid1"}}}},
			{ID: 4, Message: &Message{ID: 4, Chat: &Chat{ID: -1}, Sender: &User{ID: 2}, VideoNote: &VideoNote{File: File{FileID: "vn1"}}}},
			{ID: 5, Message: &Message{ID: 5, Chat: &Chat{ID: -1}, Sender: &User{ID: 2}, Document: &Document{File: File{FileID: "d1"}}}},
			{ID: 6, Message: &Message{
				ID: 6, Chat: &Chat{ID: -1}, Sender: &User{ID: 2},
				Voice:   &Voice{File: File{FileID: "v2"}},
				ReplyTo: &Message{ID: 1, Sender: &User{ID: 1, Username: "test_bot"}},
			}},
		}
		for _, upd := range mediaUpdates {
			bot.ProcessUpdate(upd)
		}
		require.Equal(t, 0, regexCalls)
	})

	t.Run("media with regex caption routes through customHandler", func(t *testing.T) {
		for _, upd := range []Update{
			{ID: 11, Message: &Message{ID: 11, Chat: &Chat{ID: -1}, Sender: &User{ID: 2}, Caption: "转写", Voice: &Voice{File: File{FileID: "v1"}}}},
			{ID: 12, Message: &Message{ID: 12, Chat: &Chat{ID: -1}, Sender: &User{ID: 2}, Caption: "转写", Audio: &Audio{File: File{FileID: "a1"}}}},
			{ID: 13, Message: &Message{ID: 13, Chat: &Chat{ID: -1}, Sender: &User{ID: 2}, Caption: "转写", Video: &Video{File: File{FileID: "vid1"}}}},
			{ID: 14, Message: &Message{ID: 14, Chat: &Chat{ID: -1}, Sender: &User{ID: 2}, Caption: "转写", Document: &Document{File: File{FileID: "d1"}}}},
		} {
			bot.ProcessUpdate(upd)
		}
		require.Equal(t, 4, regexCalls)
	})

	t.Run("caption command is dispatched or ignored without falling through to regex", func(t *testing.T) {
		before := regexCalls
		core, logs := observer.New(zap.InfoLevel)
		t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
		config.BotConfig.WhiteListConfig.Enabled = true // The agent that gets the command reports that this chat is not on the list.
		dispatched := func(caption string) int {
			msg := &Message{ID: 20, Chat: &Chat{ID: -1}, Sender: &User{ID: 2}, Caption: caption, Video: &Video{File: File{FileID: "vid2"}}}
			require.NoError(t, customHandler(&mainTestContext{msg: msg, bot: bot}))
			return len(logs.TakeAll())
		}
		require.Equal(t, 1, dispatched("/chat@test_bot\n帮我转写这段视频"))
		require.Zero(t, dispatched("/chat@other_bot 忽略我"))
		require.Equal(t, before, regexCalls)
	})
}

func TestBlockMiddlewareHonorsEnabledFlag(t *testing.T) {
	originalConfig := config.BotConfig
	t.Cleanup(func() { config.BotConfig = originalConfig })

	config.BotConfig = config.NewBotConfig()
	config.BotConfig.BlockListConfig.Chats = []int64{-100}
	config.BotConfig.BlockListConfig.Enabled = false

	called := false
	mw := blockMiddleware(func(Context) error {
		called = true
		return nil
	})
	require.NoError(t, mw(&mainTestContext{chat: &Chat{ID: -100, Title: "grp"}}))
	require.True(t, called)

	config.BotConfig.BlockListConfig.Enabled = true
	called = false
	require.NoError(t, mw(&mainTestContext{chat: &Chat{ID: -100, Title: "grp"}}))
	require.False(t, called)
}

func TestNormalizeThreadMiddleware(t *testing.T) {
	tests := []struct {
		name         string
		chatType     ChatType
		topicMessage bool
		threadID     int
		wantThreadID int
	}{
		{name: "clears non-topic supergroup reply thread", chatType: ChatSuperGroup, threadID: 42, wantThreadID: 0},
		{name: "clears non-topic group reply thread", chatType: ChatGroup, threadID: 42, wantThreadID: 0},
		{name: "preserves forum topic thread", chatType: ChatSuperGroup, topicMessage: true, threadID: 42, wantThreadID: 42},
		{name: "preserves private chat thread", chatType: ChatPrivate, threadID: 42, wantThreadID: 42},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := &Message{
				ID:           100,
				Chat:         &Chat{ID: -100, Type: tt.chatType},
				ThreadID:     tt.threadID,
				TopicMessage: tt.topicMessage,
			}
			ctx := NewContext(nil, Update{ID: 1, Message: msg})
			var gotThreadID int
			mw := normalizeThreadMiddleware(func(c Context) error {
				gotThreadID = c.ThreadID()
				return nil
			})
			require.NoError(t, mw(ctx))
			require.Equal(t, tt.wantThreadID, msg.ThreadID)
			require.Equal(t, tt.wantThreadID, gotThreadID)
		})
	}
}
