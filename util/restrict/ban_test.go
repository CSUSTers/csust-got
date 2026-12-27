package restrict

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"csust-got/config"

	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v4"
)

func TestBanPermissions(t *testing.T) {
	var request struct{ Permissions map[string]bool }
	mux := http.NewServeMux()
	mux.HandleFunc("/botfixture/restrictChatMember", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	bot, err := tb.NewBot(tb.Settings{Offline: true, Token: "fixture", URL: server.URL})
	require.NoError(t, err)
	old := config.BotConfig
	config.BotConfig = &config.Config{Bot: bot}
	t.Cleanup(func() { config.BotConfig = old })

	chat := &tb.Chat{ID: -100}
	member := &tb.ChatMember{User: &tb.User{ID: 42}}
	require.True(t, softBan(chat, member))
	for _, key := range []string{"can_send_messages", "can_send_audios", "can_send_documents", "can_send_photos",
		"can_send_videos", "can_send_video_notes", "can_send_voice_notes", "can_react_to_messages"} {
		require.True(t, request.Permissions[key], key)
	}
	for _, key := range []string{"can_send_other_messages", "can_send_polls", "can_add_web_page_previews"} {
		require.False(t, request.Permissions[key], key)
	}
	request.Permissions = nil
	require.True(t, hardBan(chat, member))
	require.NotEmpty(t, request.Permissions)
	for key, allowed := range request.Permissions {
		require.False(t, allowed, key)
	}
}
