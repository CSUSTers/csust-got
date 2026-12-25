package agentv3

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"csust-got/config"
	"csust-got/orm"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
)

func TestGroupMemoryDirectMessageSourceBoundaries(t *testing.T) {
	scope := setupMemoryPolicyTest(t, "explicit_quota", 0, 5, false)
	manage := &groupMemoryManageTool{}
	const add = `{"action":"add","category":"活动","directory":"例会","description":"时间地点","content":"周五开会"}`

	for _, tt := range []struct {
		name  string
		setup func(*tb.Message)
	}{
		{"bot sender", func(m *tb.Message) { m.Sender.IsBot = true }},
		{"sender chat", func(m *tb.Message) { m.SenderChat = &tb.Chat{ID: -999} }},
		{"via bot", func(m *tb.Message) { m.Via = &tb.User{ID: 88} }},
		{"forwarded origin", func(m *tb.Message) { m.Origin = &tb.MessageOrigin{} }},
		{"automatic forward", func(m *tb.Message) { m.AutomaticForward = true }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := sessionMessage(9, 7, 0, "帮我记一下周五开会")
			tt.setup(m)
			ctx := WithTurnContext(t.Context(), &TurnContext{Message: m, ChatID: scope.ChatID, V3: &AgentV3TurnState{Scope: scope}})
			_, err := manage.InvokableRun(ctx, add)
			require.ErrorIs(t, err, errGroupMemoryDirectMessage)
		})
	}

	formatted := sessionMessage(10, 7, 0, "爱丽丝，顺便记一下周五下午开会")
	formatted.Entities = tb.Entities{{Type: tb.EntityBold, Offset: 0, Length: 3}}
	ctx := WithTurnContext(t.Context(), &TurnContext{Message: formatted, ChatID: scope.ChatID, V3: &AgentV3TurnState{Scope: scope}})
	out, err := manage.InvokableRun(ctx, add)
	require.NoError(t, err)
	require.Contains(t, out, `"action":"add"`)
}

func TestGroupMemoryToolTurnBoundaries(t *testing.T) {
	scope := setupMemoryPolicyTest(t, "explicit_quota", 0, 3, false)
	tc := &TurnContext{Message: sessionMessage(9, 7, 0, "帮我记一下周五开会"), V3: &AgentV3TurnState{Scope: scope}}
	ctx := WithTurnContext(t.Context(), tc)
	const add = `{"action":"add","category":"活动","directory":"例会","description":"时间地点","content":"周五开会"}`
	manage := &groupMemoryManageTool{}
	_, err := manage.InvokableRun(beginAgentV3SkillScope(ctx, true), add)
	require.Error(t, err)
	tc.Background = true
	_, err = manage.InvokableRun(ctx, add)
	require.Error(t, err)
	tc.Background = false
	config.BotConfig.AgentV3.Memory.Enable = false
	_, err = manage.InvokableRun(ctx, add)
	require.Error(t, err)
	_, err = (&groupMemoryRecallTool{}).InvokableRun(ctx, `{"category":"活动","directory":"例会"}`)
	require.Error(t, err)
}

func TestGroupMemoryForegroundChat(t *testing.T) {
	f := newAgentSessionFixture(t)
	cfg := &config.AgentConfig{Name: "memory", ContextMode: "reply_chain"}
	config.BotConfig.AgentV3.Memory.Enable = true
	const add = `{"action":"add","category":"活动","directory":"例会","description":"时间地点","content":"周五闭馆"}`
	call := schema.ToolCall{ID: "save", Function: schema.FunctionCall{Name: agentV3ToolGroupMemoryManage, Arguments: add}}
	mdl := &scriptedToolModel{turns: [][]*schema.Message{
		{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{call}}},
		{schema.AssistantMessage("已保存", nil)},
		{schema.AssistantMessage("好的", nil)},
	}}
	f.compile(t, cfg, mdl, buildAgentV3Tools(cfg, config.BotConfig.AgentV3, agentV3SkillCatalog{}, nil)...)
	msg := sessionMessage(9, 7, 0, "帮我记一下，周五闭馆")
	msg.Chat.Type = tb.ChatPrivate
	f.chat(t, cfg, msg, nil)

	inputs := mdl.capturedInputs()
	require.Len(t, inputs, 2)
	var toolResp struct {
		ID string `json:"id"`
	}
	for _, m := range inputs[1] {
		if m.Role == schema.Tool && m.ToolCallID == call.ID {
			require.NoError(t, json.Unmarshal([]byte(m.Content), &toolResp))
		}
	}
	require.NotEmpty(t, toolResp.ID)
	scope := orm.AgentV3Scope{Bot: f.scope().Bot, Platform: f.scope().Platform, ChatID: f.scope().ChatID}
	item, err := orm.ReadGroupMemory(t.Context(), scope, "", "", toolResp.ID)
	require.NoError(t, err)
	require.NotNil(t, item)
	require.Equal(t, "周五闭馆", item.Content)

	followUp := sessionMessage(10, 7, 60, "什么时候闭馆？")
	followUp.Chat.Type = tb.ChatPrivate
	f.chat(t, cfg, followUp, nil)
	require.Contains(t, replySessionSchemaText(mdl.capturedInputs()[2]), "- 活动 > 例会：时间地点（1条）")
}

