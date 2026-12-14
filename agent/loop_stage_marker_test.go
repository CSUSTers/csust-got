package agentv3

import (
	"testing"

	"csust-got/config"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildStageMarkerSkipsUpdateProgressAndLabelsStageMedia(t *testing.T) {
	v3Ctx := WithTurnContext(t.Context(), &TurnContext{V3: &AgentV3TurnState{}})

	progressCall := schema.ToolCall{
		ID:       "call-progress",
		Function: schema.FunctionCall{Name: agentV3ToolUpdateProgress, Arguments: `{"step":"下载中"}`},
	}
	bashCall := schema.ToolCall{
		ID:       "call-bash",
		Function: schema.FunctionCall{Name: agentV3ToolBash, Arguments: `{"command":"echo hi"}`},
	}
	stageMediaCall := schema.ToolCall{
		ID:       "call-stage",
		Function: schema.FunctionCall{Name: agentV3ToolStageTelegramMedia, Arguments: `{"file_id":"f1"}`},
	}

	assert.Empty(t, buildStageMarker(v3Ctx, []schema.ToolCall{progressCall}))
	assert.Empty(t, buildStageMarker(t.Context(), []schema.ToolCall{progressCall}))
	assert.Empty(t, buildStageMarker(v3Ctx, []schema.ToolCall{progressCall, bashCall}))
	assert.Empty(t, agentV3ToolStageLabel(progressCall))
	assert.Empty(t, toolCallStageLabel(progressCall))
	assert.Equal(t, "正在暂存 Telegram 媒体文件", agentV3ToolStageLabel(stageMediaCall))
	assert.Equal(t, "正在暂存 Telegram 媒体文件", buildStageMarker(v3Ctx, []schema.ToolCall{stageMediaCall}))
}

func TestCustomAgentUpdateProgressNotRateLimitedByStageMarker(t *testing.T) {
	setupDeliveryConfig(t)
	tg := newDeliveryTelegram(t)

	cfg := &config.AgentConfig{
		Format: config.AgentOutputConfig{
			EditInterval:    "3s",
			ProgressSummary: &config.ProgressSummaryConfig{Enable: true},
		},
	}
	tc := &TurnContext{
		Config: cfg,
		ChatID: -100,
		V3:     &AgentV3TurnState{},
	}

	model := &scriptedToolModel{
		turns: [][]*schema.Message{
			{{
				Role: schema.Assistant,
				ToolCalls: []schema.ToolCall{{
					ID: "call-1",
					Function: schema.FunctionCall{
						Name:      agentV3ToolUpdateProgress,
						Arguments: `{"step":"提取音频并语音识别中","detail":"正在下载并转写"}`,
					},
				}},
			}},
			{schema.AssistantMessage("转写完成", nil)},
		},
	}
	agent, err := NewCustomAgent(t.Context(), &CustomAgentConfig{
		Name:     "progress-test",
		Model:    model,
		Tools:    []tool.BaseTool{&updateProgressTool{}},
		MaxSteps: 4,
	})
	require.NoError(t, err)

	ctx := WithTurnContext(t.Context(), tc)
	res, err := agent.Generate(ctx, []*schema.Message{schema.UserMessage("请转写")})
	require.NoError(t, err)
	assert.Equal(t, "转写完成", res.Content)

	require.GreaterOrEqual(t, len(model.inputs), 2)
	var toolResult string
	for _, m := range model.inputs[1] {
		if m.Role == schema.Tool && m.ToolCallID == "call-1" {
			toolResult = m.Content
		}
	}
	assert.NotContains(t, toolResult, "rate_limited")
	assert.Equal(t, progressResult, toolResult)

	tg.mu.Lock()
	calls := append([]deliveryTelegramCall(nil), tg.calls...)
	tg.mu.Unlock()
	require.NotEmpty(t, calls)
	foundRealProgress := false
	for _, call := range calls {
		text, _ := call.payload["text"].(string)
		assert.NotContains(t, text, agentV3ToolUpdateProgress)
		if text != "" && call.method == "sendMessage" {
			foundRealProgress = foundRealProgress || assert.ObjectsAreEqual(true, len(text) > 0) && text != "..."
			assert.Contains(t, text, "提取音频并语音识别中")
		}
	}
	assert.True(t, foundRealProgress)
}
