package agentv3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"csust-got/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	tb "gopkg.in/telebot.v4"
)

var errTestRichMediaRejected = errors.New("telegram: rich media rejected (400)")

type recordedMultipartCall struct {
	method string
	fields map[string]string
	files  []telegramMultipartFile
}

type recordedSendCall struct {
	to   tb.Recipient
	what any
	opts []any
}

type stubTelegramRichMultipartCaller struct {
	tb.API
	sendCalls      []recordedSendCall
	multipartCalls []recordedMultipartCall
	sendMsg        *tb.Message
	sendErr        error
	multipartBody  []byte
	multipartErr   error
}

func (s *stubTelegramRichMultipartCaller) Send(to tb.Recipient, what any, opts ...any) (*tb.Message, error) {
	s.sendCalls = append(s.sendCalls, recordedSendCall{to: to, what: what, opts: opts})
	if s.sendErr != nil {
		return nil, s.sendErr
	}
	if s.sendMsg != nil {
		return s.sendMsg, nil
	}
	return &tb.Message{ID: 701, Chat: &tb.Chat{ID: 456}}, nil
}

func (s *stubTelegramRichMultipartCaller) RawMultipart(_ context.Context, method string, fields map[string]string, files []telegramMultipartFile) ([]byte, error) {
	copiedFields := make(map[string]string, len(fields))
	for k, v := range fields {
		copiedFields[k] = v
	}
	copiedFiles := make([]telegramMultipartFile, len(files))
	copy(copiedFiles, files)
	s.multipartCalls = append(s.multipartCalls, recordedMultipartCall{
		method: method,
		fields: copiedFields,
		files:  copiedFiles,
	})

	if s.multipartErr != nil {
		return nil, s.multipartErr
	}
	if len(s.multipartBody) > 0 {
		return s.multipartBody, nil
	}
	return []byte(`{"ok":true,"result":{"message_id":700,"chat":{"id":456}}}`), nil
}

func TestRichAnswerWithImagesOfTheWorkspace(t *testing.T) {
	img1 := makeTestJPEG(t, 20, 20, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	img2 := makeTestPNG(t, 20, 20, color.RGBA{R: 0, G: 255, B: 0, A: 255})
	rt := newFakeWorkspaceRuntimeServer(t, map[string][]byte{
		"/workspace/.tg_media/frames/f01.jpg": img1,
		"/workspace/charts/f02.png":           img2,
	}, 12000)
	tc := &TurnContext{
		ChatID:        456,
		Message:       &tb.Message{ID: 99, ThreadID: 12, TopicMessage: true},
		RuntimeClient: rt.client("rt-secret"),
	}
	caller := &stubTelegramRichMultipartCaller{}

	sent, err := sendTelegramRichAnswer(t.Context(), tc, caller, "# 总结\n\n"+
		"![](workspace://.tg_media/frames/f01.jpg \"00:15 封面\")\n\n"+
		"![](workspace://charts/f02.png)\n\n"+
		"![](workspace://.tg_media/frames/f01.jpg)\n\n"+
		"![](https://example.com/a.png \"网上的图\")")

	require.NoError(t, err)
	assert.Equal(t, 700, sent.ID)
	assert.Empty(t, caller.sendCalls)
	require.Len(t, caller.multipartCalls, 1)
	call := caller.multipartCalls[0]
	assert.Equal(t, telegramSendRichMessageMethod, call.method)
	assert.Equal(t, "456", call.fields["chat_id"])
	assert.Equal(t, "12", call.fields["message_thread_id"])
	assert.JSONEq(t, `{"message_id":99,"allow_sending_without_reply":true}`, call.fields["reply_parameters"])
	var rich richMultipartMessage
	require.NoError(t, json.Unmarshal([]byte(call.fields["rich_message"]), &rich))
	assert.Equal(t, richMultipartMessage{
		Markdown: "# 总结\n\n" +
			"![](tg://photo?id=kf_1 \"00:15 封面\")\n\n" +
			"![](tg://photo?id=kf_2)\n\n" +
			"![](tg://photo?id=kf_1)\n\n" +
			"![](https://example.com/a.png \"网上的图\")",
		Media: []richMultipartMedia{
			{ID: "kf_1", Media: richMultipartPhotoRef{Type: "photo", Media: "attach://kf_1"}},
			{ID: "kf_2", Media: richMultipartPhotoRef{Type: "photo", Media: "attach://kf_2"}},
		},
	}, rich)
	assert.Equal(t, []telegramMultipartFile{
		{FieldName: "kf_1", FileName: "f01.jpg", Data: img1},
		{FieldName: "kf_2", FileName: "f02.png", Data: img2},
	}, call.files)
}

func TestRichAnswerIsNotSentWithoutItsImages(t *testing.T) {
	img := makeTestJPEG(t, 12, 12, color.RGBA{R: 99, G: 88, B: 77, A: 255})
	files := map[string][]byte{"/workspace/text.png": []byte("no image")}
	var many strings.Builder
	for i := range richMessageMaxWorkspaceImages + 1 {
		files[fmt.Sprintf("/workspace/f%02d.jpg", i)] = img
		fmt.Fprintf(&many, "![](workspace://f%02d.jpg)\n\n", i)
	}
	rt := newFakeWorkspaceRuntimeServer(t, files, 12000)
	tc := &TurnContext{ChatID: 456, Message: &tb.Message{ID: 99}, RuntimeClient: rt.client("rt-secret")}
	for _, tt := range []struct {
		name, markdown, message string
	}{
		{"path outside of the workspace", "![](workspace://../etc/passwd.jpg)", "workspace://../etc/passwd.jpg: " + errWorkspaceImageInvalidPath.Error()},
		{"no picture", "![](workspace://f00.jpg)\n\n![](workspace://text.png)", "/workspace/text.png: " + errWorkspaceImageInvalidFormat.Error()},
		{"too many", many.String(), errWorkspaceImageTooMany.Error()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			caller := &stubTelegramRichMultipartCaller{}
			_, err := sendTelegramRichAnswer(t.Context(), tc, caller, tt.markdown)
			known, ok := errors.AsType[safeToolError](err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tt.message, known.safeToolMessage())
			assert.Empty(t, caller.sendCalls)
			assert.Empty(t, caller.multipartCalls)
		})
	}

	caller := &stubTelegramRichMultipartCaller{multipartErr: errTestRichMediaRejected}
	_, err := sendTelegramRichAnswer(t.Context(), tc, caller, "![](workspace://f00.jpg)")
	require.ErrorIs(t, err, errTestRichMediaRejected)
	assert.Len(t, caller.multipartCalls, 1)
	assert.Empty(t, caller.sendCalls, "a refused message is the business of the model")
}

