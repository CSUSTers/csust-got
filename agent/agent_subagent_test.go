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
	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
)

func TestCapSubAgentResult(t *testing.T) {
	tests := []struct {
		name  string
		in    string
		limit int
		want  string
	}{
		{name: "unlimited", in: strings.Repeat("x", 50), limit: 0, want: strings.Repeat("x", 50)},
		{name: "fits", in: "short", limit: 10, want: "short"},
		{name: "head and tail kept", in: "0123456789abcdef", limit: 8, want: "0123\n[subagent result truncated: 8 chars omitted]\ncdef"},
		{name: "utf8 boundary", in: strings.Repeat("好", 10), limit: 7, want: strings.Repeat("好", 3) + "\n[subagent result truncated: 3 chars omitted]\n" + strings.Repeat("好", 4)},
		{name: "multibyte within limit", in: strings.Repeat("好", 10), limit: 10, want: strings.Repeat("好", 10)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, capSubAgentResult(tt.in, tt.limit))
		})
	}
}

func TestSubAgentSkillNameValidationAgreesWithRuntime(t *testing.T) {
	names := []string{"exa-search", "Web_Search", " rich-message ", "searxng", "../disk", "Bad Name", "", "-lead", "a/b", "好", strings.Repeat("a", 64), strings.Repeat("a", 65)}
	for _, name := range names {
		_, runtimeErr := parseAgentV3CanonicalSkillName(name)
		cfgErr := (&config.SubAgentConfig{Name: "r", Skills: []string{name}}).ValidateSkills()
		require.Equal(t, runtimeErr == nil, cfgErr == nil, name)
	}
}

type fakeOpenAIRequest struct {
	Model          string `json:"model"`
	PromptCacheKey string `json:"prompt_cache_key"`
	Stream         bool   `json:"stream"`
	Messages       []struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

func writeFakeOpenAIResponse(w http.ResponseWriter, stream bool, message map[string]any, finish string) {
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		data, _ := json.Marshal(map[string]any{"id": "fixture", "object": "chat.completion.chunk", "choices": []any{map[string]any{"index": 0, "delta": message, "finish_reason": nil}}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", finish)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"id": "fixture", "object": "chat.completion", "choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}}})
}

