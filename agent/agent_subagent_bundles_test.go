package agentv3

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"csust-got/config"

	"github.com/cloudwego/eino/components/tool"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
)

func TestSubAgentSkillBundleMergePreservesOrderPrecedenceAndConfig(t *testing.T) {
	directModel := &config.Model{Model: "direct"}
	firstModel := &config.Model{Model: "first"}
	lastModel := &config.Model{Model: "last"}
	cfg := &config.SubAgentConfig{
		Tools:      []string{"get_message", "get_message"},
		ToolModels: map[string]*config.Model{"analyze_image": directModel},
		SkillBundles: []*config.SkillConfig{
			nil,
			{Tools: []string{"get_message", "analyze_image", "analyze_image"}, ToolModels: map[string]*config.Model{"analyze_image": firstModel, "other": firstModel}},
			{Tools: []string{"analyze_image", "get_context"}, ToolModels: map[string]*config.Model{"other": lastModel}, SystemPromptAddon: "addon"},
		},
	}
	before, err := json.Marshal(cfg)
	require.NoError(t, err)
	options := &config.AgentOptions{Tools: cfg.Tools, ToolModels: cfg.ToolModels, Skills: cfg.SkillBundles}
	tools, models := mergeSkillConfigs(options)
	require.Equal(t, []string{"get_message", "get_message", "analyze_image", "get_context"}, tools)
	require.Same(t, directModel, models["analyze_image"])
	require.Same(t, firstModel, models["other"])
	require.Equal(t, "addon", GetSkillPromptAddons(options))
	after, err := json.Marshal(cfg)
	require.NoError(t, err)
	require.JSONEq(t, string(before), string(after))
	models["other"] = lastModel
	tools[0] = "changed"
	require.Equal(t, "get_message", cfg.Tools[0])
	require.NotContains(t, cfg.ToolModels, "other")
}

func TestSubAgentSkillBundlesInvokeVisionWithEffectiveModelAndPrompt(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit_override_%t", explicit), func(t *testing.T) {
			var mu sync.Mutex
			var visionModels []string
			vision := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Model    string `json:"model"`
					Messages []any  `json:"messages"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				require.Contains(t, fmt.Sprint(body.Messages), "data:image/jpeg;base64,")
				mu.Lock()
				visionModels = append(visionModels, body.Model)
				mu.Unlock()
				writeFakeOpenAIResponse(w, false, map[string]any{"role": "assistant", "content": "VISION_RESULT"}, "stop")
			}))
			t.Cleanup(vision.Close)
			telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/getFile") {
					_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photo.jpg"}}`))
					return
				}
				require.Equal(t, "/file/botfixture-token/photo.jpg", r.URL.Path)
				_, _ = w.Write([]byte("fixture-image"))
			}))
			t.Cleanup(telegram.Close)
			bot, err := tb.NewBot(tb.Settings{Token: "fixture-token", URL: telegram.URL, Offline: true})
			require.NoError(t, err)
			var captured []fakeOpenAIRequest
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body fakeOpenAIRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				mu.Lock()
				captured = append(captured, body)
				mu.Unlock()
				for _, message := range body.Messages {
					if message.Role == "tool" {
						require.Equal(t, "VISION_RESULT", message.Content)
						writeFakeOpenAIResponse(w, body.Stream, map[string]any{"role": "assistant", "content": "done"}, "stop")
						return
					}
				}
				writeFakeOpenAIResponse(w, body.Stream, map[string]any{"role": "assistant", "tool_calls": []any{
					map[string]any{"index": 0, "id": "vision-call", "type": "function", "function": map[string]any{"name": "analyze_image", "arguments": `{"file_id":"fixture-file","query":"describe"}`}},
				}}, "tool_calls")
			}))
			t.Cleanup(model.Close)
			first := &config.Model{Model: "bundle-first", BaseUrl: vision.URL, ApiKey: "fixture"}
			cfg := &config.SubAgentConfig{
				Name: "vision_child", Description: "inspect images", Model: &config.Model{Model: "child", BaseUrl: model.URL, ApiKey: "fixture"},
				Skills: []string{"alpha"}, MaxSteps: 1,
				SkillBundles: []*config.SkillConfig{nil,
					{Name: "first", Tools: []string{"analyze_image"}, ToolModels: map[string]*config.Model{"analyze_image": first}, SystemPromptAddon: "FIRST_ADDON"},
					{Name: "second", Tools: []string{"analyze_image"}, ToolModels: map[string]*config.Model{"analyze_image": {Model: "bundle-last", BaseUrl: vision.URL}}, SystemPromptAddon: "SECOND_ADDON"},
				},
			}
			wantModel := "bundle-first"
			wantPrompt := "You are vision_child. inspect images"
			if explicit {
				cfg.ToolModels = map[string]*config.Model{"analyze_image": {Model: "direct", BaseUrl: vision.URL, ApiKey: "fixture"}}
				cfg.SystemPrompt = "EXPLICIT_PROMPT"
				wantModel, wantPrompt = "direct", "EXPLICIT_PROMPT"
			}
			before, err := json.Marshal(cfg)
			require.NoError(t, err)
			parentCfg := &config.AgentConfig{Model: &config.Model{Model: "parent-only"}, Agent: &config.AgentOptions{Tools: []string{"get_context"}, Rich: true}}
			ctx, cancel := context.WithTimeout(WithTurnContext(t.Context(), &TurnContext{Bot: bot, Config: parentCfg}), 10*time.Second)
			defer cancel()
			sub, err := buildSubAgentTool(ctx, cfg)
			require.NoError(t, err)
			out, err := sub.(tool.InvokableTool).InvokableRun(ctx, `{"request":"inspect"}`)
			require.NoError(t, err)
			require.Equal(t, "done", out)
			after, err := json.Marshal(cfg)
			require.NoError(t, err)
			require.JSONEq(t, string(before), string(after))
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, []string{wantModel}, visionModels)
			require.Len(t, captured, 2)
			names := make([]string, 0, len(captured[0].Tools))
			for _, item := range captured[0].Tools {
				names = append(names, item.Function.Name)
			}
			require.ElementsMatch(t, []string{"analyze_image", "load_skill"}, names)
			var system strings.Builder
			for _, message := range captured[0].Messages {
				if message.Role == "system" {
					_, _ = fmt.Fprint(&system, message.Content)
				}
			}
			renderedSystem := system.String()
			require.Contains(t, renderedSystem, wantPrompt)
			firstIndex, secondIndex, skillsIndex := strings.Index(renderedSystem, "FIRST_ADDON"), strings.Index(renderedSystem, "SECOND_ADDON"), strings.Index(renderedSystem, "<subagent_skills>")
			require.Greater(t, firstIndex, strings.Index(renderedSystem, wantPrompt))
			require.Greater(t, secondIndex, firstIndex)
			require.Greater(t, skillsIndex, secondIndex)
		})
	}
}

