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

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	tb "gopkg.in/telebot.v3"
)

var (
	errTestRichMediaRejected    = errors.New("telegram: rich media rejected (400)")
	errTestRichMediaUnsupported = errors.New("telegram: rich media unsupported (400)")
)

type recordedMultipartCall struct {
	method string
	fields map[string]string
	files  []telegramMultipartFile
}

type stubTelegramRichMultipartCaller struct {
	rawCalls []struct {
		method  string
		payload any
	}
	multipartCalls []recordedMultipartCall
	rawBody        []byte
	rawErr         error
	multipartBody  []byte
	multipartErr   error
	multipartErrBy map[string]error
}

func (s *stubTelegramRichMultipartCaller) Raw(method string, payload any) ([]byte, error) {
	s.rawCalls = append(s.rawCalls, struct {
		method  string
		payload any
	}{method: method, payload: payload})
	if s.rawErr != nil {
		return nil, s.rawErr
	}
	if len(s.rawBody) > 0 {
		return s.rawBody, nil
	}
	return []byte(`{"ok":true,"result":{"message_id":701,"chat":{"id":456}}}`), nil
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
	if s.multipartErrBy != nil {
		if err, ok := s.multipartErrBy[method]; ok && err != nil {
			return nil, err
		}
	}
	if s.multipartErr != nil {
		return nil, s.multipartErr
	}
	if len(s.multipartBody) > 0 {
		return s.multipartBody, nil
	}
	return []byte(`{"ok":true,"result":{"message_id":700,"chat":{"id":456}}}`), nil
}

