package agentv3

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"csust-got/orm"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
)

type fakeStageRuntime struct {
	mu               sync.Mutex
	files            map[string][]byte
	writeCalls       int
	writeBytesCalls  int
	bashCalls        int
	cleanupCalls     int
	enableWriteBytes bool
	lastWriteHeaders http.Header
	failWrite        func(req runtimeWriteRequest) (int, runtimeTextResponse)
	failBash         func(req runtimeBashRequest) (int, runtimeBashResponse)
}

var (
	fakeDecodeCmdRe  = regexp.MustCompile(`base64 -d '([^']+)' (>>|>) '([^']+)' && rm -f '([^']+)'(?: && mv -f '([^']+)' '([^']+)')?`)
	fakeCleanupCmdRe = regexp.MustCompile(`^rm -f '([^']+)' '([^']+)'$`)
)

func newFakeStageRuntime(t *testing.T, authToken string) (*fakeStageRuntime, *RemoteRuntimeClient) {
	t.Helper()
	rt := &fakeStageRuntime{files: make(map[string][]byte)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/write_bytes":
			rt.mu.Lock()
			enabled := rt.enableWriteBytes
			if !enabled {
				rt.mu.Unlock()
				w.WriteHeader(http.StatusNotFound)
				return
			}
			rt.writeBytesCalls++
			rt.lastWriteHeaders = r.Header.Clone()
			rt.mu.Unlock()

			targetPath := r.Header.Get("X-Runtime-Path")
			if targetPath == "" || r.Header.Get("X-Runtime-Namespace") == "" || r.Header.Get("X-Runtime-Run-Id") == "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"missing required runtime headers"}`))
				return
			}
			maxBytes := int64(64 * 1024 * 1024)
			if rawMax := r.Header.Get("X-Runtime-Max-Bytes"); rawMax != "" {
				parsed, err := strconv.ParseInt(rawMax, 10, 64)
				if err != nil || parsed <= 0 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid X-Runtime-Max-Bytes"}`))
					return
				}
				maxBytes = parsed
			}
			data, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"failed to read body"}`))
				return
			}
			if int64(len(data)) > maxBytes {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = w.Write([]byte(`{"error":"payload exceeds max_bytes"}`))
				return
			}
			sum := sha256.Sum256(data)
			rt.mu.Lock()
			rt.files[targetPath] = data
			rt.mu.Unlock()
			_ = json.NewEncoder(w).Encode(runtimeWriteBytesResponse{
				OK:           true,
				Path:         targetPath,
				BytesWritten: int64(len(data)),
				SHA256:       hex.EncodeToString(sum[:]),
			})
		case "/v1/write":
			var req runtimeWriteRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			rt.mu.Lock()
			rt.writeCalls++
			fail := rt.failWrite
			rt.mu.Unlock()
			if fail != nil {
				status, resp := fail(req)
				if status != 0 {
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(resp)
					return
				}
			}
			rt.mu.Lock()
			rt.files[req.Path] = []byte(req.Content)
			rt.mu.Unlock()
			_ = json.NewEncoder(w).Encode(runtimeTextResponse{OK: true, Bytes: len(req.Content)})
		case "/v1/bash":
			var req runtimeBashRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			rt.mu.Lock()
			rt.bashCalls++
			fail := rt.failBash
			rt.mu.Unlock()
			if fail != nil {
				status, resp := fail(req)
				if status != 0 {
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(resp)
					return
				}
			}
			if m := fakeCleanupCmdRe.FindStringSubmatch(req.Command); len(m) == 3 {
				rt.mu.Lock()
				rt.cleanupCalls++
				delete(rt.files, m[1])
				delete(rt.files, m[2])
				rt.mu.Unlock()
				_ = json.NewEncoder(w).Encode(runtimeBashResponse{ExitCode: 0})
				return
			}
			m := fakeDecodeCmdRe.FindStringSubmatch(req.Command)
			require.NotEmpty(t, m, "unexpected bash command: %s", req.Command)
			chunkPath, op, partPath, rmPath, mvSrc, mvDst := m[1], m[2], m[3], m[4], m[5], m[6]
			rt.mu.Lock()
			b64Data, ok := rt.files[chunkPath]
			if !ok {
				rt.mu.Unlock()
				_ = json.NewEncoder(w).Encode(runtimeBashResponse{ExitCode: 1, Stderr: "missing chunk"})
				return
			}
			decoded, err := base64.StdEncoding.DecodeString(string(b64Data))
			if err != nil {
				rt.mu.Unlock()
				_ = json.NewEncoder(w).Encode(runtimeBashResponse{ExitCode: 1, Stderr: "bad base64"})
				return
			}
			if op == ">" {
				rt.files[partPath] = decoded
			} else {
				rt.files[partPath] = append(rt.files[partPath], decoded...)
			}
			delete(rt.files, rmPath)
			if mvSrc != "" && mvDst != "" {
				rt.files[mvDst] = rt.files[mvSrc]
				delete(rt.files, mvSrc)
			}
			rt.mu.Unlock()
			_ = json.NewEncoder(w).Encode(runtimeBashResponse{ExitCode: 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	return rt, &RemoteRuntimeClient{
		Endpoint:       srv.URL,
		AuthToken:      authToken,
		HTTPClient:     srv.Client(),
		CommandTimeout: 5 * time.Second,
		MaxOutputChars: 12000,
	}
}

func TestStageTelegramMediaToolBuiltInRegistration(t *testing.T) {
	tools, err := BuildBuiltinTools([]string{agentV3ToolStageTelegramMedia}, nil)
	require.NoError(t, err)
	require.Len(t, tools, 1)
	info, err := tools[0].Info(t.Context())
	require.NoError(t, err)
	assert.Equal(t, agentV3ToolStageTelegramMedia, info.Name)
}

func TestStageTelegramMediaAllTypesAndChunkedStreaming(t *testing.T) {
	setupReplySessionRedis(t)
	oldChunk := stageMediaChunkBytes
	stageMediaChunkBytes = 12
	t.Cleanup(func() { stageMediaChunkBytes = oldChunk })

	payload := bytes.Repeat([]byte{0x00, 0x01, 0xfe, 0xff, 'A', 'B', 'C'}, 5) // 35 bytes -> 3 chunks
	wantSHA := sha256.Sum256(payload)
	wantSHAHex := hex.EncodeToString(wantSHA[:])

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/botsecret-tg-token/getFile":
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"result": map[string]any{
					"file_id":   body["file_id"],
					"file_size": len(payload),
					"file_path": "media/" + body["file_id"] + ".bin",
				},
			})
		case strings.HasPrefix(r.URL.Path, "/file/botsecret-tg-token/media/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(tgSrv.Close)

	bot, err := tb.NewBot(tb.Settings{Token: "secret-tg-token", URL: tgSrv.URL, Offline: true})
	require.NoError(t, err)
	chat := &tb.Chat{ID: -301}

	streamVideo := &tb.Message{
		ID: 400, Chat: chat,
		Video: &tb.Video{File: tb.File{FileID: "stream-video-id", FileSize: int64(len(payload))}, Duration: 42, MIME: "video/mp4", FileName: "会议录像 01.mp4"},
	}
	require.NoError(t, orm.PushMessageToStream(streamVideo))
	require.NoError(t, orm.SetMessage(streamVideo))

	tests := []struct {
		name      string
		current   *tb.Message
		argsJSON  string
		wantType  string
		wantExt   string
		wantMsgID int
	}{
		{
			name: "current voice message",
			current: &tb.Message{
				ID: 401, Chat: chat,
				Voice: &tb.Voice{File: tb.File{FileID: "voice-file-id", FileSize: int64(len(payload))}, Duration: 12, MIME: "audio/ogg"},
			},
			argsJSON:  `{"file_id":"voice-file-id"}`,
			wantType:  contextMessageTypeVoice,
			wantExt:   ".bin", // telegram file_path ends with .bin
			wantMsgID: 401,
		},
		{
			name: "reply audio message with explicit safe filename",
			current: &tb.Message{
				ID: 402, Chat: chat, Text: "transcribe",
				ReplyTo: &tb.Message{
					ID: 401, Chat: chat,
					Audio: &tb.Audio{File: tb.File{FileID: "audio-file-id", FileSize: int64(len(payload))}, Duration: 60, MIME: "audio/mpeg", FileName: "clip.mp3"},
				},
			},
			argsJSON:  `{"file_id":"audio-file-id","filename":"custom_clip.mp3"}`,
			wantType:  contextMessageTypeAudio,
			wantExt:   ".mp3",
			wantMsgID: 401,
		},
		{
			name: "reply video_note message",
			current: &tb.Message{
				ID: 403, Chat: chat, Text: "transcribe",
				ReplyTo: &tb.Message{
					ID: 402, Chat: chat,
					VideoNote: &tb.VideoNote{File: tb.File{FileID: "videonote-file-id", FileSize: int64(len(payload))}, Duration: 15},
				},
			},
			argsJSON:  `{"file_id":"videonote-file-id"}`,
			wantType:  contextMessageTypeVideoNote,
			wantExt:   ".bin",
			wantMsgID: 402,
		},
		{
			name: "current document message",
			current: &tb.Message{
				ID: 404, Chat: chat,
				Document: &tb.Document{File: tb.File{FileID: "doc-file-id", FileSize: int64(len(payload))}, MIME: "audio/wav", FileName: "录音.wav"},
			},
			argsJSON:  `{"file_id":"doc-file-id"}`,
			wantType:  contextMessageTypeDocument,
			wantExt:   ".wav",
			wantMsgID: 404,
		},
		{
			name: "historical video looked up via chat stream",
			current: &tb.Message{
				ID: 405, Chat: chat, Text: "stage earlier video",
			},
			argsJSON:  `{"file_id":"stream-video-id"}`,
			wantType:  contextMessageTypeVideo,
			wantExt:   ".mp4",
			wantMsgID: 400,
		},
		{
			name: "historical video looked up via message_id",
			current: &tb.Message{
				ID: 406, Chat: chat, Text: "stage by id",
			},
			argsJSON:  `{"file_id":"stream-video-id","message_id":400}`,
			wantType:  contextMessageTypeVideo,
			wantExt:   ".mp4",
			wantMsgID: 400,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt, client := newFakeStageRuntime(t, "secret-runtime-token")
			tc := &TurnContext{
				Bot:           bot,
				Message:       tt.current,
				ChatID:        chat.ID,
				RunID:         "run-stage-test",
				Namespace:     "bot:tg:-301",
				RuntimeClient: client,
			}
			out, err := (&stageTelegramMediaTool{}).InvokableRun(WithTurnContext(t.Context(), tc), tt.argsJSON)
			require.NoError(t, err)

			var res stageTelegramMediaResult
			require.NoError(t, json.Unmarshal([]byte(out), &res))
			assert.True(t, strings.HasPrefix(res.Path, stageMediaDir+"/"))
			assert.True(t, strings.HasSuffix(res.Path, tt.wantExt))
			assert.Equal(t, int64(len(payload)), res.Bytes)
			assert.Equal(t, wantSHAHex, res.SHA256)
			assert.Equal(t, tt.wantType, res.MediaType)
			assert.Equal(t, tt.wantMsgID, res.MessageID)

			rt.mu.Lock()
			staged := rt.files[res.Path]
			fileCount := len(rt.files)
			writeCalls := rt.writeCalls
			rt.mu.Unlock()

			assert.Equal(t, payload, staged)
			assert.Equal(t, 1, fileCount, "temporary chunk and part files must be cleaned up")
			assert.Equal(t, 3, writeCalls, "35 bytes with 12-byte chunks should stream in 3 chunks")
		})
	}
}

func TestStageTelegramMediaRejectsCrossChatAndInvalidInputs(t *testing.T) {
	setupReplySessionRedis(t)

	otherChat := &tb.Chat{ID: -999}
	otherMsg := &tb.Message{
		ID: 500, Chat: otherChat,
		Voice: &tb.Voice{File: tb.File{FileID: "other-chat-voice-id", FileSize: 100}, Duration: 5, MIME: "audio/ogg"},
	}
	require.NoError(t, orm.PushMessageToStream(otherMsg))
	require.NoError(t, orm.SetMessage(otherMsg))

	tgCalled := false
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tgCalled = true
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(tgSrv.Close)

	bot, err := tb.NewBot(tb.Settings{Token: "secret-tg-token", URL: tgSrv.URL, Offline: true})
	require.NoError(t, err)
	_, client := newFakeStageRuntime(t, "secret-runtime-token")

	currentChat := &tb.Chat{ID: -302}
	tc := &TurnContext{
		Bot:     bot,
		ChatID:  currentChat.ID,
		Message: &tb.Message{ID: 10, Chat: currentChat, Voice: &tb.Voice{File: tb.File{FileID: "local-voice-id"}}},
		RunID:   "run-sec", Namespace: "bot:tg:-302", RuntimeClient: client,
	}
	ctx := WithTurnContext(t.Context(), tc)
	tool := &stageTelegramMediaTool{}

	t.Run("cross-chat file_id is denied without touching Telegram", func(t *testing.T) {
		_, err := tool.InvokableRun(ctx, `{"file_id":"other-chat-voice-id","message_id":500}`)
		require.ErrorIs(t, err, errStageMediaNotInChat)
		assert.False(t, tgCalled)
	})

	t.Run("invalid filenames and path traversal are rejected", func(t *testing.T) {
		badNames := []string{
			"../escape.mp3",
			"sub/file.mp3",
			`sub\file.mp3`,
			".hidden.mp3",
			"a..b.mp3",
			"bad name.mp3",
			"x;rm -rf /.mp3",
			"$(id).mp3",
			"-leadingdash.mp3",
			strings.Repeat("a", 121),
		}
		for _, bad := range badNames {
			args, err := json.Marshal(stageTelegramMediaArgs{FileID: "local-voice-id", Filename: bad})
			require.NoError(t, err)
			_, err = tool.InvokableRun(ctx, string(args))
			require.ErrorIs(t, err, errStageMediaInvalidFilename, "filename %q must be rejected", bad)
		}
		assert.False(t, tgCalled)
	})

	t.Run("invalid file_id and negative message_id are rejected", func(t *testing.T) {
		_, err := tool.InvokableRun(ctx, `{"file_id":""}`)
		require.ErrorIs(t, err, errStageMediaInvalidFileID)
		_, err = tool.InvokableRun(ctx, `{"file_id":"bad id"}`)
		require.ErrorIs(t, err, errStageMediaInvalidFileID)
		_, err = tool.InvokableRun(ctx, `{"file_id":"local-voice-id","message_id":-1}`)
		require.ErrorIs(t, err, errStageMediaInvalidMsgID)
		assert.False(t, tgCalled)
	})
}

func TestStageTelegramMediaEnforcesSizeLimitAndCleansUp(t *testing.T) {
	oldMax := stageMediaMaxBytesOverride
	oldChunk := stageMediaChunkBytes
	stageMediaMaxBytesOverride = 20
	stageMediaChunkBytes = 12
	t.Cleanup(func() {
		stageMediaMaxBytesOverride = oldMax
		stageMediaChunkBytes = oldChunk
	})

	t.Run("rejects oversized metadata before Telegram call", func(t *testing.T) {
		tgCalled := false
		tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tgCalled = true
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(tgSrv.Close)

		bot, err := tb.NewBot(tb.Settings{Token: "tok", URL: tgSrv.URL, Offline: true})
		require.NoError(t, err)
		_, client := newFakeStageRuntime(t, "rt-tok")
		tc := &TurnContext{
			Bot: bot, ChatID: -303, RuntimeClient: client, Namespace: "bot:tg:-303", RunID: "r1",
			Message: &tb.Message{ID: 1, Chat: &tb.Chat{ID: -303}, Video: &tb.Video{File: tb.File{FileID: "big-meta", FileSize: 21}}},
		}
		_, err = (&stageTelegramMediaTool{}).InvokableRun(WithTurnContext(t.Context(), tc), `{"file_id":"big-meta"}`)
		require.ErrorIs(t, err, errStageMediaTooLarge)
		assert.False(t, tgCalled)
	})

	t.Run("rejects oversized stream and cleans up runtime temp files", func(t *testing.T) {
		tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/bottok/getFile":
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"file_id": "big-stream", "file_size": 0, "file_path": "v/a.mp4"}})
			case "/file/bottok/v/a.mp4":
				_, _ = w.Write(bytes.Repeat([]byte{'x'}, 25))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(tgSrv.Close)

		bot, err := tb.NewBot(tb.Settings{Token: "tok", URL: tgSrv.URL, Offline: true})
		require.NoError(t, err)
		rt, client := newFakeStageRuntime(t, "rt-tok")
		tc := &TurnContext{
			Bot: bot, ChatID: -303, RuntimeClient: client, Namespace: "bot:tg:-303", RunID: "r2",
			Message: &tb.Message{ID: 2, Chat: &tb.Chat{ID: -303}, Video: &tb.Video{File: tb.File{FileID: "big-stream"}}},
		}
		_, err = (&stageTelegramMediaTool{}).InvokableRun(WithTurnContext(t.Context(), tc), `{"file_id":"big-stream"}`)
		require.ErrorIs(t, err, errStageMediaTooLarge)

		rt.mu.Lock()
		assert.Equal(t, 0, len(rt.files))
		rt.mu.Unlock()

		// Also verify legacy chunked staging cleans up runtime temp files when size limit is exceeded mid-stream.
		_, _, err = streamMediaToRuntime(t.Context(), tc, bytes.NewReader(bytes.Repeat([]byte{'x'}, 25)), stageMediaDir+"/legacy_big.mp4", 20)
		require.ErrorIs(t, err, errStageMediaTooLarge)

		rt.mu.Lock()
		remaining := len(rt.files)
		cleanups := rt.cleanupCalls
		rt.mu.Unlock()
		assert.Equal(t, 0, remaining)
		assert.Equal(t, 1, cleanups)
	})
}

func TestStageTelegramMediaRedactsSecretsInErrors(t *testing.T) {
	botToken := "999999:SUPER_SECRET_BOT_TOKEN_XYZ"
	runtimeToken := "RUNTIME_SECRET_BEARER_ABC"

	t.Run("telegram error never leaks bot token or URL", func(t *testing.T) {
		tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"ok":false,"error_code":400,"description":"Bad Request: failed at http://botapi:3000/bot%s/getFile"}`, botToken)
		}))
		t.Cleanup(tgSrv.Close)

		bot, err := tb.NewBot(tb.Settings{Token: botToken, URL: tgSrv.URL, Offline: true})
		require.NoError(t, err)
		_, client := newFakeStageRuntime(t, runtimeToken)
		tc := &TurnContext{
			Bot: bot, ChatID: -304, RuntimeClient: client, Namespace: "bot:tg:-304", RunID: "r1",
			Message: &tb.Message{ID: 1, Chat: &tb.Chat{ID: -304}, Voice: &tb.Voice{File: tb.File{FileID: "v1"}}},
		}
		_, err = (&stageTelegramMediaTool{}).InvokableRun(WithTurnContext(t.Context(), tc), `{"file_id":"v1"}`)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), botToken)
		assert.NotContains(t, err.Error(), tgSrv.URL)
		assert.NotContains(t, err.Error(), "http://botapi:3000")
	})

	t.Run("runtime error never leaks runtime token or endpoint", func(t *testing.T) {
		tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/bot" + botToken + "/getFile":
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"file_id": "v2", "file_path": "voice/v2.ogg"}})
			case "/file/bot" + botToken + "/voice/v2.ogg":
				_, _ = w.Write([]byte("ogg-bytes"))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(tgSrv.Close)

		bot, err := tb.NewBot(tb.Settings{Token: botToken, URL: tgSrv.URL, Offline: true})
		require.NoError(t, err)
		rt, client := newFakeStageRuntime(t, runtimeToken)
		rt.failBash = func(runtimeBashRequest) (int, runtimeBashResponse) {
			return http.StatusOK, runtimeBashResponse{
				ExitCode: 1,
				Stderr:   "failed calling " + client.Endpoint + " with " + runtimeToken,
			}
		}
		tc := &TurnContext{
			Bot: bot, ChatID: -304, RuntimeClient: client, Namespace: "bot:tg:-304", RunID: "r2",
			Message: &tb.Message{ID: 2, Chat: &tb.Chat{ID: -304}, Voice: &tb.Voice{File: tb.File{FileID: "v2"}}},
		}
		_, err = (&stageTelegramMediaTool{}).InvokableRun(WithTurnContext(t.Context(), tc), `{"file_id":"v2"}`)
		require.ErrorIs(t, err, errStageMediaRuntimeFailed)
		assert.NotContains(t, err.Error(), runtimeToken)
		assert.NotContains(t, err.Error(), client.Endpoint)
		assert.NotContains(t, err.Error(), botToken)
	})
}

