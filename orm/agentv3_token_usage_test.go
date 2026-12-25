package orm

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAgentV3TokenUsagePerChatAndDay(t *testing.T) {
	mini := setupAgentV3Redis(t)
	today, err := time.Parse(time.RFC3339, "2026-12-24T00:05:00.123456789+08:00")
	require.NoError(t, err)
	scope := AgentV3Scope{Bot: "bot", Platform: "tg", ChatID: -100}
	call := func(daysAgo int, model string) AgentV3TokenUsage {
		return AgentV3TokenUsage{AskedAt: today.AddDate(0, 0, -daysAgo), SessionID: "ses_1", Question: "张三：为什么", Model: model, Prompt: 1000, Cached: 600, Completion: 50, Reasoning: 20}
	}
	for _, add := range []struct {
		scope AgentV3Scope
		call  AgentV3TokenUsage
	}{
		{scope, call(0, "main")},
		{scope, call(0, "vendor/main:free")},
		{scope, call(0, "main")},
		{scope, call(29, "main")},
		{scope, call(30, "main")},
		{AgentV3Scope{Bot: "bot", Platform: "tg", ChatID: 100}, call(0, "main")},
		{AgentV3Scope{Bot: "bot", Platform: "tg", ChatID: -1001}, call(0, "main")},
		{AgentV3Scope{Bot: "second", Platform: "tg", ChatID: -100}, call(0, "main")},
	} {
		require.NoError(t, AgentV3AddTokenUsage(t.Context(), add.scope, add.call))
	}

	days, err := AgentV3GetTokenUsage(t.Context(), scope, today)
	require.NoError(t, err)
	want := make([][]AgentV3TokenUsage, 30)
	for i := range want {
		want[i] = []AgentV3TokenUsage{}
	}
	want[0] = []AgentV3TokenUsage{call(29, "main")}
	want[29] = []AgentV3TokenUsage{call(0, "main"), call(0, "vendor/main:free"), call(0, "main")}
	require.Equal(t, want, days)
	require.Equal(t, 30*24*time.Hour, mini.TTL("test:agentv3:bot:tg:-100:token_usage:2026-12-24"))
}
