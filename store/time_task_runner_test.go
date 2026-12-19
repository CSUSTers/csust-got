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

func TestTimeTaskKeepsTasksInRedisUntilExecutionCompletes(t *testing.T) {
	mr := setupStoreRedis(t)
	now := time.Now().Add(-time.Second).UnixMilli()
	const totalTasks = 12
	for i := range totalTasks {
		require.NoError(t, orm.AddTasks(orm.NewTaskNonced(&Task{
			ChatId:   -100,
			UserId:   int64(i + 1),
			Info:     "reminder",
			ExecTime: now + int64(i),
		})))
	}

	started := make(chan int64, totalTasks)
	release := make(chan struct{})
	var mu sync.Mutex
	counts := make(map[int64]int, totalTasks)

	runner := NewTimeTask(func(task *Task) {
		mu.Lock()
		counts[task.UserId]++
		mu.Unlock()
		started <- task.UserId
		<-release
	})
	runner.pollInterval = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runner.Start(ctx)
	defer runner.Stop()

	for range timeTaskMaxWorkers {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for workers to start")
		}
	}

	// Wait across a couple of poll intervals while all workers are blocked in-flight.
	time.Sleep(60 * time.Millisecond)

	members, err := mr.ZMembers(orm.TimeTaskKey())
	require.NoError(t, err)
	require.Len(t, members, totalTasks)

	mu.Lock()
	require.Len(t, counts, timeTaskMaxWorkers)
	for _, n := range counts {
		require.Equal(t, 1, n)
	}
	mu.Unlock()

	close(release)
	require.Eventually(t, func() bool {
		return !mr.Exists(orm.TimeTaskKey())
	}, 2*time.Second, 10*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, counts, totalTasks)
	for _, n := range counts {
		require.Equal(t, 1, n)
	}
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