func TestStageTelegramMediaEdgeCases(t *testing.T) {
	t.Run("empty file writes cleanly without bash decode", func(t *testing.T) {
		tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/bottok/getFile":
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"file_id": "empty-doc", "file_size": 0, "file_path": "docs/empty.ogg"}})
			case "/file/bottok/docs/empty.ogg":
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(tgSrv.Close)

		bot, err := tb.NewBot(tb.Settings{Token: "tok", URL: tgSrv.URL, Offline: true})
		require.NoError(t, err)
		rt, client := newFakeStageRuntime(t, "rt-tok")
		tc := &TurnContext{
			Bot: bot, ChatID: -305, RuntimeClient: client, Namespace: "bot:tg:-305", RunID: "r-empty",
			Message: &tb.Message{ID: 1, Chat: &tb.Chat{ID: -305}, Document: &tb.Document{File: tb.File{FileID: "empty-doc"}, FileName: "会议录音 2026.m4a", MIME: "audio/mp4"}},
		}
		out, err := (&stageTelegramMediaTool{}).InvokableRun(WithTurnContext(t.Context(), tc), `{"file_id":"empty-doc"}`)
		require.NoError(t, err)

		var res stageTelegramMediaResult
		require.NoError(t, json.Unmarshal([]byte(out), &res))
		assert.Equal(t, int64(0), res.Bytes)
		assert.True(t, strings.HasPrefix(res.Path, stageMediaDir+"/tg_document_1_"))
		assert.True(t, strings.HasSuffix(res.Path, ".m4a"))
		rt.mu.Lock()
		assert.Empty(t, rt.files[res.Path])
		assert.Equal(t, 0, rt.bashCalls)
		rt.mu.Unlock()
	})

	t.Run("rejects oversized getFile response before downloading body", func(t *testing.T) {
		oldMax := stageMediaMaxBytesOverride
		stageMediaMaxBytesOverride = 100
		t.Cleanup(func() { stageMediaMaxBytesOverride = oldMax })

		downloaded := false
		tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/bottok/getFile":
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"file_id": "big-getfile", "file_size": 101, "file_path": "voice/v.ogg"}})
			default:
				downloaded = true
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		t.Cleanup(tgSrv.Close)

		bot, err := tb.NewBot(tb.Settings{Token: "tok", URL: tgSrv.URL, Offline: true})
		require.NoError(t, err)
		_, client := newFakeStageRuntime(t, "rt-tok")
		tc := &TurnContext{
			Bot: bot, ChatID: -305, RuntimeClient: client, Namespace: "bot:tg:-305", RunID: "r-big",
			Message: &tb.Message{ID: 2, Chat: &tb.Chat{ID: -305}, Voice: &tb.Voice{File: tb.File{FileID: "big-getfile"}}},
		}
		_, err = (&stageTelegramMediaTool{}).InvokableRun(WithTurnContext(t.Context(), tc), `{"file_id":"big-getfile"}`)
		require.ErrorIs(t, err, errStageMediaTooLarge)
		assert.False(t, downloaded)
	})

	t.Run("maps runtime SIGXFSZ exit code 153 to size limit error and cleans up", func(t *testing.T) {
		tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/bottok/getFile":
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"file_id": "fsize-vid", "file_size": 9, "file_path": "videos/v.mp4"}})
			case "/file/bottok/videos/v.mp4":
				_, _ = w.Write([]byte("123456789"))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(tgSrv.Close)

		bot, err := tb.NewBot(tb.Settings{Token: "tok", URL: tgSrv.URL, Offline: true})
		require.NoError(t, err)
		rt, client := newFakeStageRuntime(t, "rt-tok")
		first := true
		rt.failBash = func(req runtimeBashRequest) (int, runtimeBashResponse) {
			if first && !fakeCleanupCmdRe.MatchString(req.Command) {
				first = false
				return http.StatusOK, runtimeBashResponse{ExitCode: stageMediaSIGXFSZExitCode, Stderr: "File size limit exceeded"}
			}
			return 0, runtimeBashResponse{}
		}
		tc := &TurnContext{
			Bot: bot, ChatID: -305, RuntimeClient: client, Namespace: "bot:tg:-305", RunID: "r-fsize",
			Message: &tb.Message{ID: 3, Chat: &tb.Chat{ID: -305}, Video: &tb.Video{File: tb.File{FileID: "fsize-vid"}}},
		}
		_, err = (&stageTelegramMediaTool{}).InvokableRun(WithTurnContext(t.Context(), tc), `{"file_id":"fsize-vid"}`)
		require.ErrorIs(t, err, errStageMediaTooLarge)
		rt.mu.Lock()
		assert.Equal(t, 0, len(rt.files))
		assert.Equal(t, 1, rt.cleanupCalls)
		rt.mu.Unlock()
	})
}

