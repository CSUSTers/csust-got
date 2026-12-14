package agentv3

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"csust-got/config"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	tb "gopkg.in/telebot.v3"
)

func TestValidateSendTelegramFilePathAndFilename(t *testing.T) {
	validPaths := []struct {
		raw     string
		wantExt string
	}{
		{"/workspace/subtitles.srt", ".srt"},
		{"/workspace/exports/report_2026.md", ".md"},
		{"/workspace/data/output.JSONL", ".jsonl"},
		{"/workspace/bundle.tgz", ".tgz"},
		{"/workspace/frame.webp", ".webp"},
	}
	for _, tc := range validPaths {
		got, ext, err := validateSendTelegramFilePath(tc.raw)
		require.NoError(t, err, tc.raw)
		assert.Equal(t, tc.raw, got)
		assert.Equal(t, tc.wantExt, ext)
	}

	hiddenOrBadPaths := []string{
		"",
		"/etc/passwd.txt",
		"/workspace/.env",
		"/workspace/.env.txt",
		"/workspace/.git/config.txt",
		"/workspace/.secrets/token.txt",
		"/workspace/.tg_media/sub.srt",
		"/workspace/.asr-sidecar/a.txt",
		"/workspace/sub/.hidden/file.srt",
		"/workspace/../etc/passwd.txt",
		"/workspace/中文.srt",
		"/workspace/a b.srt",
		"/workspace/file.srt\n",
	}
	for _, raw := range hiddenOrBadPaths {
		_, _, err := validateSendTelegramFilePath(raw)
		assert.ErrorIs(t, err, errSendFileInvalidPath, "expected path rejection for %q", raw)
	}

	disallowedExts := []string{
		"/workspace/run.sh",
		"/workspace/script.py",
		"/workspace/asr_client.pl",
		"/workspace/app.exe",
		"/workspace/server.key",
		"/workspace/cert.pem",
		"/workspace/Makefile",
		"/workspace/archive.tar",
	}
	for _, raw := range disallowedExts {
		_, _, err := validateSendTelegramFilePath(raw)
		assert.ErrorIs(t, err, errSendFileExtNotAllowed, "expected ext rejection for %q", raw)
	}

	t.Run("display filename sanitization supports Chinese and rejects unsafe names", func(t *testing.T) {
		got, err := sanitizeSendTelegramDisplayFilename("密码学之危_世界周刊.srt", "out.srt", ".srt")
		require.NoError(t, err)
		assert.Equal(t, "密码学之危_世界周刊.srt", got)

		got, err = sanitizeSendTelegramDisplayFilename("密码学之危_世界周刊", "out.srt", ".srt")
		require.NoError(t, err)
		assert.Equal(t, "密码学之危_世界周刊.srt", got)

		got, err = sanitizeSendTelegramDisplayFilename("", "out.srt", ".srt")
		require.NoError(t, err)
		assert.Equal(t, "out.srt", got)

		for _, bad := range []string{
			"../evil.srt",
			"dir/sub.srt",
			`dir\sub.srt`,
			".hidden.srt",
			`quote"name.srt`,
			"line\nbreak.srt",
			"disguised.sh",
			"disguised.exe",
			strings.Repeat("字", sendFileMaxDisplayFilenameLen+1) + ".srt",
		} {
			_, err := sanitizeSendTelegramDisplayFilename(bad, "out.srt", ".srt")
			assert.ErrorIs(t, err, errSendFileInvalidFilename, "expected filename rejection for %q", bad)
		}
	})
}

