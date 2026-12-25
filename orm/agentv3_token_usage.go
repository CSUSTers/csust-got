package orm

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// agentV3TokenUsageDays is how many days the model calls are kept and shown.
const agentV3TokenUsageDays = 30

// AgentV3TokenUsage is one finished model call with the tokens that the provider reported for it.
type AgentV3TokenUsage struct {
	AskedAt    time.Time `json:"asked_at"` // When the turn began, the same for all of its calls.
	SessionID  string    `json:"session_id"`
	Question   string    `json:"question"` // Who asked, and how the question begins.
	Model      string    `json:"model"`
	Prompt     int64     `json:"prompt"`
	Cached     int64     `json:"cached"`
	Completion int64     `json:"completion"`
	Reasoning  int64     `json:"reasoning"`
}

// AgentV3AddTokenUsage appends a call to the list of the chat for the day of its question.
func AgentV3AddTokenUsage(ctx context.Context, scope AgentV3Scope, call AgentV3TokenUsage) error {
	data, err := json.Marshal(call)
	if err != nil {
		return err
	}
	key := agentV3TokenUsageKey(scope, call.AskedAt)
	pipe := rc.TxPipeline()
	pipe.RPush(ctx, key, data)
	pipe.Expire(ctx, key, agentV3TokenUsageDays*24*time.Hour)
	_, err = pipe.Exec(ctx)
	return err
}

// AgentV3GetTokenUsage loads the calls of the chat for each of the last 30 days, today being the last one.
func AgentV3GetTokenUsage(ctx context.Context, scope AgentV3Scope, today time.Time) ([][]AgentV3TokenUsage, error) {
	pipe := rc.Pipeline()
	lists := make([]*redis.StringSliceCmd, agentV3TokenUsageDays)
	for i := range lists {
		lists[i] = pipe.LRange(ctx, agentV3TokenUsageKey(scope, today.AddDate(0, 0, i+1-len(lists))), 0, -1)
	}
	_, err := pipe.Exec(ctx)
	days := make([][]AgentV3TokenUsage, len(lists))
	for i, list := range lists {
		days[i] = make([]AgentV3TokenUsage, len(list.Val()))
		for j, data := range list.Val() {
			err = errors.Join(err, json.Unmarshal([]byte(data), &days[i][j]))
		}
	}
	return days, err
}

func agentV3TokenUsageKey(scope AgentV3Scope, day time.Time) string {
	return agentV3BaseKey(scope) + ":token_usage:" + day.Format(time.DateOnly)
}