func TestGroupMemoryModelTools(t *testing.T) {
	scope := setupMemoryPolicyTest(t, "explicit_quota", 0, 5, false)
	registered := map[string]tool.InvokableTool{}
	for _, item := range buildAgentV3Tools(nil, config.BotConfig.AgentV3, agentV3SkillCatalog{}, nil) {
		info, err := item.Info(t.Context())
		require.NoError(t, err)
		registered[info.Name] = item.(tool.InvokableTool)
	}
	manage, recall := registered[agentV3ToolGroupMemoryManage], registered[agentV3ToolGroupMemoryRecall]
	require.NotNil(t, manage)
	require.NotNil(t, recall)
	turn := func(text string, user int64) context.Context {
		return WithTurnContext(t.Context(), &TurnContext{Message: sessionMessage(9, user, 0, text), ChatID: scope.ChatID, V3: &AgentV3TurnState{Scope: scope}})
	}

	ctx := turn("帮我记一下周五在图书馆开会，还有要带电脑", 7)
	for _, name := range []string{"学校/活动", "学校[活动", "学校]活动"} {
		_, err := manage.InvokableRun(ctx, fmt.Sprintf(`{"action":"add","category":%q,"directory":"例会","description":"时间地点","content":"周五开会"}`, name))
		require.Error(t, err)
	}
	_, err := manage.InvokableRun(ctx, `{"action":"add","category":"活动","directory":"例会","description":"时间地点","content":"周五开会","unknown":1}`)
	require.Error(t, err)
	_, err = manage.InvokableRun(ctx, `{"action":"add","category":"活动","directory":"例会","content":"缺少新目录说明"}`)
	require.Error(t, err)

	rawFirst, err := manage.InvokableRun(ctx, `{"action":"add","category":"活动","directory":"例会","description":"时间地点","content":"周五在图书馆开会"}`)
	require.NoError(t, err)
	var firstResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal([]byte(rawFirst), &firstResp))
	require.NotEmpty(t, firstResp.ID)

	rawSecond, err := manage.InvokableRun(ctx, `{"action":"add","category":"活动","directory":"例会","content":"需要带笔记本电脑"}`)
	require.NoError(t, err, "adding to an existing directory does not require description and allows multiple writes per turn")
	var secondResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal([]byte(rawSecond), &secondResp))
	require.NotEmpty(t, secondResp.ID)

	otherMember := turn("例会怎么安排？", 8)
	dirJSON, err := recall.InvokableRun(otherMember, `{"category":"活动","directory":"例会"}`)
	require.NoError(t, err)
	var entries []groupMemoryEntryView
	require.NoError(t, json.Unmarshal([]byte(dirJSON), &entries))
	require.Len(t, entries, 2, "one directory recall returns all entry bodies and IDs in a single hop")
	require.Equal(t, firstResp.ID, entries[0].ID)
	require.Equal(t, "周五在图书馆开会", entries[0].Content)
	require.Equal(t, "需要带笔记本电脑", entries[1].Content)

	searchJSON, err := recall.InvokableRun(otherMember, `{"query":"笔记本"}`)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(searchJSON), &entries))
	require.Len(t, entries, 1)
	require.Equal(t, secondResp.ID, entries[0].ID)

	singleJSON, err := recall.InvokableRun(otherMember, fmt.Sprintf(`{"id":%q}`, firstResp.ID))
	require.NoError(t, err)
	var single groupMemoryEntryView
	require.NoError(t, json.Unmarshal([]byte(singleJSON), &single))
	require.Equal(t, "周五在图书馆开会", single.Content)

	allJSON, err := recall.InvokableRun(otherMember, `{}`)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(allJSON), &entries))
	require.Len(t, entries, 2)

	_, err = recall.InvokableRun(otherMember, fmt.Sprintf(`{"category":"其他","directory":"例会","id":%q}`, firstResp.ID))
	require.Error(t, err)
	otherChat := WithTurnContext(t.Context(), &TurnContext{V3: &AgentV3TurnState{Scope: orm.AgentV3Scope{Bot: scope.Bot, Platform: scope.Platform, ChatID: -200}}})
	_, err = recall.InvokableRun(otherChat, fmt.Sprintf(`{"id":%q}`, firstResp.ID))
	require.Error(t, err)

	_, err = manage.InvokableRun(turn("把那条改成周六", 8), fmt.Sprintf(`{"action":"replace","id":%q,"content":"周六"}`, firstResp.ID))
	require.Error(t, err, "sharing recall does not give other members editing rights")

	_, err = manage.InvokableRun(turn("改一下例会时间", 7), fmt.Sprintf(`{"action":"replace","category":"活动","directory":"其他","id":%q,"content":"周六"}`, firstResp.ID))
	require.Error(t, err, "explicit wrong directory is still rejected")

	_, err = manage.InvokableRun(turn("把例会改成周六", 7), fmt.Sprintf(`{"action":"replace","id":%q,"content":"周六在图书馆开会"}`, firstResp.ID))
	require.NoError(t, err, "replace by ID alone succeeds without repeating category/directory")

	singleJSON, err = recall.InvokableRun(otherMember, fmt.Sprintf(`{"id":%q}`, firstResp.ID))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(singleJSON), &single))
	require.Equal(t, "周六在图书馆开会", single.Content)

	_, err = manage.InvokableRun(turn("删掉这条记忆", 7), fmt.Sprintf(`{"action":"forget","id":%q}`, firstResp.ID))
	require.NoError(t, err, "forget by ID alone succeeds")
	_, err = recall.InvokableRun(otherMember, fmt.Sprintf(`{"id":%q}`, firstResp.ID))
	require.Error(t, err)
}