func TestSendTelegramFileToolSuccessAndLimits(t *testing.T) {
	oldCfg := config.BotConfig
	config.BotConfig = config.NewBotConfig()
	t.Cleanup(func() { config.BotConfig = oldCfg })

	srtContent := []byte("1\n00:00:00,000 --> 00:00:03,500\n欢迎收看《密码学之危》\n\n2\n00:00:03,600 --> 00:00:07,000\n测试字幕文件内容\n")
	rt := newFakeWorkspaceRuntimeServer(t, map[string][]byte{
		"/workspace/crypto_crisis.srt": srtContent,
		"/workspace/empty.srt":         {},
		"/workspace/symlink.srt":       srtContent,
	}, 12000)
	rt.symlinks["/workspace/symlink.srt"] = true

	var mu sync.Mutex
	var sentCount int
	var lastChatID, lastThreadID, lastReplyParams, lastCaption, lastFileName string
	var lastFileBytes []byte

	tgServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.True(t, strings.HasSuffix(r.URL.Path, "/sendDocument"))
		require.NoError(t, r.ParseMultipartForm(10<<20))
		f, hdr, err := r.FormFile("document")
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		body, err := io.ReadAll(f)
		require.NoError(t, err)

		mu.Lock()
		sentCount++
		msgID := 1000 + sentCount
		lastChatID = r.FormValue("chat_id")
		lastThreadID = r.FormValue("message_thread_id")
		lastReplyParams = r.FormValue("reply_parameters")
		lastCaption = r.FormValue("caption")
		lastFileName = hdr.Filename
		lastFileBytes = body
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"chat":{"id":-100500}}}`, msgID)
	}))
	defer tgServer.Close()

	bot, err := tb.NewBot(tb.Settings{Token: "777:SENDFILETOKEN", URL: tgServer.URL, Offline: true})
	require.NoError(t, err)

	tc := &TurnContext{
		ChatID:        -100500,
		Bot:           bot,
		Message:       &tb.Message{ID: 42, ThreadID: 9, Chat: &tb.Chat{ID: -100500}},
		RuntimeClient: rt.client("rt-send-secret"),
		V3:            &AgentV3TurnState{},
	}
	ctx := WithTurnContext(t.Context(), tc)
	tool := &sendTelegramFileTool{}

	// 1. Send with Chinese display filename and caption.
	out, err := tool.InvokableRun(ctx, `{"path":"/workspace/crypto_crisis.srt","filename":"密码学之危_世界周刊.srt","caption":"完整中文字幕"}`)
	require.NoError(t, err)

	var receipt sendTelegramFileResult
	require.NoError(t, json.Unmarshal([]byte(out), &receipt))
	assert.Equal(t, 1001, receipt.MessageID)
	assert.Equal(t, "密码学之危_世界周刊.srt", receipt.Filename)
	assert.Equal(t, int64(len(srtContent)), receipt.SizeBytes)
	assert.Equal(t, "/workspace/crypto_crisis.srt", receipt.Path)
	assert.Len(t, receipt.SHA256, 64)

	assert.Equal(t, "-100500", lastChatID)
	assert.Equal(t, "9", lastThreadID)
	assert.JSONEq(t, `{"message_id":42,"allow_sending_without_reply":true}`, lastReplyParams)
	assert.Equal(t, "完整中文字幕", lastCaption)
	assert.Equal(t, "密码学之危_世界周刊.srt", lastFileName)
	assert.Equal(t, srtContent, lastFileBytes)

	// 2. Failed calls (empty file, symlink escape, oversized caption) must not consume per-turn send slots.
	_, err = tool.InvokableRun(ctx, `{"path":"/workspace/empty.srt"}`)
	assert.ErrorIs(t, err, errSendFileEmpty)

	_, err = tool.InvokableRun(ctx, `{"path":"/workspace/symlink.srt"}`)
	assert.ErrorIs(t, err, errSendFileInvalidPath)

	longCaptionArgs, err := json.Marshal(sendTelegramFileArgs{
		Path:    "/workspace/crypto_crisis.srt",
		Caption: strings.Repeat("a", telegramPhotoCaptionMaxRunes+1),
	})
	require.NoError(t, err)
	_, err = tool.InvokableRun(ctx, string(longCaptionArgs))
	assert.ErrorIs(t, err, errSendFileCaptionTooLong)

	// 3. Remaining 2 slots succeed (default max_send_files_per_turn = 3), 4th is rejected.
	_, err = tool.InvokableRun(ctx, `{"path":"/workspace/crypto_crisis.srt"}`)
	require.NoError(t, err)
	_, err = tool.InvokableRun(ctx, `{"path":"/workspace/crypto_crisis.srt"}`)
	require.NoError(t, err)
	_, err = tool.InvokableRun(ctx, `{"path":"/workspace/crypto_crisis.srt"}`)
	assert.ErrorIs(t, err, errSendFileTurnLimit)
	assert.Equal(t, 3, sentCount)
}

func TestSendTelegramFileOversizedRejectedBeforeReadingChunks(t *testing.T) {
	oldLimit := sendFileMaxBytesOverride
	sendFileMaxBytesOverride = 16
	t.Cleanup(func() { sendFileMaxBytesOverride = oldLimit })

	bigData := bytes.Repeat([]byte("A"), 64)
	rt := newFakeWorkspaceRuntimeServer(t, map[string][]byte{
		"/workspace/big.txt": bigData,
	}, 12000)

	bot, err := tb.NewBot(tb.Settings{Token: "111:TOK", URL: "http://127.0.0.1:1", Offline: true})
	require.NoError(t, err)
	tc := &TurnContext{
		ChatID:        -100,
		Bot:           bot,
		RuntimeClient: rt.client("rt-tok"),
		V3:            &AgentV3TurnState{},
	}

	_, err = (&sendTelegramFileTool{}).InvokableRun(WithTurnContext(t.Context(), tc), `{"path":"/workspace/big.txt"}`)
	assert.ErrorIs(t, err, errSendFileTooLarge)
	// Only 1 bash call (probe) should have occurred; dd chunk read must not execute.
	assert.Equal(t, 1, rt.bashCalls)
}

func TestSendTelegramFileRedactsSecretsAndStageLabel(t *testing.T) {
	oldCfg := config.BotConfig
	config.BotConfig = config.NewBotConfig()
	t.Cleanup(func() { config.BotConfig = oldCfg })

	const secretBotToken = "888777:AAHSENDFILESECRET"
	const secretRuntimeToken = "runtime-super-secret-xyz"

	rt := newFakeWorkspaceRuntimeServer(t, map[string][]byte{
		"/workspace/note.txt": []byte("hello"),
	}, 12000)

	tgServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"ok":false,"error_code":400,"description":"Bad Request leaked %s at https://botapi.local/bot%s/sendDocument"}`, secretBotToken, secretBotToken)
	}))
	defer tgServer.Close()

	bot, err := tb.NewBot(tb.Settings{Token: secretBotToken, URL: tgServer.URL, Offline: true})
	require.NoError(t, err)

	tc := &TurnContext{
		ChatID:        -999,
		Bot:           bot,
		RuntimeClient: rt.client(secretRuntimeToken),
		V3:            &AgentV3TurnState{},
	}
	_, err = (&sendTelegramFileTool{}).InvokableRun(WithTurnContext(t.Context(), tc), `{"path":"/workspace/note.txt"}`)
	require.Error(t, err)

	var logBuf bytes.Buffer
	logger := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(&logBuf), zap.DebugLevel))
	logger.Warn("send file failed", zap.Error(err))

	for _, text := range []string{err.Error(), fmt.Sprintf("%+v", err), logBuf.String()} {
		assert.NotContains(t, text, secretBotToken)
		assert.NotContains(t, text, tgServer.URL)
		assert.NotContains(t, text, secretRuntimeToken)
	}

	assert.Equal(t, "正在发送文件到 Telegram", agentV3ToolStageLabel(schema.ToolCall{
		Function: schema.FunctionCall{Name: agentV3ToolSendTelegramFile},
	}))

	// Verify built-in tool registry recognizes send_telegram_file.
	tools, err := BuildBuiltinTools([]string{agentV3ToolSendTelegramFile}, nil)
	require.NoError(t, err)
	require.Len(t, tools, 1)
	info, err := tools[0].Info(t.Context())
	require.NoError(t, err)
	assert.Equal(t, agentV3ToolSendTelegramFile, info.Name)
}
