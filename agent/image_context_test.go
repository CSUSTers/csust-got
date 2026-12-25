package agentv3

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"csust-got/config"
	"csust-got/orm"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
)

var errTestImageContextBoom = errors.New("boom")

func TestBuildUserMessageBuildsMultimodalImageContext(t *testing.T) {
	oldEncoder := encodeTelegramPhotoDataURL
	encodeTelegramPhotoDataURL = func(_ *TurnContext, photo *tb.Photo) (string, error) {
		return "data:image/jpeg;base64," + photo.FileID, nil
	}
	defer func() { encodeTelegramPhotoDataURL = oldEncoder }()

	tc := &TurnContext{
		Message: &tb.Message{
			ID:    30,
			Photo: &tb.Photo{File: tb.File{FileID: "current"}},
			ReplyTo: &tb.Message{
				ID:    20,
				Photo: &tb.Photo{File: tb.File{FileID: "reply"}},
			},
		},
		Config: &config.AgentConfig{
			Model: &config.Model{
				Features: config.ModelFeatures{Image: true},
			},
			Features: config.FeatureSetting{Image: true},
		},
	}
	history := &RichHistory{
		ContextMessages: []*ContextMessage{{ID: 10, Text: "history"}},
		FullMessages: []*tb.Message{
			{
				ID:      10,
				Photo:   &tb.Photo{File: tb.File{FileID: "history"}},
				Caption: "history caption",
			},
		},
	}

	result := buildUserMessage("请总结一下", tc, history)

	require.Empty(t, result.Content)
	require.Len(t, result.UserInputMultiContent, 4)
	assert.Equal(t, schema.ChatMessagePartTypeText, result.UserInputMultiContent[0].Type)
	assert.Contains(t, result.UserInputMultiContent[0].Text, "Image Context:")
	assert.Contains(t, result.UserInputMultiContent[0].Text, "current message 30")
	assert.Contains(t, result.UserInputMultiContent[0].Text, "reply message 20")
	assert.Contains(t, result.UserInputMultiContent[0].Text, "context message 10")
	assert.Contains(t, result.UserInputMultiContent[0].Text, "history caption")

	require.NotNil(t, result.UserInputMultiContent[1].Image)
	require.NotNil(t, result.UserInputMultiContent[2].Image)
	require.NotNil(t, result.UserInputMultiContent[3].Image)
	assert.Equal(t, "data:image/jpeg;base64,current", *result.UserInputMultiContent[1].Image.URL)
	assert.Equal(t, "data:image/jpeg;base64,reply", *result.UserInputMultiContent[2].Image.URL)
	assert.Equal(t, "data:image/jpeg;base64,history", *result.UserInputMultiContent[3].Image.URL)
}

func TestBuildUserMessageSkipsBrokenImages(t *testing.T) {
	oldEncoder := encodeTelegramPhotoDataURL
	encodeTelegramPhotoDataURL = func(_ *TurnContext, photo *tb.Photo) (string, error) {
		if photo.FileID == "reply" {
			return "", errTestImageContextBoom
		}
		return "data:image/jpeg;base64," + photo.FileID, nil
	}
	defer func() { encodeTelegramPhotoDataURL = oldEncoder }()

	tc := &TurnContext{
		Message: &tb.Message{
			ID:    30,
			Photo: &tb.Photo{File: tb.File{FileID: "current"}},
			ReplyTo: &tb.Message{
				ID:    20,
				Photo: &tb.Photo{File: tb.File{FileID: "reply"}},
			},
		},
		Config: &config.AgentConfig{
			Model: &config.Model{
				Features: config.ModelFeatures{Image: true},
			},
			Features: config.FeatureSetting{Image: true},
		},
	}
	history := &RichHistory{
		FullMessages: []*tb.Message{
			{ID: 10, Photo: &tb.Photo{File: tb.File{FileID: "history"}}},
		},
	}

	result := buildUserMessage("继续", tc, history)

	require.Len(t, result.UserInputMultiContent, 3)
	assert.Contains(t, result.UserInputMultiContent[0].Text, "current message 30")
	assert.NotContains(t, result.UserInputMultiContent[0].Text, "reply message 20")
	assert.Contains(t, result.UserInputMultiContent[0].Text, "context message 10")
	assert.Equal(t, "data:image/jpeg;base64,current", *result.UserInputMultiContent[1].Image.URL)
	assert.Equal(t, "data:image/jpeg;base64,history", *result.UserInputMultiContent[2].Image.URL)
}

func TestBuildUserMessageFallsBackWhenMultimodalDisabled(t *testing.T) {
	tc := &TurnContext{
		Message: &tb.Message{
			ID:    30,
			Photo: &tb.Photo{File: tb.File{FileID: "current"}},
		},
		Config: &config.AgentConfig{
			Model: &config.Model{
				Features: config.ModelFeatures{Image: false},
			},
			Features: config.FeatureSetting{Image: true},
		},
	}

	result := buildUserMessage("hello", tc, nil)

	assert.Empty(t, result.UserInputMultiContent)
	assert.Contains(t, result.Content, "file_id: current")
}

