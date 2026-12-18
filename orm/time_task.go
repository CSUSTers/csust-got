package orm

import (
	"context"
	"csust-got/log"
	"csust-got/util"
	"encoding/json"
	"strconv"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// TimeTaskKeyBody is the redis key for time task.
const TimeTaskKeyBody = "TIME_TASK_SET"

const defaultTimeTaskClaimLimit = 100

var claimDueTasksScript = redis.NewScript(`
local res = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, tonumber(ARGV[2]))
for i = 1, #res, 64 do
	local last = math.min(i + 63, #res)
	redis.call('ZREM', KEYS[1], unpack(res, i, last))
end
return res
`)

// TimeTaskKey returns the redis key for time task.
func TimeTaskKey() string {
	return wrapKey(TimeTaskKeyBody)
}

// Task is a struct stores the task info.
type Task struct {
	User   string `json:"u"`
	UserId int64  `json:"uid"`
	ChatId int64  `json:"cid"`
	Info   string `json:"i"`

	// ExecTime is the time when the task will be executed, MilliSecond and UTC.
	ExecTime int64 `json:"et"`
	// SetTime is the time when the task is added, MilliSecond and UTC.
	SetTime int64 `json:"st"`
}

// TaskNonced is Task with nonce.
type TaskNonced struct {
	*Task

	// Nonce is a random string to make sure the uniqueness of the task.
	Nonce []byte `json:"n"`
}

// RawTask is Task with serialized raw string.
type RawTask struct {
	Task

	Raw string `json:"raw"`
}

// NewTaskNonced return a TaskNonced with nonce.
func NewTaskNonced(t *Task) *TaskNonced {
	return &TaskNonced{
		Task:  t,
		Nonce: util.RandBytes(),
	}
}

// AddTasks adds tasks to redis.
func AddTasks(tasks ...*TaskNonced) error {
	if len(tasks) == 0 {
		return nil
	}

	zs := make([]redis.Z, 0, len(tasks))
	for _, t := range tasks {
		value, err := json.Marshal(t)
		if err != nil {
			log.Error("json marshal failed", zap.Error(err), zap.Any("task", t))
			return err
		}
		zs = append(zs, redis.Z{
			Score:  float64(t.ExecTime),
			Member: string(value),
		})
	}

	return rc.ZAdd(context.Background(), TimeTaskKey(), zs...).Err()
}

// ClaimDueTasks atomically claims up to limit due tasks (score <= maxScore) from Redis.
// Corrupt JSON entries are removed atomically by the Lua script and skipped individually.
func ClaimDueTasks(ctx context.Context, maxScore int64, limit int) (tasks []*RawTask, claimed int, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if limit <= 0 {
		limit = defaultTimeTaskClaimLimit
	}
	raws, err := claimDueTasksScript.Run(ctx, rc, []string{TimeTaskKey()}, strconv.FormatInt(maxScore, 10), limit).StringSlice()
	if err != nil {
		return nil, 0, err
	}
	tasks = make([]*RawTask, 0, len(raws))
	for _, raw := range raws {
		var t RawTask
		if err := json.Unmarshal([]byte(raw), &t.Task); err != nil {
			log.Error("skip corrupt time task", zap.String("raw", raw), zap.Error(err))
			continue
		}
		t.Raw = raw
		tasks = append(tasks, &t)
	}
	return tasks, len(raws), nil
}

// PruneExpiredTasks removes all tasks scheduled strictly before beforeMilli.
func PruneExpiredTasks(ctx context.Context, beforeMilli int64) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return rc.ZRemRangeByScore(ctx, TimeTaskKey(), "-inf", "("+strconv.FormatInt(beforeMilli, 10)).Result()
}
