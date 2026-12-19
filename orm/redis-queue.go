package orm

import (
	"context"
	"encoding/json"

	"github.com/redis/go-redis/v9"
)

const defaultPopQueueLimit = 100

var popQueueScript = redis.NewScript(`
local res = redis.call('ZRANGEBYSCORE', KEYS[1], ARGV[1], ARGV[2], 'LIMIT', 0, tonumber(ARGV[3]))
for i = 1, #res, 64 do
	local last = math.min(i + 63, #res)
	redis.call('ZREM', KEYS[1], unpack(res, i, last))
end
return res
`)

// PushQueue pushes sth to a queue.
func PushQueue(key string, value any, score int64) error {
	member, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return rc.ZAdd(context.Background(), wrapKey(key), redis.Z{
		Score:  float64(score),
		Member: string(member),
	}).Err()
}

// RemoveFromQueue removes sth from a queue.
func RemoveFromQueue(key string, value any) error {
	member, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return rc.ZRem(context.Background(), wrapKey(key), string(member)).Err()
}

// PopQueue atomically pops up to limit items from a queue whose score is in [from, to].
func PopQueue(ctx context.Context, key string, from, to int64, limit int) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if limit <= 0 {
		limit = defaultPopQueueLimit
	}
	return popQueueScript.Run(ctx, rc, []string{wrapKey(key)}, from, to, limit).StringSlice()
}
