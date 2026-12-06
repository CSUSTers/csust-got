package agentv3

import (
	"encoding/json"
	"strconv"
	"sync"
	"testing"
	"time"

	"csust-got/config"
	"csust-got/orm"

	"github.com/alicebob/miniredis/v2/server"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
)

func TestAgentV3AlbumContextPreservesOrderDedupAndDirectReplyOnly(t *testing.T) {
	setupReplySessionRedis(t)
	oldWait := currentAlbumCompletionWait
	currentAlbumCompletionWait = 0
	t.Cleanup(func() { currentAlbumCompletionWait = oldWait })
	photo := func(id int, album, file string) *tb.Message {
		message := sessionMessage(id, 7, 0, "")
		message.AlbumID = album
		message.Photo = &tb.Photo{File: tb.File{FileID: file}}
		return message
	}
	for _, message := range []*tb.Message{photo(99, "current", "first"), photo(101, "current", "current-file"), photo(102, "other", "wrong-album"), photo(201, "reply", "reply-sibling")} {
		require.NoError(t, orm.SetMessage(message))
	}
	current := photo(100, "current", "current-file")
	current.ReplyTo = photo(200, "reply", "direct-reply")
	tc := &TurnContext{Message: current, V3: &AgentV3TurnState{renderCtx: t.Context()}}
	refs := collectAgentV3ImageRefs(tc, nil, nil)
	require.Equal(t, []orm.AgentV3ImageRef{{MessageID: 99, FileID: "first"}, {MessageID: 100, FileID: "current-file"}, {MessageID: 200, FileID: "direct-reply"}}, refs)
	require.Equal(t, "reply", current.ReplyTo.AlbumID)
}

func TestCurrentAlbumPollingBatchesAndReusesOneRedisConnection(t *testing.T) {
	mini := setupReplySessionRedis(t)
	oldWait, oldPoll, oldWindow := currentAlbumCompletionWait, currentAlbumCompletionPollInterval, currentAlbumSiblingWindow
	currentAlbumCompletionWait, currentAlbumCompletionPollInterval, currentAlbumSiblingWindow = 40*time.Millisecond, 10*time.Millisecond, 16
	t.Cleanup(func() {
		currentAlbumCompletionWait, currentAlbumCompletionPollInterval, currentAlbumSiblingWindow = oldWait, oldPoll, oldWindow
	})
	message := func(id int, album string) *tb.Message {
		return &tb.Message{ID: id, Chat: &tb.Chat{ID: -100}, AlbumID: album, Photo: &tb.Photo{File: tb.File{FileID: strconv.Itoa(id)}}}
	}
	require.NoError(t, orm.SetMessage(message(99, "current")))
	require.NoError(t, orm.SetMessage(message(102, "other")))
	lateData, err := json.Marshal(message(101, "current"))
	require.NoError(t, err)
	key := func(id int) string {
		return config.BotConfig.RedisConfig.KeyPrefix + "message_full:c-100:u" + strconv.Itoa(id)
	}
	var mu sync.Mutex
	var batches [][]string
	var gets int
	peers := make(map[*server.Peer]struct{})
	mini.Server().SetPreHook(func(peer *server.Peer, command string, args ...string) bool {
		mu.Lock()
		defer mu.Unlock()
		switch command {
		case "GET":
			gets++
		case "MGET":
			peers[peer] = struct{}{}
			batches = append(batches, append([]string(nil), args...))
			if len(batches) == 2 {
				mini.Set(key(101), string(lateData))
			}
		}
		return false
	})
	refs := collectAgentV3ImageRefs(&TurnContext{
		Message: message(100, "current"), V3: &AgentV3TurnState{renderCtx: t.Context()},
	}, nil, nil)
	require.Equal(t, []orm.AgentV3ImageRef{{MessageID: 99, FileID: "99"}, {MessageID: 100, FileID: "100"}, {MessageID: 101, FileID: "101"}}, refs)
	mu.Lock()
	defer mu.Unlock()
	require.Zero(t, gets)
	require.Len(t, peers, 1)
	require.GreaterOrEqual(t, len(batches), 2)
	for i, batch := range batches {
		require.NotContains(t, batch, key(100))
		if i > 0 {
			require.NotContains(t, batch, key(99))
			require.NotContains(t, batch, key(102))
		}
		if i > 1 {
			require.NotContains(t, batch, key(101))
		}
	}
}