func TestGroupMemoryDenialReachesModelThroughLoop(t *testing.T) {
	oldCfg := config.BotConfig
	oldAdmin := agentV3IsChatAdmin
	cfg := config.NewBotConfig()
	cfg.AgentV3.Memory = config.AgentV3MemoryConfig{Enable: true, WritePolicy: "explicit_or_admin"}
	config.BotConfig = cfg
	agentV3IsChatAdmin = func(*tb.Chat, *tb.User) bool { return false }
	t.Cleanup(func() {
		config.BotConfig = oldCfg
		agentV3IsChatAdmin = oldAdmin
	})

	const add = `{"action":"add","category":"活动","directory":"例会","description":"时间地点","content":"周五开会"}`
	mdl := &scriptedToolModel{turns: [][]*schema.Message{
		{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "mem-1", Function: schema.FunctionCall{Name: agentV3ToolGroupMemoryManage, Arguments: add}}}}},
		{schema.AssistantMessage("仅管理员可写入群记忆。", nil)},
	}}
	agent, err := NewCustomAgent(t.Context(), &CustomAgentConfig{
		Name:     "assistant",
		Model:    mdl,
		Tools:    []tool.BaseTool{&groupMemoryManageTool{}},
		MaxSteps: 4,
	})
	require.NoError(t, err)

	msg := sessionMessage(9, 7, 0, "帮我记一下周五开会")
	tc := &TurnContext{
		Message: msg,
		ChatID:  msg.Chat.ID,
		Config:  &config.AgentConfig{Name: "assistant"},
		V3:      &AgentV3TurnState{Scope: orm.AgentV3Scope{Bot: "test-bot", Platform: agentV3Platform, ChatID: msg.Chat.ID}},
	}
	result, err := agent.Generate(WithTurnContext(t.Context(), tc), []*schema.Message{schema.UserMessage("帮我记一下")})
	require.NoError(t, err)
	require.Equal(t, "仅管理员可写入群记忆。", result.Content)

	inputs := mdl.capturedInputs()
	require.Len(t, inputs, 2)
	var toolResult string
	for _, m := range inputs[1] {
		if m.Role == schema.Tool && m.ToolCallID == "mem-1" {
			toolResult = m.Content
		}
	}
	require.Equal(t, "[Tool Error] 只有管理员可以写入群记忆。", toolResult)
}
