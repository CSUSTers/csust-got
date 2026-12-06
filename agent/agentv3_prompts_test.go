package agentv3

import (
	"strings"
	"testing"

	"csust-got/config"
	"csust-got/orm"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
)

func TestAgentV3ReplySessionStablePrefixCacheSurface(t *testing.T) {
	setupReplySessionRedis(t)
	v3cfg := setupReplySessionTurnConfig()
	v3cfg.ContextCache.Enable = true
	v3cfg.Memory.Enable = true
	config.BotConfig.AgentV3 = v3cfg

	chatCfg := &config.AgentConfig{
		Name:           "reply-session-prompt",
		ContextMode:    "reply_chain",
		MessageContext: 10,
		Model:          &config.Model{Model: "fixture"},
	}
	user := sessionMessage(10, 7, 0, "USER_REQUEST")
	user.Photo = &tb.Photo{File: tb.File{FileID: "user-image"}}
	bot := sessionMessage(11, 99, 1, "BOT_RESPONSE")
	bot.Sender.IsBot = true
	bot.ReplyTo = &tb.Message{ID: user.ID, Chat: user.Chat}
	for _, message := range []*tb.Message{user, bot} {
		require.NoError(t, orm.SetMessage(message))
		require.NoError(t, orm.PushMessageToStream(message))
	}
	current := sessionMessage(12, 7, 2, "CURRENT_REQUEST")
	current.ReplyTo = &tb.Message{ID: bot.ID, Chat: bot.Chat}

	compiled := &CompiledAgent{Name: chatCfg.Name, Config: chatCfg}
	tc := replySessionTurnContext(chatCfg, current)
	messages, err := prepareAgentV3Turn(t.Context(), compiled, tc, nil)
	require.NoError(t, err)
	require.NotNil(t, tc.V3)
	require.Len(t, tc.V3.ImageRefs, 1)
	assert.Equal(t, "user-image", tc.V3.ImageRefs[0].FileID)

	model := &scriptedToolModel{turns: [][]*schema.Message{
		{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{lookupToolCall("reply-lookup", `{"q":"session"}`)}}},
		{schema.AssistantMessage("reply final", nil)},
	}}
	ctx := WithTurnContext(t.Context(), tc)
	agent, err := NewCustomAgent(ctx, &CustomAgentConfig{
		Name:     "reply-session-prompt",
		Model:    model,
		Tools:    []tool.BaseTool{echoLookupTool{}},
		MaxSteps: 12,
	})
	require.NoError(t, err)
	result, err := agent.Generate(ctx, messages)
	require.NoError(t, err)
	assert.Equal(t, "reply final", result.Content)

	captured := model.capturedInputs()
	require.Len(t, captured, 2)
	require.Len(t, captured[0], 5)
	assert.Equal(t, []schema.RoleType{schema.System, schema.User, schema.Assistant, schema.User, schema.User}, messageRoles(captured[0]))
	firstText := replySessionSchemaText(captured[0])
	for _, messageID := range []string{`message_id="10"`, `message_id="11"`, `message_id="12"`} {
		assert.Contains(t, firstText, messageID)
	}
	assertLookupToolResultPair(t, captured[1], len(captured[0]), "reply-lookup", `{"q":"session"}`)
	assert.Equal(t, hashString(captured[0][0].Content), tc.V3.PrefixHash)

	record, err := orm.AgentV3GetPrefixCurrent(t.Context(), tc.V3.Scope, chatCfg.Name, "fixture")
	require.NoError(t, err)
	require.NotNil(t, record)
	assert.Equal(t, tc.V3.PrefixHash, record.Hash)
	assert.Equal(t, tc.V3.PromptCacheKey, record.PromptCacheKey)

	sameTC := replySessionTurnContext(chatCfg, current)
	sameMessages, err := prepareAgentV3Turn(t.Context(), compiled, sameTC, nil)
	require.NoError(t, err)
	assert.Equal(t, tc.V3.PrefixHash, sameTC.V3.PrefixHash)
	assert.Equal(t, tc.V3.PrefixVersion, sameTC.V3.PrefixVersion)
	assert.Equal(t, tc.V3.PromptCacheKey, sameTC.V3.PromptCacheKey)
	assert.Equal(t, messages[0].Content, sameMessages[0].Content)

	id := seedSessionMemory(t, tc.V3.Scope, "课表", "查询上课地点", "MEMORY_CHANGED")
	memoryTC := replySessionTurnContext(chatCfg, current)
	memoryMessages, err := prepareAgentV3Turn(t.Context(), compiled, memoryTC, nil)
	require.NoError(t, err)
	assert.Equal(t, tc.V3.PrefixHash, memoryTC.V3.PrefixHash)
	assert.Equal(t, messages[0].Content, memoryMessages[0].Content)
	assert.Contains(t, memoryMessages[1].Content, "校园 > 课表：查询上课地点")
	assert.NotContains(t, replySessionSchemaText(memoryMessages), "MEMORY_CHANGED")
	assert.NotContains(t, replySessionSchemaText(memoryMessages), id)

	t.Logf("QA surface: roles=%v ids=10,11,12 image_refs=%d tool_pair=%s final=%q", messageRoles(captured[0]), len(tc.V3.ImageRefs), captured[1][len(captured[0])+1].ToolCallID, result.Content)
}

func messageRoles(messages []*schema.Message) []schema.RoleType {
	roles := make([]schema.RoleType, 0, len(messages))
	for _, message := range messages {
		if message != nil {
			roles = append(roles, message.Role)
		}
	}
	return roles
}

func TestAgentV3ExecutionProtocolIncludesLoopDirectiveOnce(t *testing.T) {
	prefix := buildAgentV3StablePrefix("", "", false)
	assert.Equal(t, 1, strings.Count(prefix, agentV3LoopDirectiveText))
}

func TestAppendAgentV3TriggerHint(t *testing.T) {
	tests := []struct {
		name    string
		text    string
		trigger *config.AgentTrigger
		want    string
	}{
		{name: "nil trigger", text: "hello", trigger: nil, want: "hello"},
		{name: "empty hint", text: "hello", trigger: &config.AgentTrigger{Command: "chat"}, want: "hello"},
		{name: "blank hint", text: "hello", trigger: &config.AgentTrigger{Command: "chat", Hint: "  \n"}, want: "hello"},
		{name: "appended at end", text: "<USER_INPUT>\nhello\n</USER_INPUT>", trigger: &config.AgentTrigger{Command: "sear", Hint: " search first "}, want: "<USER_INPUT>\nhello\n</USER_INPUT>\n\n<trigger_hint>search first</trigger_hint>"},
		{name: "empty text", text: "", trigger: &config.AgentTrigger{Reply: true, Hint: "be brief"}, want: "<trigger_hint>be brief</trigger_hint>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, appendAgentV3TriggerHint(tt.text, tt.trigger))
		})
	}
}
