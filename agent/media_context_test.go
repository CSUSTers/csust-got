package agentv3

import (
	"encoding/xml"
	"testing"

	"csust-got/config"
	"csust-got/orm"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
)

func TestContextAndXMLIncludeAllTelegramMediaTypes(t *testing.T) {
	chat := &tb.Chat{ID: -200}
	tests := []struct {
		name         string
		msg          *tb.Message
		wantType     string
		wantContains []string
	}{
		{
			name: "voice without caption",
			msg: &tb.Message{
				ID: 10, Chat: chat, Sender: &tb.User{Username: "alice"},
				Voice: &tb.Voice{File: tb.File{FileID: "voice-id-1", FileSize: 18432}, Duration: 12, MIME: "audio/ogg"},
			},
			wantType: contextMessageTypeVoice,
			wantContains: []string{
				`type="voice"`, `file_id="voice-id-1"`, `mime="audio/ogg"`, `duration="12"`, `file_size="18432"`,
			},
		},
		{
			name: "audio with caption and metadata",
			msg: &tb.Message{
				ID: 11, Chat: chat, Sender: &tb.User{Username: "bob"}, Caption: "请转写",
				Audio: &tb.Audio{
					File: tb.File{FileID: "audio-id-2", FileSize: 3456789}, Duration: 185,
					MIME: "audio/mpeg", FileName: "meeting.mp3", Title: "Weekly Sync", Performer: "Team",
				},
			},
			wantType: contextMessageTypeAudio,
			wantContains: []string{
				`type="audio"`, `file_id="audio-id-2"`, `mime="audio/mpeg"`, `duration="185"`,
				`file_name="meeting.mp3"`, `file_size="3456789"`, `title="Weekly Sync"`, `performer="Team"`, "请转写",
			},
		},
		{
			name: "video without caption",
			msg: &tb.Message{
				ID: 12, Chat: chat, Sender: &tb.User{Username: "carol"},
				Video: &tb.Video{
					File: tb.File{FileID: "video-id-3", FileSize: 10485760}, Duration: 42,
					MIME: "video/mp4", FileName: "demo.mp4",
				},
			},
			wantType: contextMessageTypeVideo,
			wantContains: []string{
				`type="video"`, `file_id="video-id-3"`, `mime="video/mp4"`, `duration="42"`,
				`file_name="demo.mp4"`, `file_size="10485760"`,
			},
		},
		{
			name: "video note",
			msg: &tb.Message{
				ID: 13, Chat: chat, Sender: &tb.User{Username: "dave"},
				VideoNote: &tb.VideoNote{File: tb.File{FileID: "videonote-id-4", FileSize: 524288}, Duration: 15},
			},
			wantType: contextMessageTypeVideoNote,
			wantContains: []string{
				`type="video_note"`, `file_id="videonote-id-4"`, `duration="15"`, `file_size="524288"`,
			},
		},
		{
			name: "document with file size and xml special chars",
			msg: &tb.Message{
				ID: 14, Chat: chat, Sender: &tb.User{Username: "erin"}, Caption: "附件说明",
				Document: &tb.Document{
					File: tb.File{FileID: "doc-id-5", FileSize: 4096}, MIME: "audio/wav", FileName: `a&b<1>.wav`,
				},
			},
			wantType: contextMessageTypeDocument,
			wantContains: []string{
				`type="document"`, `file_id="doc-id-5"`, `mime="audio/wav"`, `file_name="a&amp;b&lt;1&gt;.wav"`, `file_size="4096"`, "附件说明",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctxMsg := contextMessageFromTelegram(tt.msg)
			require.NotNil(t, ctxMsg)
			assert.Equal(t, tt.wantType, ctxMsg.Type)
			require.NotNil(t, ctxMsg.Media)

			xmlOut := FormatContextMessagesWithXml([]*ContextMessage{ctxMsg})
			for _, want := range tt.wantContains {
				assert.Contains(t, xmlOut, want)
			}
			var parsed struct {
				XMLName xml.Name `xml:"messages"`
			}
			require.NoError(t, xml.Unmarshal([]byte(xmlOut), &parsed), "context XML must remain well-formed")

			textOut := FormatContextMessages([]*ContextMessage{ctxMsg})
			assert.Contains(t, textOut, ctxMsg.Media.FileID)

			singleOut := FormatSingleTbMessage(tt.msg, "reply_to_message")
			for _, want := range tt.wantContains {
				assert.Contains(t, singleOut, want)
			}
		})
	}
}

