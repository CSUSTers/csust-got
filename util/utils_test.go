package util

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"csust-got/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
)

func TestUTF16Len(t *testing.T) {
	tests := []struct {
		name string
		text string
		want int
	}{
		{"empty", "", 0},
		{"ascii", "hello", 5},
		{"cjk is one unit each", "你好", 2},
		{"astral emoji is two units", "😀", 2},
		{"mixed", "a😀b", 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, UTF16Len(tt.text))
		})
	}
}

func TestFloodRetryAfterIgnoresOtherErrors(t *testing.T) {
	for _, err := range []error{nil, tb.ErrTooLongMessage, tb.ErrMessageNotModified} {
		wait, flooded := FloodRetryAfter(err)
		assert.False(t, flooded)
		assert.Zero(t, wait)
	}
}

func TestGetNameHandlesNilAndFormatsNames(t *testing.T) {
	assert.Equal(t, "", GetName(nil))
	assert.Equal(t, "Alice", GetName(&tb.User{FirstName: "Alice"}))
	assert.Equal(t, "Alice Smith", GetName(&tb.User{FirstName: "Alice", LastName: "Smith"}))
}

func TestCanRestrictMembers(t *testing.T) {
	for member, want := range map[string]bool{
		`{"status":"creator","is_anonymous":false}`:               true,
		`{"status":"administrator","can_restrict_members":true}`:  true,
		`{"status":"administrator","can_restrict_members":false}`: false,
		`{"status":"member"}`:                                     false,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":%s}`, member)
		}))
		t.Cleanup(server.Close)
		bot, err := tb.NewBot(tb.Settings{Token: "fixture", Offline: true, URL: server.URL})
		require.NoError(t, err)
		old := config.BotConfig
		config.BotConfig = &config.Config{Bot: bot}
		t.Cleanup(func() { config.BotConfig = old })
		require.Equal(t, want, CanRestrictMembers(&tb.Chat{ID: -100}, &tb.User{ID: 7}), member)
	}
}