func TestSubAgentSkillBundleReservesFinalStepForAnswer(t *testing.T) {
	var mu sync.Mutex
	var rounds int
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body fakeOpenAIRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		mu.Lock()
		rounds++
		current := rounds
		mu.Unlock()
		if len(body.Tools) == 0 {
			writeFakeOpenAIResponse(w, body.Stream, map[string]any{"role": "assistant", "content": "fourth round complete"}, "stop")
			return
		}
		writeFakeOpenAIResponse(w, body.Stream, map[string]any{"role": "assistant", "tool_calls": []any{
			map[string]any{"index": 0, "id": fmt.Sprintf("call-%d", current), "type": "function", "function": map[string]any{"name": "analyze_image", "arguments": `{}`}},
		}}, "tool_calls")
	}))
	t.Cleanup(model.Close)
	cfg := &config.SubAgentConfig{Name: "steps", Description: "inspect", MaxSteps: 1, Model: &config.Model{Model: "fixture", BaseUrl: model.URL}, SkillBundles: []*config.SkillConfig{{Tools: []string{"analyze_image"}}}}
	require.True(t, subAgentHasTools(cfg))
	ctx, cancel := context.WithTimeout(WithTurnContext(t.Context(), &TurnContext{}), 10*time.Second)
	defer cancel()
	sub, err := buildSubAgentTool(ctx, cfg)
	require.NoError(t, err)
	out, err := sub.(tool.InvokableTool).InvokableRun(ctx, `{"request":"inspect"}`)
	require.NoError(t, err)
	require.Equal(t, "fourth round complete", out)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 4, rounds)
	for _, bundle := range []*config.SkillConfig{nil, {SystemPromptAddon: "addon"}, {ToolModels: map[string]*config.Model{"analyze_image": {Model: "vision"}}}} {
		require.False(t, subAgentHasTools(&config.SubAgentConfig{SkillBundles: []*config.SkillConfig{bundle}}))
	}
}

func TestSubAgentSkillBundleBuildErrorPolicies(t *testing.T) {
	cfg := &config.SubAgentConfig{Name: "bad", Description: "test tools", Model: &config.Model{Model: "fixture", BaseUrl: "http://fixture.invalid"}, SkillBundles: []*config.SkillConfig{{Tools: []string{"unknown-builtin"}}}}
	_, err := buildSubAgentTool(t.Context(), cfg)
	require.ErrorIs(t, err, errUnknownTool)
	parentTools, err := buildConfiguredAgentTools(t.Context(), "parent", &config.AgentOptions{Tools: []string{"get_message"}, SubAgents: []*config.SubAgentConfig{cfg}})
	require.NoError(t, err)
	require.Len(t, parentTools, 1)
	info, err := parentTools[0].Info(t.Context())
	require.NoError(t, err)
	require.Equal(t, "get_message", info.Name)
}
