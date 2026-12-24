package orm

import (
	"context"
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
	return addAgentV3TokenUsage(ctx, agentV3TokenUsageKey(scope, at), strconv.FormatInt(scope.ChatID, 10), model, usage, at.AddDate(0, 0, keepDays))
}

// AgentV3AddSessionTokenUsage adds usage to the counters of the run and model in a conversation.
// The key of the conversation expires ttl after its last write.
func AgentV3AddSessionTokenUsage(ctx context.Context, scope AgentV3Scope, sessionID, runID, model string, usage AgentV3TokenUsage, ttl time.Duration) error {
	return addAgentV3TokenUsage(ctx, agentV3SessionTokenUsageKey(scope, sessionID), runID, model, usage, time.Now().Add(ttl))
}

func addAgentV3TokenUsage(ctx context.Context, key, owner, model string, usage AgentV3TokenUsage, expireAt time.Time) error {
	pipe := rc.TxPipeline()
	for name, n := range agentV3TokenCounters(&usage) {
		if *n != 0 {
			pipe.HIncrBy(ctx, key, owner+":"+model+":"+name, *n)
		}
	}
	pipe.ExpireAt(ctx, key, expireAt)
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
	chat := strconv.FormatInt(scope.ChatID, 10)
	for i, hash := range hashes {
		usage[i] = decodeAgentV3TokenUsage(hash.Val(), func(owner string) bool { return owner == chat })
	}
	return usage, nil
}

// AgentV3GetSessionTokenUsage loads the counters of a conversation per model, without those of exceptRun.
func AgentV3GetSessionTokenUsage(ctx context.Context, scope AgentV3Scope, sessionID, exceptRun string) (map[string]AgentV3TokenUsage, error) {
	fields, err := rc.HGetAll(ctx, agentV3SessionTokenUsageKey(scope, sessionID)).Result()
	return decodeAgentV3TokenUsage(fields, func(owner string) bool { return exceptRun == "" || owner != exceptRun }), err
}

// decodeAgentV3TokenUsage sums the counters of the wanted owners per model.
func decodeAgentV3TokenUsage(fields map[string]string, wanted func(owner string) bool) map[string]AgentV3TokenUsage {
	models := map[string]AgentV3TokenUsage{}
	for field, value := range fields {
		owner, rest, _ := strings.Cut(field, ":")
		// The model id can contain colons itself.
		end := strings.LastIndexByte(rest, ':')
		if end < 0 || !wanted(owner) {
			continue
		}
		usage := models[rest[:end]]
		counter := agentV3TokenCounters(&usage)[rest[end+1:]]
		n, err := strconv.ParseInt(value, 10, 64)
		if counter == nil || err != nil {
			continue
		}
		*counter += n
		models[rest[:end]] = usage
	}
	return models
}

func agentV3TokenUsageKey(scope AgentV3Scope, day time.Time) string {
	return agentV3BotKey(scope) + ":token_usage:" + day.Format(time.DateOnly)
}

func agentV3SessionTokenUsageKey(scope AgentV3Scope, sessionID string) string {
	return agentV3BaseKey(scope) + ":token_usage:" + sessionID
}