func TestSubAgentRuntimeToolsAndFilteredSkills(t *testing.T) {
	old := config.BotConfig
	config.BotConfig = config.NewBotConfig()
	t.Cleanup(func() { config.BotConfig = old })

	var mu sync.Mutex
	var toolResults []string
	var toolNames []string
	var runtimeNamespace, runtimeRunID string
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/read", r.URL.Path)
		var req runtimeReadRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		mu.Lock()
		runtimeNamespace, runtimeRunID = req.Namespace, req.RunID
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(runtimeTextResponse{Content: "NOTES_CONTENT " + req.Path})
	}))
	t.Cleanup(runtime.Close)

	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body fakeOpenAIRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		mu.Lock()
		if len(toolNames) == 0 {
			for _, item := range body.Tools {
				toolNames = append(toolNames, item.Function.Name)
			}
		}
		sawTool := false
		for _, message := range body.Messages {
			if message.Role == "tool" {
				sawTool = true
				toolResults = append(toolResults, fmt.Sprint(message.Content))
			}
		}
		mu.Unlock()
		if sawTool {
			writeFakeOpenAIResponse(w, body.Stream, map[string]any{"role": "assistant", "content": strings.Repeat("R", 2000)}, "stop")
			return
		}
		calls := []any{}
		for i, call := range []struct{ name, args string }{
			{"load_skill", `{"name":"searxng"}`},
			{"load_skill", `{"name":"rich-message"}`},
			{"read", `{"path":"/workspace/notes.txt"}`},
		} {
			calls = append(calls, map[string]any{"index": i, "id": fmt.Sprintf("call-%d", i), "type": "function", "function": map[string]any{"name": call.name, "arguments": call.args}})
		}
		writeFakeOpenAIResponse(w, body.Stream, map[string]any{"role": "assistant", "content": "", "tool_calls": calls}, "tool_calls")
	}))
	t.Cleanup(model.Close)

	catalog, _, err := mergeAgentV3SkillSnapshots(testSkillSnapshot(agentV3SkillSourceBotLocal, []agentV3SkillDescriptor{
		{Name: "searxng", Description: "Search the web.", Content: "# searxng\nSearch the web.\n\nSEARXNG_SKILL_BODY\n", VirtualPath: "/skills/searxng/SKILL.md"},
		{Name: "rich-message", Description: "Rich output.", Content: "# rich-message\nRich output.\n\nRICH_SKILL_BODY\n", VirtualPath: "/skills/rich-message/SKILL.md"},
	}))
	require.NoError(t, err)
	tc := &TurnContext{
		Config:        nonRichAgentV3ChatConfig(),
		RunID:         "run_sub",
		Namespace:     "bot:tg:-100",
		RuntimeClient: &RemoteRuntimeClient{Endpoint: runtime.URL, HTTPClient: runtime.Client(), CommandTimeout: time.Second, MaxOutputChars: 1000},
		V3:            &AgentV3TurnState{SkillCatalog: catalog},
	}
	ctx, cancel := context.WithTimeout(WithTurnContext(t.Context(), tc), 10*time.Second)
	defer cancel()

	sub, err := buildSubAgentTool(ctx, &config.SubAgentConfig{
		Name:           "web_researcher",
		Description:    "research",
		Model:          &config.Model{Name: "fixture", Model: "fixture", BaseUrl: model.URL, ApiKey: "fixture"},
		Runtime:        true,
		Skills:         []string{"searxng"},
		MaxResultChars: 300,
	}, nil)
	require.NoError(t, err)

	out, err := sub.(tool.InvokableTool).InvokableRun(ctx, `{"request":"research this"}`)
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.ElementsMatch(t, []string{"read", "grep", "write", "edit", "bash", "load_skill"}, toolNames)
	require.Equal(t, "bot:tg:-100", runtimeNamespace, "subagent runtime calls must share the main turn namespace")
	require.Equal(t, "run_sub", runtimeRunID)
	joined := strings.Join(toolResults, "\n")
	require.Contains(t, joined, `<loaded_skill name="searxng"`)
	require.Contains(t, joined, "SEARXNG_SKILL_BODY")
	require.Contains(t, joined, "[Skill Error] requested skill is not available.")
	require.NotContains(t, joined, "RICH_SKILL_BODY")
	require.Contains(t, joined, "NOTES_CONTENT /workspace/notes.txt")
	require.False(t, tc.hasLoadedSkill("searxng"), "subagent activation must stay private")
	require.False(t, tc.hasLoadedSkill("rich-message"))

	require.Less(t, len(out), 400)
	require.Contains(t, out, "[subagent result truncated: ")
	require.True(t, strings.HasPrefix(out, strings.Repeat("R", 150)))
	require.True(t, strings.HasSuffix(out, strings.Repeat("R", 150)))
}

func TestBuildSubAgentToolRejectsNonCanonicalSkill(t *testing.T) {
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	t.Cleanup(model.Close)
	_, err := buildSubAgentTool(t.Context(), &config.SubAgentConfig{
		Name: "bad", Description: "invalid skill",
		Model:  &config.Model{Name: "fixture", Model: "fixture", BaseUrl: model.URL, ApiKey: "fixture"},
		Skills: []string{"../disk"},
	}, nil)
	require.ErrorIs(t, err, errAgentV3InvalidSkillName)
}

func TestSubAgentRejectsEmptyRequestBeforeCallingModel(t *testing.T) {
	mdl := &scriptedToolModel{}
	child := newSessionCaptureAgent(t, mdl, nil, 2)
	delegate := &subAgentTool{agent: child, description: "Research a topic"}
	for _, args := range []string{`{}`, `{"request":"  "}`, `{"query":"wrong key"}`} {
		_, err := delegate.InvokableRun(t.Context(), args)
		require.ErrorIs(t, err, errSubAgentRequest)
	}
	require.Empty(t, mdl.capturedInputs())
}