func TestDeliverTelegramRichMessageMultipartWorkspaceMedia(t *testing.T) {
	img1 := makeTestJPEG(t, 20, 20, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	img2 := makeTestPNG(t, 20, 20, color.RGBA{R: 0, G: 255, B: 0, A: 255})
	rt := newFakeWorkspaceRuntimeServer(t, map[string][]byte{
		"/workspace/.tg_media/frames/f01_00m15s.jpg": img1,
		"/workspace/.tg_media/frames/f02_00m45s.png": img2,
	}, 12000)
	tc := &TurnContext{
		ChatID:        456,
		RuntimeClient: rt.client("rt-secret"),
	}
	caller := &stubTelegramRichMultipartCaller{}

	md := "# 视频总结\n\n<details>\n<summary>📸 关键画面（点击展开）</summary>\n\n" +
		"![00:15 封面](workspace://.tg_media/frames/f01_00m15s.jpg)\n" +
		"![00:45 架构图](workspace://.tg_media/frames/f02_00m45s.png)\n" +
		"![00:15 重复引用](workspace://.tg_media/frames/f01_00m15s.jpg)\n" +
		"![非法路径](workspace://../etc/passwd.jpg)\n\n" +
		"</details>"

	sent, err := deliverTelegramRichMessage(
		t.Context(),
		tc,
		caller,
		456,
		99,
		inputRichMessage{Markdown: md},
		telegramRichSendOptions{ThreadID: 12, AllowWithoutReply: true},
	)
	require.NoError(t, err)
	require.NotNil(t, sent)
	assert.Equal(t, 700, sent.ID)
	assert.Empty(t, caller.rawCalls, "multipart sendRichMessage succeeded without fallback")
	require.Len(t, caller.multipartCalls, 1)

	call := caller.multipartCalls[0]
	assert.Equal(t, telegramSendRichMessageMethod, call.method)
	assert.Equal(t, "456", call.fields["chat_id"])
	assert.Equal(t, "12", call.fields["message_thread_id"])
	assert.JSONEq(t, `{"message_id":99,"allow_sending_without_reply":true}`, call.fields["reply_parameters"])

	var gotRich inputRichMessage
	require.NoError(t, json.Unmarshal([]byte(call.fields["rich_message"]), &gotRich))
	assert.Contains(t, gotRich.Markdown, "![00:15 封面](tg://photo?id=kf_1)")
	assert.Contains(t, gotRich.Markdown, "![00:45 架构图](tg://photo?id=kf_2)")
	assert.Contains(t, gotRich.Markdown, "![00:15 重复引用](tg://photo?id=kf_1)")
	assert.Contains(t, gotRich.Markdown, "非法路径")
	assert.NotContains(t, gotRich.Markdown, "workspace://")

	require.Len(t, gotRich.Media, 2)
	assert.Equal(t, "kf_1", gotRich.Media[0].ID)
	assert.Equal(t, "photo", gotRich.Media[0].Media.Type)
	assert.Equal(t, "attach://kf_1", gotRich.Media[0].Media.Media)
	assert.Equal(t, "kf_2", gotRich.Media[1].ID)
	assert.Equal(t, "attach://kf_2", gotRich.Media[1].Media.Media)

	require.Len(t, call.files, 2)
	assert.Equal(t, "kf_1", call.files[0].FieldName)
	assert.Equal(t, "f01_00m15s.jpg", call.files[0].FileName)
	assert.Equal(t, img1, call.files[0].Data)
	assert.Equal(t, "kf_2", call.files[1].FieldName)
	assert.Equal(t, "f02_00m45s.png", call.files[1].FileName)
	assert.Equal(t, img2, call.files[1].Data)
}

func TestDeliverTelegramRichMessageFallbackToSpoilerMediaGroup(t *testing.T) {
	img1 := makeTestJPEG(t, 16, 16, color.RGBA{R: 120, G: 10, B: 10, A: 255})
	img2 := makeTestJPEG(t, 16, 16, color.RGBA{R: 10, G: 120, B: 10, A: 255})
	rt := newFakeWorkspaceRuntimeServer(t, map[string][]byte{
		"/workspace/.tg_media/frames/f01.jpg": img1,
		"/workspace/.tg_media/frames/f02.jpg": img2,
	}, 12000)
	tc := &TurnContext{ChatID: 456, RuntimeClient: rt.client("rt-secret")}

	caller := &stubTelegramRichMultipartCaller{
		multipartErrBy: map[string]error{
			telegramSendRichMessageMethod: errTestRichMediaRejected,
		},
	}

	md := "# 总结\n\n<details>\n<summary>关键画面</summary>\n\n![00:15 封面](workspace://.tg_media/frames/f01.jpg)\n![00:45 结论](workspace://.tg_media/frames/f02.jpg)\n</details>"
	sent, err := deliverTelegramRichMessage(t.Context(), tc, caller, 456, 88, inputRichMessage{Markdown: md}, telegramRichSendOptions{ThreadID: 5})
	require.NoError(t, err)
	require.NotNil(t, sent)
	assert.Equal(t, 701, sent.ID)

	// Stripped text-only sendRichMessage must have been sent without workspace:// URIs.
	require.Len(t, caller.rawCalls, 1)
	assert.Equal(t, telegramSendRichMessageMethod, caller.rawCalls[0].method)
	rawPayload := caller.rawCalls[0].payload.(telegramSendRichMessagePayload)
	assert.NotContains(t, rawPayload.RichMessage.Markdown, "workspace://")
	assert.Contains(t, rawPayload.RichMessage.Markdown, "00:15 封面")

	// Fallback media call must use sendMediaGroup with explicit has_spoiler: true (never is_spoiler).
	require.Len(t, caller.multipartCalls, 2)
	assert.Equal(t, telegramSendRichMessageMethod, caller.multipartCalls[0].method)
	mediaCall := caller.multipartCalls[1]
	assert.Equal(t, telegramSendMediaGroupMethod, mediaCall.method)
	assert.Equal(t, "456", mediaCall.fields["chat_id"])
	assert.Equal(t, "5", mediaCall.fields["message_thread_id"])
	assert.JSONEq(t, `{"message_id":701,"allow_sending_without_reply":true}`, mediaCall.fields["reply_parameters"])
	assert.Contains(t, mediaCall.fields["media"], `"has_spoiler":true`)
	assert.NotContains(t, mediaCall.fields["media"], `"is_spoiler"`)

	var mediaItems []telegramSpoilerInputMediaPhoto
	require.NoError(t, json.Unmarshal([]byte(mediaCall.fields["media"]), &mediaItems))
	require.Len(t, mediaItems, 2)
	assert.True(t, mediaItems[0].HasSpoiler)
	assert.Equal(t, "attach://kf_1", mediaItems[0].Media)
	assert.Equal(t, "00:15 封面", mediaItems[0].Caption)
	assert.True(t, mediaItems[1].HasSpoiler)
	assert.Equal(t, "attach://kf_2", mediaItems[1].Media)
	assert.Equal(t, "00:45 结论", mediaItems[1].Caption)
}

func TestDeliverTelegramRichMessageFallbackToSingleSpoilerPhoto(t *testing.T) {
	img1 := makeTestJPEG(t, 16, 16, color.RGBA{R: 10, G: 10, B: 200, A: 255})
	rt := newFakeWorkspaceRuntimeServer(t, map[string][]byte{
		"/workspace/.tg_media/frames/f01.jpg": img1,
	}, 12000)
	tc := &TurnContext{ChatID: 456, RuntimeClient: rt.client("rt-secret")}

	caller := &stubTelegramRichMultipartCaller{
		multipartErrBy: map[string]error{
			telegramSendRichMessageMethod: errTestRichMediaUnsupported,
		},
	}

	md := "摘要\n![00:15 单帧](workspace://.tg_media/frames/f01.jpg)"
	sent, err := deliverTelegramRichMessage(t.Context(), tc, caller, 456, 88, inputRichMessage{Markdown: md}, telegramRichSendOptions{})
	require.NoError(t, err)
	assert.Equal(t, 701, sent.ID)
	require.Len(t, caller.multipartCalls, 2)
	photoCall := caller.multipartCalls[1]
	assert.Equal(t, telegramSendPhotoMethod, photoCall.method)
	assert.Equal(t, "true", photoCall.fields["has_spoiler"])
	assert.Equal(t, "00:15 单帧", photoCall.fields["caption"])
	require.Len(t, photoCall.files, 1)
	assert.Equal(t, "photo", photoCall.files[0].FieldName)
	assert.Equal(t, img1, photoCall.files[0].Data)
}

func TestDeliverTelegramRichMessageAllInvalidWorkspaceRefsStripped(t *testing.T) {
	caller := &stubTelegramRichMultipartCaller{}
	md := "# 总结\n\n![缺失](workspace://.tg_media/frames/missing.jpg)"
	// Nil TurnContext/RuntimeClient cannot load workspace files -> stripped cleanly to plain rich message.
	sent, err := deliverTelegramRichMessage(t.Context(), nil, caller, 456, 10, inputRichMessage{Markdown: md}, telegramRichSendOptions{})
	require.NoError(t, err)
	assert.Equal(t, 701, sent.ID)
	assert.Empty(t, caller.multipartCalls)
	require.Len(t, caller.rawCalls, 1)
	payload := caller.rawCalls[0].payload.(telegramSendRichMessagePayload)
	assert.NotContains(t, payload.RichMessage.Markdown, "workspace://")
	assert.Contains(t, payload.RichMessage.Markdown, "缺失")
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
		tc := &TurnContext{ChatID: 123, Bot: bot, RuntimeClient: rt.client("rt-token")}

		sent, err := deliverTelegramRichMessage(
			t.Context(),
			tc,
			bot,
			123,
			45,
			inputRichMessage{Markdown: "<details>\n<summary>Frames</summary>\n\n![f1](workspace://.tg_media/frames/f01.jpg)\n</details>"},
			telegramRichSendOptions{},
		)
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

func TestResolveTelegramRichWorkspaceMediaCountLimit(t *testing.T) {
	img := makeTestJPEG(t, 12, 12, color.RGBA{R: 99, G: 88, B: 77, A: 255})
	files := make(map[string][]byte, richMessageMaxWorkspaceImages+2)
	var md strings.Builder
	md.WriteString("<details><summary>Frames</summary>\n\n")
	for i := 1; i <= richMessageMaxWorkspaceImages+2; i++ {
		p := fmt.Sprintf("/workspace/.tg_media/frames/f%02d.jpg", i)
		files[p] = img
		fmt.Fprintf(&md, "![frame %d](workspace://.tg_media/frames/f%02d.jpg)\n", i, i)
	}
	md.WriteString("</details>")

	rt := newFakeWorkspaceRuntimeServer(t, files, 12000)
	tc := &TurnContext{ChatID: 123, RuntimeClient: rt.client("rt-tok")}

	resolved := resolveTelegramRichWorkspaceMedia(t.Context(), tc, md.String())
	assert.True(t, resolved.HasWorkspaceRefs)
	assert.Len(t, resolved.Attachments, richMessageMaxWorkspaceImages)
	assert.Len(t, resolved.RichMessage.Media, richMessageMaxWorkspaceImages)
	assert.Contains(t, resolved.RichMessage.Markdown, "tg://photo?id=kf_10")
	assert.NotContains(t, resolved.RichMessage.Markdown, "kf_11")
	assert.NotContains(t, resolved.RichMessage.Markdown, "workspace://")
	assert.Contains(t, resolved.RichMessage.Markdown, "frame 11")
}

func TestStreamAndNonStreamDeliveryWithWorkspaceRichMedia(t *testing.T) {
	oldCfg := config.BotConfig
	config.BotConfig = config.NewBotConfig()
	config.BotConfig.AgentV3 = &config.AgentV3Config{Enable: true}
	t.Cleanup(func() { config.BotConfig = oldCfg })

	img := makeTestJPEG(t, 16, 16, color.RGBA{R: 20, G: 180, B: 220, A: 255})
	rt := newFakeWorkspaceRuntimeServer(t, map[string][]byte{
		"/workspace/.tg_media/frames/f01_00m15s.jpg": img,
	}, 12000)

	var multipartPaths []string
	var multipartRichFields []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/sendRichMessage") {
			multipartPaths = append(multipartPaths, r.URL.Path)
			require.NoError(t, r.ParseMultipartForm(10<<20))
			multipartRichFields = append(multipartRichFields, r.FormValue("rich_message"))
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":880,"chat":{"id":-200}}}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/deleteMessage") {
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":881,"chat":{"id":-200}}}`))
	}))
	defer server.Close()

	bot, err := tb.NewBot(tb.Settings{Token: "123456:TESTTOKEN", URL: server.URL, Offline: true})
	require.NoError(t, err)

	chat := &tb.Chat{ID: -200}
	userMsg := &tb.Message{ID: 55, Chat: chat}
	placeholder := &tb.Message{ID: 56, Chat: chat}
	tbCtx := bot.NewContext(tb.Update{Message: userMsg})

	envelope := mustTelegramRichEnvelope("# 总结\n\n<details>\n<summary>📸 关键画面</summary>\n\n![00:15 封面](workspace://.tg_media/frames/f01_00m15s.jpg)\n</details>")

	t.Run("non-stream delivery uses multipart rich media", func(t *testing.T) {
		multipartPaths = nil
		multipartRichFields = nil
		tc := &TurnContext{
			ChatID:        chat.ID,
			Bot:           bot,
			Message:       userMsg,
			RuntimeClient: rt.client("rt-tok"),
		}
		ctx := WithTurnContext(t.Context(), tc)
		res, err := nonStreamResponseWithDelivery(ctx, bot, tbCtx, envelope, "", &config.AgentOutputConfig{}, placeholder, true, true)
		require.NoError(t, err)
		require.NotNil(t, res.sent)
		assert.Equal(t, 880, res.sent.ID)
		assert.NotContains(t, res.response, "workspace://")
		require.Len(t, multipartPaths, 1)
		assert.Contains(t, multipartRichFields[0], "tg://photo?id=kf_1")
		assert.Contains(t, multipartRichFields[0], "attach://kf_1")
	})

	t.Run("stream delivery uses multipart rich media", func(t *testing.T) {
		multipartPaths = nil
		multipartRichFields = nil
		tc := &TurnContext{
			ChatID:        chat.ID,
			Bot:           bot,
			Message:       userMsg,
			RuntimeClient: rt.client("rt-tok"),
			Config: &config.AgentConfig{
				Agent: &config.AgentOptions{Enable: true, Rich: true},
			},
			V3: &AgentV3TurnState{},
		}
		tc.markSkillLoaded(agentV3RichMessageSkillName)
		ctx := WithTurnContext(t.Context(), tc)
		sr, sw := schema.Pipe[*schema.Message](4)
		sw.Send(&schema.Message{Role: schema.Assistant, Content: envelope}, nil)
		sw.Close()

		res, err := streamToTelegramWithDelivery(ctx, tbCtx, sr, &config.AgentOutputConfig{}, placeholder, true)
		require.NoError(t, err)
		require.NotNil(t, res.sent)
		assert.Equal(t, 880, res.sent.ID)
		assert.NotContains(t, res.response, "workspace://")
		require.Len(t, multipartPaths, 1)
		assert.Contains(t, multipartRichFields[0], "tg://photo?id=kf_1")
		assert.Contains(t, multipartRichFields[0], "attach://kf_1")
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
				MaxBytes:  sendFileHardMaxBytes,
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