func TestSendTelegramMultipartHTTPAndTokenRedaction(t *testing.T) {
	oldCfg := config.BotConfig
	config.BotConfig = config.NewBotConfig()
	config.BotConfig.AgentV3 = &config.AgentV3Config{Enable: true}
	t.Cleanup(func() { config.BotConfig = oldCfg })

	const secretToken = "999888777:AAHSUPERSECRETTOKENXYZ"
	img := makeTestJPEG(t, 12, 12, color.RGBA{R: 1, G: 2, B: 3, A: 255})

	t.Run("successful multipart upload", func(t *testing.T) {
		var gotPath string
		var gotRichField string
		var gotFileBytes []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			require.NoError(t, r.ParseMultipartForm(10<<20))
			gotRichField = r.FormValue("rich_message")
			f, _, err := r.FormFile("kf_1")
			require.NoError(t, err)
			defer func() { _ = f.Close() }()
			gotFileBytes, err = io.ReadAll(f)
			require.NoError(t, err)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":909,"chat":{"id":123}}}`))
		}))
		defer server.Close()

		bot, err := tb.NewBot(tb.Settings{Token: secretToken, URL: server.URL, Offline: true})
		require.NoError(t, err)

		rt := newFakeWorkspaceRuntimeServer(t, map[string][]byte{
			"/workspace/.tg_media/frames/f01.jpg": img,
		}, 12000)
		tc := &TurnContext{ChatID: 123, Bot: bot, Message: &tb.Message{ID: 45}, RuntimeClient: rt.client("rt-token")}

		sent, err := sendTelegramRichAnswer(t.Context(), tc, bot, "<details>\n<summary>Frames</summary>\n\n![](workspace://.tg_media/frames/f01.jpg)\n\n</details>")
		require.NoError(t, err)
		require.NotNil(t, sent)
		assert.Equal(t, 909, sent.ID)
		assert.Equal(t, "/bot"+secretToken+"/sendRichMessage", gotPath)
		assert.Contains(t, gotRichField, "tg://photo?id=kf_1")
		assert.Contains(t, gotRichField, "attach://kf_1")
		assert.Equal(t, img, gotFileBytes)
	})

	t.Run("error redacts bot token and URL", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"ok":false,"error_code":400,"description":"Bad Request: leaked %s at https://internal.example/bot%s/sendRichMessage"}`, secretToken, secretToken)
		}))
		defer server.Close()

		bot, err := tb.NewBot(tb.Settings{Token: secretToken, URL: server.URL, Offline: true})
		require.NoError(t, err)

		_, err = sendTelegramMultipartHTTP(t.Context(), bot, telegramSendRichMessageMethod, map[string]string{"chat_id": "123"}, nil)
		require.Error(t, err)

		var logBuf bytes.Buffer
		logger := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(&logBuf), zap.DebugLevel))
		logger.Warn("multipart failed", zap.Error(err))

		for _, text := range []string{err.Error(), fmt.Sprintf("%+v", err), logBuf.String()} {
			assert.NotContains(t, text, secretToken)
			assert.NotContains(t, text, server.URL)
		}
	})
}

func TestSendTelegramMultipartStreamNoDeadlockOnEarlyDoError(t *testing.T) {
	oldCfg := config.BotConfig
	config.BotConfig = config.NewBotConfig()
	t.Cleanup(func() { config.BotConfig = oldCfg })

	// Closed server guarantees client.Do fails immediately before reading the body.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()

	bot, err := tb.NewBot(tb.Settings{Token: "123:TOK", URL: closedURL, Offline: true})
	require.NoError(t, err)

	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()

	done := make(chan error, 1)
	go func() {
		_, sendErr := sendTelegramMultipartStreamHTTP(
			t.Context(),
			bot,
			telegramSendDocumentMethod,
			map[string]string{telegramFieldChatID: "-100"},
			telegramMultipartStreamFile{
				FieldName: contextMessageTypeDocument,
				FileName:  "blocked.bin",
				Reader:    pr,
				MaxBytes:  50 << 20,
			},
		)
		done <- sendErr
	}()

	select {
	case sendErr := <-done:
		require.Error(t, sendErr)
	case <-time.After(3 * time.Second):
		t.Fatal("sendTelegramMultipartStreamHTTP deadlocked on early client.Do error")
	}
}
