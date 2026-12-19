package orm

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

var toggleBoolScript = redis.NewScript(`
local raw = redis.call('GET', KEYS[1])
local cur = 0
if raw ~= false then
	cur = tonumber(raw)
	if cur == nil then
		return redis.error_reply('ERR value is not an integer')
	end
end
local nextVal = cur > 0 and '0' or '1'
redis.call('SET', KEYS[1], nextVal)
return tonumber(nextVal)
`)

// GetBool gets a bool type value from a key in the redis storage.
func GetBool(key string) (bool, error) {
	enable, err := rc.Get(context.Background(), key).Int()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	return enable > 0, err
}

// WriteBool writes a bool type value to a key in the redis storage.
func WriteBool(key string, value bool, expiration time.Duration) error {
	newI := 0
	if value {
		newI = 1
	}
	return rc.Set(context.Background(), key, newI, expiration).Err()
}

// ToggleBool atomically toggles a bool type value in the redis storage.
func ToggleBool(key string) error {
	return toggleBoolScript.Run(context.Background(), rc, []string{key}).Err()
}

// GetTTL gets key expire duration.
func GetTTL(key string) (time.Duration, error) {
	sec, err := rc.TTL(context.Background(), key).Result()
	if err != nil || sec < 0 {
		return 0, err
	}
	return sec, nil
}
