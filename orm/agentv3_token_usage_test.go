package orm

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAgentV3TokenUsagePerDayChatAndModel(t *testing.T) {
	mini := setupAgentV3Redis(t)
	today := time.Now().UTC()
	yesterday := today.AddDate(0, 0, -1)
	scope := AgentV3Scope{Bot: "bot", Platform: "tg", ChatID: -100}
	usage := AgentV3TokenUsage{Calls: 1, Prompt: 1000, Cached: 600, Completion: 50, Reasoning: 20}
	unreported := AgentV3TokenUsage{Calls: 1, Unreported: 1}
	for _, add := range []struct {
		scope AgentV3Scope
		at    time.Time
		model string
		usage AgentV3TokenUsage
	}{
		{scope, today, "main", usage},
		{scope, today, "main", unreported},
		{scope, today, "main", usage},
		{scope, today, "vendor/main:free", usage},
		{scope, yesterday, "main", usage},
		{AgentV3Scope{Bot: "bot", Platform: "tg", ChatID: 100}, today, "main", usage},
		{AgentV3Scope{Bot: "bot", Platform: "tg", ChatID: -1001}, today, "main", usage},
		{AgentV3Scope{Bot: "second", Platform: "tg", ChatID: -100}, today, "main", usage},
	} {
		require.NoError(t, AgentV3AddTokenUsage(t.Context(), add.scope, add.at, add.model, add.usage, 90))
	}

	got, err := AgentV3GetTokenUsage(t.Context(), scope, today, 3)
	require.NoError(t, err)
	require.Equal(t, []map[string]AgentV3TokenUsage{
		{"main": {Calls: 3, Unreported: 1, Prompt: 2000, Cached: 1200, Completion: 100, Reasoning: 40}, "vendor/main:free": usage},
		{"main": usage},
		{},
	}, got)

	key := "test:agentv3:bot:tg:token_usage:" + today.Format(time.DateOnly)
	require.ElementsMatch(t, []string{
		key,
		"test:agentv3:bot:tg:token_usage:" + yesterday.Format(time.DateOnly),
		"test:agentv3:second:tg:token_usage:" + today.Format(time.DateOnly),
	}, mini.Keys(), "one hash per bot and day")
	require.Equal(t, "2000", mini.HGet(key, "-100:main:prompt"))
	require.InDelta(t, 90*24*time.Hour, mini.TTL(key), float64(time.Minute))
}

func TestAgentV3TokenUsageRedisFailure(t *testing.T) {
	setupAgentV3Redis(t).SetError("ERR fixture failure")
	scope := AgentV3Scope{Bot: "bot", Platform: "tg", ChatID: -100}
	require.ErrorContains(t, AgentV3AddTokenUsage(t.Context(), scope, time.Now(), "main", AgentV3TokenUsage{Calls: 1}, 90), "fixture failure")
	_, err := AgentV3GetTokenUsage(t.Context(), scope, time.Now(), 30)
	require.ErrorContains(t, err, "fixture failure")
}
