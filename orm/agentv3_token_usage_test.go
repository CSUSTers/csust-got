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

func TestAgentV3TokenUsagePerConversation(t *testing.T) {
	mini := setupAgentV3Redis(t)
	scope := AgentV3Scope{Bot: "bot", Platform: "tg", ChatID: -100}
	usage := AgentV3TokenUsage{Calls: 1, Prompt: 1000, Cached: 600, Completion: 50, Reasoning: 20}
	for _, add := range []struct{ sessionID, runID, model string }{
		{"ses_1", "run1", "main"},
		{"ses_1", "run1", "vendor/main:free"},
		{"ses_1", "run2", "main"},
		{"ses_1", "run2", "main"},
		{"ses_1", "", "summarizer"},
		{"ses_2", "run3", "main"},
	} {
		require.NoError(t, AgentV3AddSessionTokenUsage(t.Context(), scope, add.sessionID, add.runID, add.model, usage, time.Hour))
	}
	for exceptRun, want := range map[string]map[string]AgentV3TokenUsage{
		"":     {"main": usage.Add(usage).Add(usage), "vendor/main:free": usage, "summarizer": usage},
		"run2": {"main": usage, "vendor/main:free": usage, "summarizer": usage},
	} {
		got, err := AgentV3GetSessionTokenUsage(t.Context(), scope, "ses_1", exceptRun)
		require.NoError(t, err)
		require.Equal(t, want, got, exceptRun)
	}
	keys := []string{"test:agentv3:bot:tg:-100:token_usage:ses_1", "test:agentv3:bot:tg:-100:token_usage:ses_2"}
	require.ElementsMatch(t, keys, mini.Keys())
	require.InDelta(t, time.Hour, mini.TTL(keys[0]), float64(time.Minute))
}

func TestAgentV3TokenUsageRedisFailure(t *testing.T) {
	setupAgentV3Redis(t).SetError("ERR fixture failure")
	scope := AgentV3Scope{Bot: "bot", Platform: "tg", ChatID: -100}
	require.ErrorContains(t, AgentV3AddTokenUsage(t.Context(), scope, time.Now(), "main", AgentV3TokenUsage{Calls: 1}, 90), "fixture failure")
	_, err := AgentV3GetTokenUsage(t.Context(), scope, time.Now(), 30)
	require.ErrorContains(t, err, "fixture failure")
}