func TestBuildUserMessageAndReplySessionExposeAudioVideoHints(t *testing.T) {
	current := &tb.Message{
		ID:      20,
		Chat:    &tb.Chat{ID: -201},
		Sender:  &tb.User{ID: 7, Username: "alice"},
		Caption: "请转写这个音频",
		Audio: &tb.Audio{
			File: tb.File{FileID: "cur-audio-id", FileSize: 2048}, Duration: 9, MIME: "audio/mpeg", FileName: "clip.mp3",
		},
		ReplyTo: &tb.Message{
			ID:     19,
			Chat:   &tb.Chat{ID: -201},
			Sender: &tb.User{ID: 8, Username: "bob"},
			Voice:  &tb.Voice{File: tb.File{FileID: "reply-voice-id", FileSize: 1024}, Duration: 5, MIME: "audio/ogg"},
		},
	}

	tc := &TurnContext{
		Message: current,
		Config:  &config.AgentConfig{ContextMode: "chat"},
	}
	plain := buildUserMessage("请处理", tc, nil)
	assert.Contains(t, plain.Content, "cur-audio-id")
	assert.Contains(t, plain.Content, "clip.mp3")
	assert.Contains(t, plain.Content, "duration: 9s")
	assert.Contains(t, plain.Content, "file_size: 2048")
	assert.Contains(t, plain.Content, "reply-voice-id")
	assert.Contains(t, plain.Content, "duration: 5s")

	v3Msg, err := buildAgentV3UserMessage(&CompiledAgent{}, tc, nil, nil)
	require.NoError(t, err)
	assert.Contains(t, v3Msg.Content, "cur-audio-id")
	assert.Contains(t, v3Msg.Content, "reply-voice-id")

	replyBlockText := replySessionRenderedMessageText(current)
	assert.Contains(t, replyBlockText, "cur-audio-id")
	assert.Contains(t, replyBlockText, "audio/mpeg")
}

func TestGetContextAndGetMessageExposeStoredVoiceAndVideo(t *testing.T) {
	setupReplySessionRedis(t)

	chat := &tb.Chat{ID: -202}
	voiceMsg := &tb.Message{
		ID: 301, Chat: chat, Sender: &tb.User{Username: "alice"},
		Voice: &tb.Voice{File: tb.File{FileID: "stored-voice-id", FileSize: 9999}, Duration: 18, MIME: "audio/ogg"},
	}
	videoMsg := &tb.Message{
		ID: 302, Chat: chat, Sender: &tb.User{Username: "bob"},
		Video: &tb.Video{File: tb.File{FileID: "stored-video-id", FileSize: 88888}, Duration: 30, MIME: "video/mp4", FileName: "clip.mp4"},
	}
	for _, msg := range []*tb.Message{voiceMsg, videoMsg} {
		require.NoError(t, orm.PushMessageToStream(msg))
		require.NoError(t, orm.SetMessage(msg))
	}

	tc := &TurnContext{
		ChatID:  chat.ID,
		Message: &tb.Message{ID: 303, Chat: chat, Sender: &tb.User{Username: "caller"}},
	}
	ctx := WithTurnContext(t.Context(), tc)

	contextOut, err := (&getContextTool{}).InvokableRun(ctx, `{"limit":10}`)
	require.NoError(t, err)
	assert.Contains(t, contextOut, `type="voice"`)
	assert.Contains(t, contextOut, `file_id="stored-voice-id"`)
	assert.Contains(t, contextOut, `duration="18"`)
	assert.Contains(t, contextOut, `type="video"`)
	assert.Contains(t, contextOut, `file_id="stored-video-id"`)
	assert.Contains(t, contextOut, `file_name="clip.mp4"`)

	msgOut, err := (&getMessageTool{}).InvokableRun(ctx, `{"message_id":301}`)
	require.NoError(t, err)
	assert.Contains(t, msgOut, `file_id="stored-voice-id"`)
	assert.Contains(t, msgOut, `mime="audio/ogg"`)
}
