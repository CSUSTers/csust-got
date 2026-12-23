package orm

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// AgentV3TokenUsage counts model calls and the tokens that the provider reported for them.
type AgentV3TokenUsage struct {
	Calls      int64
	Unreported int64
	Prompt     int64
	Cached     int64
	Completion int64
	Reasoning  int64
}

// Add returns the sum of both counts.
func (u AgentV3TokenUsage) Add(v AgentV3TokenUsage) AgentV3TokenUsage {
	return AgentV3TokenUsage{
		Calls:      u.Calls + v.Calls,
		Unreported: u.Unreported + v.Unreported,
		Prompt:     u.Prompt + v.Prompt,
		Cached:     u.Cached + v.Cached,
		Completion: u.Completion + v.Completion,
		Reasoning:  u.Reasoning + v.Reasoning,
	}
}

func agentV3TokenCounters(u *AgentV3TokenUsage) map[string]*int64 {
	return map[string]*int64{
		"calls":      &u.Calls,
		"unreported": &u.Unreported,
		"prompt":     &u.Prompt,
		"cached":     &u.Cached,
		"completion": &u.Completion,
		"reasoning":  &u.Reasoning,
	}
}

// AgentV3AddTokenUsage adds usage to the counters of the chat and model for the day of at.
// The key of that day expires keepDays after its last write.
func AgentV3AddTokenUsage(ctx context.Context, scope AgentV3Scope, at time.Time, model string, usage AgentV3TokenUsage, keepDays int) error {
	key := agentV3TokenUsageKey(scope, at)
	pipe := rc.TxPipeline()
	for name, n := range agentV3TokenCounters(&usage) {
		if *n != 0 {
			pipe.HIncrBy(ctx, key, fmt.Sprintf("%d:%s:%s", scope.ChatID, model, name), *n)
		}
	}
	pipe.ExpireAt(ctx, key, at.AddDate(0, 0, keepDays))
	_, err := pipe.Exec(ctx)
	return err
}

// AgentV3GetTokenUsage loads the counters of the chat per model for the last days, starting with today.
func AgentV3GetTokenUsage(ctx context.Context, scope AgentV3Scope, today time.Time, days int) ([]map[string]AgentV3TokenUsage, error) {
	pipe := rc.Pipeline()
	hashes := make([]*redis.MapStringStringCmd, days)
	for i := range hashes {
		hashes[i] = pipe.HGetAll(ctx, agentV3TokenUsageKey(scope, today.AddDate(0, 0, -i)))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	usage := make([]map[string]AgentV3TokenUsage, days)
	for i, hash := range hashes {
		usage[i] = decodeAgentV3TokenUsage(hash.Val(), scope.ChatID)
	}
	return usage, nil
}

func decodeAgentV3TokenUsage(fields map[string]string, chatID int64) map[string]AgentV3TokenUsage {
	models := map[string]AgentV3TokenUsage{}
	chat := strconv.FormatInt(chatID, 10) + ":"
	for field, value := range fields {
		rest, ok := strings.CutPrefix(field, chat)
		// The model id can contain colons itself.
		end := strings.LastIndexByte(rest, ':')
		if !ok || end < 0 {
			continue
		}
		usage := models[rest[:end]]
		counter := agentV3TokenCounters(&usage)[rest[end+1:]]
		n, err := strconv.ParseInt(value, 10, 64)
		if counter == nil || err != nil {
			continue
		}
		*counter = n
		models[rest[:end]] = usage
	}
	return models
}

func agentV3TokenUsageKey(scope AgentV3Scope, day time.Time) string {
	return agentV3BotKey(scope) + ":token_usage:" + day.Format(time.DateOnly)
}
