package restrict

import (
	"sync"
	"testing"
	"time"

	"csust-got/config"

	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
	. "gopkg.in/telebot.v3"
)

func TestBanAndGetMessageNilReplyDoesNotPanic(t *testing.T) {
	msgNoReply := &Message{
		Chat:   &Chat{ID: 1},
		Sender: &User{ID: 2},
	}
	require.NotPanics(t, func() {
		got := banAndGetMessage(msgNoReply, nil, true, time.Minute)
		require.Equal(t, "ban 谁呀，咋 ban 呀， 你到底会不会用啊:)", got)
	})

	msgNilReplySender := &Message{
		Chat:    &Chat{ID: 1},
		Sender:  &User{ID: 2},
		ReplyTo: &Message{ID: 10},
	}
	require.NotPanics(t, func() {
		got := banAndGetMessage(msgNilReplySender, nil, true, time.Minute)
		require.NotEmpty(t, got)
	})
}

func TestFakeBanNilReplySenderDoesNotPanic(t *testing.T) {
	origConfig := config.BotConfig
	t.Cleanup(func() { config.BotConfig = origConfig })

	config.BotConfig = config.NewBotConfig()
	config.BotConfig.RestrictConfig.KillSeconds = 300

	tests := []struct {
		name string
		msg  *Message
	}{
		{
			name: "nil message",
			msg:  nil,
		},
		{
			name: "nil reply",
			msg: &Message{
				Chat:   &Chat{ID: 1},
				Sender: &User{ID: 2},
			},
		},
		{
			name: "nil reply sender",
			msg: &Message{
				Chat:    &Chat{ID: 1},
				Sender:  &User{ID: 2},
				ReplyTo: &Message{ID: 10},
			},
		},
		{
			name: "nil sender",
			msg: &Message{
				Chat:    &Chat{ID: 1},
				ReplyTo: &Message{ID: 10, Sender: &User{ID: 3}},
			},
		},
		{
			name: "nil chat",
			msg: &Message{
				Sender:  &User{ID: 2},
				ReplyTo: &Message{ID: 10, Sender: &User{ID: 3}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				msg, ok := fakeBanCheckMessage(tt.msg, time.Minute)
				require.False(t, ok)
				require.NotEmpty(t, msg)
			})
		})
	}

	require.NotPanics(t, func() {
		ExecFakeBan(&Message{ReplyTo: &Message{ID: 10}}, time.Minute)
	})
}

func TestCheckRateExpiredMessageUsesSubsecondNanos(t *testing.T) {
	origConfig := config.BotConfig
	t.Cleanup(func() { config.BotConfig = origConfig })

	config.BotConfig = config.NewBotConfig()
	config.BotConfig.RateLimitConfig.ExpireTime = time.Second
	config.BotConfig.RateLimitConfig.Cost = 1

	limiter := rate.NewLimiter(rate.Limit(1), 1)
	oldUnix := time.Now().Add(-10 * time.Minute).Unix()
	m1 := &Message{Unixtime: oldUnix}
	m2 := &Message{Unixtime: oldUnix}

	require.True(t, checkRate(m1, limiter))
	require.False(t, checkRate(m2, limiter))
}

func TestCheckLimitConcurrentAccess(t *testing.T) {
	origConfig := config.BotConfig
	t.Cleanup(func() {
		config.BotConfig = origConfig
		limitMu.Lock()
		limitMap = make(map[string]*rateEntry, 16)
		lastEvict = time.Time{}
		limitMu.Unlock()
	})

	config.BotConfig = config.NewBotConfig()
	config.BotConfig.RateLimitConfig.Limit = 1000
	config.BotConfig.RateLimitConfig.MaxToken = 1000
	config.BotConfig.RateLimitConfig.Cost = 1
	config.BotConfig.RateLimitConfig.ExpireTime = time.Minute

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := &Message{
				Chat:     &Chat{ID: int64(i % 4)},
				Sender:   &User{ID: int64(i)},
				Unixtime: time.Now().Unix(),
			}
			require.True(t, CheckLimit(m))
			require.True(t, CheckLimit(m))
		}()
	}
	wg.Wait()
}

func TestCheckLimitChargesFirstMessageAndEvictsStaleEntries(t *testing.T) {
	origConfig := config.BotConfig
	t.Cleanup(func() {
		config.BotConfig = origConfig
		limitMu.Lock()
		limitMap = make(map[string]*rateEntry, 16)
		lastEvict = time.Time{}
		limitMu.Unlock()
	})

	config.BotConfig = config.NewBotConfig()
	config.BotConfig.RateLimitConfig.Limit = 0.001
	config.BotConfig.RateLimitConfig.MaxToken = 1
	config.BotConfig.RateLimitConfig.Cost = 1
	config.BotConfig.RateLimitConfig.ExpireTime = time.Minute

	now := time.Now()
	limitMu.Lock()
	limitMap["stale:1"] = &rateEntry{limiter: rate.NewLimiter(1, 1), lastSeen: now.Add(-time.Hour)}
	lastEvict = now.Add(-time.Hour)
	limitMu.Unlock()

	msg := &Message{
		Chat:     &Chat{ID: 100},
		Sender:   &User{ID: 200},
		Unixtime: now.Unix(),
	}
	require.True(t, CheckLimit(msg))

	limitMu.Lock()
	_, staleExists := limitMap["stale:1"]
	entry := limitMap["100:200"]
	limitMu.Unlock()
	require.False(t, staleExists)
	require.NotNil(t, entry)
	require.False(t, checkRate(msg, entry.limiter))
}