func TestSubAgentFailureIsolation(t *testing.T) {
	old := config.BotConfig
	config.BotConfig = config.NewBotConfig()
	t.Cleanup(func() { config.BotConfig = old })
	config.BotConfig.AgentV3.Cron.RunnerAgent = "cron-runner"
	config.BotConfig.AgentV3.Observability = config.AgentV3ObservabilityConfig{Enable: true, CaptureContent: "preview", PreviewChars: 512}
	var mu sync.Mutex
	var requests []fakeOpenAIRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getFile") {
			panic(http.ErrAbortHandler)
		}
		var body fakeOpenAIRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, body)
		switch len(requests) {
		case 1:
			writeFakeOpenAIResponse(w, body.Stream, map[string]any{"role": "assistant", "tool_calls": []any{
				map[string]any{"index": 0, "id": "delegate", "type": "function", "function": map[string]any{"name": "child", "arguments": `{"request":"inspect image"}`}},
			}}, "tool_calls")
		case 2:
			writeFakeOpenAIResponse(w, body.Stream, map[string]any{"role": "assistant", "tool_calls": []any{
				map[string]any{"index": 0, "id": "progress", "type": "function", "function": map[string]any{"name": "update_progress", "arguments": `{"step":"private-progress"}`}},
				map[string]any{"index": 1, "id": "file", "type": "function", "function": map[string]any{"name": "get_image", "arguments": `{"file_id":"private-image"}`}},
			}}, "tool_calls")
		case 3:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"private-provider-diagnostic","type":"invalid_request_error"}}`))
		default:
			writeFakeOpenAIResponse(w, body.Stream, map[string]any{"role": "assistant", "content": "Image unavailable."}, "stop")
		}
	}))
	t.Cleanup(server.Close)

	child := &config.SubAgentConfig{
		Name: "child", Description: "Inspect images", Model: &config.Model{Model: "child", BaseUrl: server.URL},
		Tools: []string{"get_image", "update_progress"}, MaxResultChars: 16,
	}
	cfg := &config.AgentConfig{
		Name: "parent", Model: &config.Model{Model: "parent", BaseUrl: server.URL},
		Agent:  &config.AgentOptions{Enable: true, SubAgents: []*config.SubAgentConfig{nil, {Name: "missing_desc", Model: child.Model}, child}},
		Format: config.AgentOutputConfig{ProgressSummary: &config.ProgressSummaryConfig{Enable: true}},
	}
	parent, err := buildMainAgent(t.Context(), cfg, nil, agentV3SkillCatalog{}, nil)
	require.NoError(t, err)
	trace := NewAgentV3Trace("isolation", -100, 1)
	tc := &TurnContext{
		Config: cfg, Bot: &tb.Bot{URL: server.URL, Token: "fixture-token"},
		progressSteps: []progressStep{{Title: "parent step"}},
		V3:            &AgentV3TurnState{Trace: trace, PromptCacheKey: "parent-key"},
	}
	result, err := parent.Generate(WithTurnContext(t.Context(), tc), []*schema.Message{schema.UserMessage("What is in the picture?")})
	require.NoError(t, err)
	require.Equal(t, "Image unavailable.", result.Content)
	require.Equal(t, []progressStep{{Title: "parent step"}}, tc.progressSteps)
	require.Empty(t, trace.Error)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, requests, 4)
	for _, req := range requests {
		if req.Model == "child" {
			require.Empty(t, req.PromptCacheKey)
		} else {
			require.Equal(t, tc.V3.PromptCacheKey, req.PromptCacheKey)
		}
	}
	require.Equal(t, "child", requests[2].Model)
	last := requests[3].Messages
	require.Equal(t, "tool", last[len(last)-1].Role)
	require.LessOrEqual(t, len([]rune(last[len(last)-1].Content.(string))), child.MaxResultChars)
	payload, err := json.Marshal(requests)
	require.NoError(t, err)
	require.NotContains(t, string(payload), "fixture-token")
	require.NotContains(t, string(payload), "private-provider-diagnostic")
	data, err := json.Marshal(trace)
	require.NoError(t, err)
	for _, secret := range []string{"fixture-token", "private-progress", "private-image", "private-provider-diagnostic"} {
		require.NotContains(t, string(data), secret)
	}
	require.Contains(t, string(data), "HTTP 400")
	require.Contains(t, string(data), "network request failed")
}