func TestLoadCurrentAlbumMessagesCollectsSiblingMessages(t *testing.T) {
	oldReader := newAlbumMessageReader
	oldWait := currentAlbumCompletionWait
	oldPoll := currentAlbumCompletionPollInterval
	oldWindow := currentAlbumSiblingWindow
	defer func() {
		newAlbumMessageReader = oldReader
		currentAlbumCompletionWait = oldWait
		currentAlbumCompletionPollInterval = oldPoll
		currentAlbumSiblingWindow = oldWindow
	}()

	currentAlbumCompletionWait = 0
	currentAlbumCompletionPollInterval = 0
	currentAlbumSiblingWindow = 2
	reader := &testAlbumMessageReader{load: func(chatID int64, ids []int) (map[int]*tb.Message, error) {
		require.Equal(t, []int{98, 99, 101, 102}, ids)
		return map[int]*tb.Message{
			99:  {ID: 99, Chat: &tb.Chat{ID: chatID}, AlbumID: "album-1", Photo: &tb.Photo{File: tb.File{FileID: "photo"}}},
			101: {ID: 101, Chat: &tb.Chat{ID: chatID}, AlbumID: "album-1", Photo: &tb.Photo{File: tb.File{FileID: "photo"}}},
			102: {ID: 102, Chat: &tb.Chat{ID: chatID}, AlbumID: "album-2", Photo: &tb.Photo{File: tb.File{FileID: "other"}}},
		}, nil
	}}
	newAlbumMessageReader = func(context.Context) albumMessageReader {
		return reader
	}

	result := loadCurrentAlbumMessages(&tb.Message{
		ID:      100,
		Chat:    &tb.Chat{ID: 42},
		AlbumID: "album-1",
		Photo:   &tb.Photo{File: tb.File{FileID: "current"}},
	})

	require.Len(t, result, 3)
	assert.Equal(t, 99, result[0].ID)
	assert.Equal(t, 100, result[1].ID)
	assert.Equal(t, 101, result[2].ID)
	require.True(t, reader.closed)
}

type testAlbumMessageReader struct {
	load   func(int64, []int) (map[int]*tb.Message, error)
	closed bool
}

func (r *testAlbumMessageReader) GetMessages(chatID int64, ids []int) (map[int]*tb.Message, error) {
	return r.load(chatID, ids)
}

func (r *testAlbumMessageReader) Close() { r.closed = true }

func TestLoadHistoryUsesReplyChainAndStoredMessages(t *testing.T) {
	setupReplySessionRedis(t)
	stored := &tb.Message{
		ID:       10,
		Chat:     &tb.Chat{ID: 42},
		Sender:   &tb.User{ID: 7, FirstName: "Alice"},
		Unixtime: 100,
		Caption:  "stored",
		Photo:    &tb.Photo{File: tb.File{FileID: "stored"}},
	}
	require.NoError(t, orm.SetMessage(stored))
	require.NoError(t, orm.PushMessageToStream(stored))

	current := &tb.Message{
		ID:       30,
		Chat:     &tb.Chat{ID: 42},
		Sender:   &tb.User{ID: 8, FirstName: "Bob"},
		Unixtime: 300,
		Text:     "ask",
		ReplyTo: &tb.Message{
			ID:       20,
			Chat:     &tb.Chat{ID: 42},
			Sender:   &tb.User{ID: 7, FirstName: "Alice"},
			Unixtime: 200,
			Caption:  "reply",
			Photo:    &tb.Photo{File: tb.File{FileID: "reply"}},
		},
	}

	history, err := LoadHistory(t.Context(), nil, current, 10)
	require.NoError(t, err)
	require.Len(t, history.FullMessages, 2)
	assert.Equal(t, 10, history.FullMessages[0].ID)
	assert.Equal(t, "stored", history.FullMessages[0].Photo.FileID)
	assert.Equal(t, 20, history.FullMessages[1].ID)
	assert.Equal(t, "reply", history.FullMessages[1].Photo.FileID)
}

func TestSummarizeImageCaptionTruncatesLongCaptions(t *testing.T) {
	caption := strings.Repeat("a", 90)
	got := summarizeImageCaption(caption)
	assert.Len(t, got, 80)
	assert.True(t, strings.HasSuffix(got, "..."))

	cjk := strings.Repeat("图", 90)
	gotCJK := summarizeImageCaption(cjk)
	assert.True(t, utf8.ValidString(gotCJK))
	assert.Equal(t, 80, utf8.RuneCountInString(gotCJK))
	assert.True(t, strings.HasSuffix(gotCJK, "..."))
}

func TestImageContextUsesEffectiveModel(t *testing.T) {
	oldCfg := config.BotConfig
	t.Cleanup(func() { config.BotConfig = oldCfg })
	config.BotConfig = &config.Config{
		AgentV3: &config.AgentV3Config{
			Model: &config.Model{Features: config.ModelFeatures{Image: true, ImageBase64Raw: true}},
		},
	}
	tc := &TurnContext{
		Config: &config.AgentConfig{
			Model:    &config.Model{Features: config.ModelFeatures{Image: false, ImageBase64Raw: false}},
			Features: config.FeatureSetting{Image: true},
		},
	}
	assert.True(t, multimodalImageContextEnabled(tc))
	assert.True(t, imageBase64RawEnabled(tc))
}