func TestStageTelegramMediaStreamingWriteBytes(t *testing.T) {
	payload := bytes.Repeat([]byte{0x00, 0x01, 0xfe, 0xff, 'Z'}, 100)
	wantSHA := sha256.Sum256(payload)
	wantSHAHex := hex.EncodeToString(wantSHA[:])

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bottok/getFile":
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"result": map[string]any{
					"file_id":   body["file_id"],
					"file_path": "media/" + body["file_id"] + ".ogg",
				},
			})
		case "/file/bottok/media/v-stream.ogg":
			_, _ = w.Write(payload)
		case "/file/bottok/media/v-empty.ogg":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(tgSrv.Close)

	bot, err := tb.NewBot(tb.Settings{Token: "tok", URL: tgSrv.URL, Offline: true})
	require.NoError(t, err)
	rt, client := newFakeStageRuntime(t, "rt-secret")
	rt.enableWriteBytes = true

	chat := &tb.Chat{ID: -306}
	tc := &TurnContext{
		Bot: bot, ChatID: chat.ID, RuntimeClient: client, Namespace: "bot:tg:-306", RunID: "run-wb",
		Message: &tb.Message{ID: 10, Chat: chat, Voice: &tb.Voice{File: tb.File{FileID: "v-stream"}, MIME: "audio/ogg"}},
	}

	out, err := (&stageTelegramMediaTool{}).InvokableRun(WithTurnContext(t.Context(), tc), `{"file_id":"v-stream","filename":"clip.ogg"}`)
	require.NoError(t, err)
	var res stageTelegramMediaResult
	require.NoError(t, json.Unmarshal([]byte(out), &res))
	assert.Equal(t, stageMediaDir+"/clip.ogg", res.Path)
	assert.Equal(t, int64(len(payload)), res.Bytes)
	assert.Equal(t, wantSHAHex, res.SHA256)

	rt.mu.Lock()
	assert.Equal(t, payload, rt.files[res.Path])
	assert.Equal(t, 1, rt.writeBytesCalls)
	assert.Zero(t, rt.writeCalls)
	assert.Zero(t, rt.bashCalls)
	assert.Equal(t, "Bearer rt-secret", rt.lastWriteHeaders.Get("Authorization"))
	assert.Equal(t, "application/octet-stream", rt.lastWriteHeaders.Get("Content-Type"))
	assert.Equal(t, "bot:tg:-306", rt.lastWriteHeaders.Get("X-Runtime-Namespace"))
	assert.Equal(t, "run-wb", rt.lastWriteHeaders.Get("X-Runtime-Run-Id"))
	assert.Equal(t, "/workspace", rt.lastWriteHeaders.Get("X-Runtime-Cwd"))
	assert.Equal(t, stageMediaDir+"/clip.ogg", rt.lastWriteHeaders.Get("X-Runtime-Path"))
	assert.NotEmpty(t, rt.lastWriteHeaders.Get("X-Runtime-Max-Bytes"))
	rt.mu.Unlock()

	tcEmpty := &TurnContext{
		Bot: bot, ChatID: chat.ID, RuntimeClient: client, Namespace: "bot:tg:-306", RunID: "run-wb-empty",
		Message: &tb.Message{ID: 11, Chat: chat, Voice: &tb.Voice{File: tb.File{FileID: "v-empty"}, MIME: "audio/ogg"}},
	}
	outEmpty, err := (&stageTelegramMediaTool{}).InvokableRun(WithTurnContext(t.Context(), tcEmpty), `{"file_id":"v-empty","filename":"empty.ogg"}`)
	require.NoError(t, err)
	var emptyRes stageTelegramMediaResult
	require.NoError(t, json.Unmarshal([]byte(outEmpty), &emptyRes))
	assert.Zero(t, emptyRes.Bytes)
	assert.Empty(t, rt.files[emptyRes.Path])
}
