package store

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"csust-got/config"
	"csust-got/log"
	"csust-got/orm"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	. "gopkg.in/telebot.v3"
)

func setupStoreRedis(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	mr := miniredis.RunT(t)
	oldCfg := config.BotConfig
	cfg := config.NewBotConfig()
	cfg.RedisConfig.RedisAddr = mr.Addr()
	cfg.RedisConfig.KeyPrefix = "store-test:"
	config.BotConfig = cfg
	orm.InitRedis()
	log.InitLogger()
	t.Cleanup(func() {
		_ = orm.Close()
		config.BotConfig = oldCfg
		if oldCfg != nil && oldCfg.RedisConfig != nil && oldCfg.RedisConfig.RedisAddr != "" {
			orm.InitRedis()
		}
	})
	return mr
}

func TestTimeTaskPrunesExpiredSkipsCorruptAndRecoversPanic(t *testing.T) {
	mr := setupStoreRedis(t)
	now := time.Now()

	// Seed an expired task (> TaskDeadTime ago), a corrupt JSON poison pill, a panicking task, and a valid task.
	expired := orm.NewTaskNonced(&Task{ChatId: -100, UserId: 1, Info: "expired", ExecTime: now.Add(-TaskDeadTime - time.Minute).UnixMilli()})
	require.NoError(t, orm.AddTasks(expired))
	_, err := mr.ZAdd(orm.TimeTaskKey(), float64(now.Add(-time.Second).UnixMilli()), "{corrupt-json")
	require.NoError(t, err)
	panicker := orm.NewTaskNonced(&Task{ChatId: -100, UserId: 2, Info: "panic", ExecTime: now.Add(-200 * time.Millisecond).UnixMilli()})
	valid := orm.NewTaskNonced(&Task{ChatId: -100, UserId: 3, Info: "valid", ExecTime: now.Add(-100 * time.Millisecond).UnixMilli()})
	require.NoError(t, orm.AddTasks(panicker, valid))

	var mu sync.Mutex
	var executed []string
	runner := NewTimeTask(func(task *Task) {
		if task.Info == "panic" {
			panic("boom")
		}
		mu.Lock()
		executed = append(executed, task.Info)
		mu.Unlock()
	})
	runner.pollInterval = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runner.Start(ctx)
	defer runner.Stop()

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(executed) == 1 && executed[0] == "valid"
	}, 2*time.Second, 10*time.Millisecond)

	// Verify another task added after panic still executes cleanly.
	require.NoError(t, runner.AddTask(&Task{ChatId: -100, UserId: 4, Info: "after-panic", ExecTime: time.Now().UnixMilli()}))
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(executed) == 2 && executed[1] == "after-panic"
	}, 2*time.Second, 10*time.Millisecond)
}

func TestDeleteMsgQueueDecodesMinimalAndLegacyPayloads(t *testing.T) {
	minimalRaw, err := json.Marshal(deleteMsgPayload{ChatID: -100, MsgID: 42, Retry: 2})
	require.NoError(t, err)
	item, ok := decodeDeleteMsgItem(string(minimalRaw))
	require.True(t, ok)
	require.Equal(t, int64(-100), item.msg.Chat.ID)
	require.Equal(t, 42, item.msg.ID)
	require.Equal(t, 2, item.retry)

	legacyRaw, err := json.Marshal(&Message{ID: 77, Chat: &Chat{ID: -200}, Text: "legacy payload"})
	require.NoError(t, err)
	legacyItem, ok := decodeDeleteMsgItem(string(legacyRaw))
	require.True(t, ok)
	require.Equal(t, int64(-200), legacyItem.msg.Chat.ID)
	require.Equal(t, 77, legacyItem.msg.ID)
	require.Zero(t, legacyItem.retry)

	_, ok = decodeDeleteMsgItem("{bad-json")
	require.False(t, ok)

	retryable, _ := isRetryableDeleteErr(&Error{Code: 400, Description: "message to delete not found"})
	require.False(t, retryable)
	retryable, delay := isRetryableDeleteErr(FloodError{RetryAfter: 7})
	require.True(t, retryable)
	require.Equal(t, 7*time.Second, delay)
	retryable, _ = isRetryableDeleteErr(context.DeadlineExceeded)
	require.True(t, retryable)
}

func TestDeleteMsgQueueProcessNilSafe(t *testing.T) {
	q := &DeleteMsgQueue{}
	require.NoError(t, q.process(nil))
	require.NoError(t, q.process(&Message{ID: 1}))
}
