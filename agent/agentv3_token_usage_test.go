package agentv3

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"csust-got/config"
	"csust-got/orm"

	"github.com/alicebob/miniredis/v2/server"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	tb "gopkg.in/telebot.v3"
)

// avoidMidnight keeps a test within one day in Beijing: its counters would not be found under the key of the next one.
func avoidMidnight() {
	if now := beijingNow(); now.Add(5*time.Second).Day() != now.Day() {
		time.Sleep(5 * time.Second)
	}
}

func trackTokenUsage(t *testing.T) {
	t.Helper()
	avoidMidnight()
	tokenUsageSaves.Store(newInflightTurns())
	t.Cleanup(closeTokenUsageSaves)
}

func requireTokenUsage(t *testing.T, bot string, want map[string]orm.AgentV3TokenUsage) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		got, err := orm.AgentV3GetTokenUsage(t.Context(), orm.AgentV3Scope{Bot: bot, Platform: agentV3Platform, ChatID: -100}, beijingNow(), 1)
		require.NoError(c, err)
		assert.Equal(c, want, got[0])
	}, 5*time.Second, 5*time.Millisecond)
}

func usageMessage(content string, usage orm.AgentV3TokenUsage) *schema.Message {
	msg := schema.AssistantMessage(content, nil)
	msg.ResponseMeta = &schema.ResponseMeta{Usage: &schema.TokenUsage{
		PromptTokens:            int(usage.Prompt),
		PromptTokenDetails:      schema.PromptTokenDetails{CachedTokens: int(usage.Cached)},
		CompletionTokens:        int(usage.Completion),
		CompletionTokensDetails: schema.CompletionTokensDetails{ReasoningTokens: int(usage.Reasoning)},
	}}
	return msg
}

func TestRetryingChatModelRecordsTokenUsage(t *testing.T) {
	full := orm.AgentV3TokenUsage{Calls: 1, Prompt: 100, Cached: 60, Completion: 20, Reasoning: 5}
	partial := orm.AgentV3TokenUsage{Calls: 1, Prompt: 100, Completion: 3}
	unreported := orm.AgentV3TokenUsage{Calls: 1, Unreported: 1}
	plain := schema.AssistantMessage("answer", nil)
	tests := []struct {
		name     string
		generate []retryGenerateStep
		stream   []retryStreamStep
		want     orm.AgentV3TokenUsage
	}{
		{name: "generate", generate: []retryGenerateStep{{msg: usageMessage("answer", full)}}, want: full},
		{name: "generate without usage", generate: []retryGenerateStep{{msg: plain}}, want: unreported},
		{name: "generate with zero usage", generate: []retryGenerateStep{{msg: usageMessage("answer", orm.AgentV3TokenUsage{})}}, want: unreported},
		{name: "refused generate has no answer to count", generate: []retryGenerateStep{{err: errRetryStubUpstream500}, {msg: usageMessage("answer", full)}}, want: full},
		{name: "stream repeats its usage", stream: []retryStreamStep{{chunks: []*schema.Message{
			usageMessage("an", orm.AgentV3TokenUsage{Prompt: 100, Cached: 60, Completion: 1}),
			usageMessage("swer", orm.AgentV3TokenUsage{Prompt: 100, Completion: 20, Reasoning: 5}),
			usageMessage("", orm.AgentV3TokenUsage{}),
		}}}, want: full},
		{name: "stream without usage", stream: []retryStreamStep{{chunks: []*schema.Message{plain}}}, want: unreported},
		{name: "broken streams count besides their retry", stream: []retryStreamStep{
			{chunks: []*schema.Message{plain}, recvErr: errRetryStubUpstream500},
			{chunks: []*schema.Message{usageMessage("ans", partial)}, recvErr: errRetryStubUpstream500},
			{chunks: []*schema.Message{usageMessage("answer", full)}},
		}, want: full.Add(partial).Add(unreported)},
		{name: "refused stream has no answer to count", stream: []retryStreamStep{{err: errRetryStubUpstream500}, {chunks: []*schema.Message{usageMessage("answer", full)}}}, want: full},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mini := setupReplySessionRedis(t)
			config.BotConfig.AgentV3.TokenUsageRetentionDays = 7
			trackTokenUsage(t)
			trace := NewAgentV3Trace("run", -100, 1)
			ctx := WithTurnContext(t.Context(), &TurnContext{ChatID: -100, BotUser: &tb.User{Username: "usagebot"}, SessionID: "ses_1", RunID: "run", V3: &AgentV3TurnState{Trace: trace}})
			stub := &retryStubModel{generateSteps: tt.generate, streamSteps: tt.stream}
			mdl, err := newRetryingChatModel(stub, &config.Model{Model: "vendor/main:free", RetryInitialInterval: "1ms"}).WithTools(nil)
			require.NoError(t, err)
			if tt.generate != nil {
				_, err = mdl.Generate(ctx, nil)
				require.NoError(t, err)
			} else {
				stream, err := mdl.Stream(ctx, nil)
				require.NoError(t, err)
				defer stream.Close()
				for err == nil {
					_, err = stream.Recv()
				}
				require.ErrorIs(t, err, io.EOF)
			}

			got := orm.AgentV3TokenUsage{Calls: tt.want.Calls, Unreported: tt.want.Unreported, Prompt: int64(trace.PromptTokens), Cached: int64(trace.CachedTokens), Completion: int64(trace.CompletionTokens), Reasoning: int64(trace.ReasoningTokens)}
			require.Equal(t, tt.want, got, "the trace is complete when the call returns")
			closeTokenUsageSaves()
			requireTokenUsage(t, "usagebot", map[string]orm.AgentV3TokenUsage{"vendor/main:free": tt.want})
			conversation, err := orm.AgentV3GetSessionTokenUsage(t.Context(), orm.AgentV3Scope{Bot: "usagebot", Platform: agentV3Platform, ChatID: -100}, "ses_1", "")
			require.NoError(t, err)
			require.Equal(t, map[string]orm.AgentV3TokenUsage{"vendor/main:free": tt.want}, conversation)
			for _, key := range mini.Keys() {
				ttl := 7 * 24 * time.Hour
				if strings.HasSuffix(key, ":ses_1") {
					ttl = (24 + 48) * time.Hour
				}
				require.InDelta(t, ttl, mini.TTL(key), float64(time.Minute), key)
			}
		})
	}
}

func TestTokenUsageSurvivesCanceledAndAbandonedCalls(t *testing.T) {
	setupReplySessionRedis(t)
	trackTokenUsage(t)
	turn := WithTurnContext(t.Context(), &TurnContext{ChatID: -100})
	usage := orm.AgentV3TokenUsage{Calls: 1, Prompt: 100, Completion: 20}

	canceled, cancel := context.WithCancel(turn)
	cancel()
	_, err := newRetryingChatModel(&retryStubModel{generateSteps: []retryGenerateStep{{msg: usageMessage("late answer", usage)}}}, &config.Model{Model: "canceled"}).Generate(canceled, nil)
	require.NoError(t, err)

	upstream, provider := schema.Pipe[*schema.Message](0)
	stream, err := newRetryingChatModel(&sessionCaptureTestModel{stream: func(context.Context, []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		return upstream, nil
	}}, &config.Model{Model: "abandoned"}).Stream(turn, nil)
	require.NoError(t, err)
	stream.Close()
	provider.Send(usageMessage("x", orm.AgentV3TokenUsage{Prompt: 100}), nil)

	requireTokenUsage(t, agentV3DefaultBotName, map[string]orm.AgentV3TokenUsage{
		"canceled":  usage,
		"abandoned": {Calls: 1, Prompt: 100},
	})
}

func TestTokenUsageRedisNeverDisturbsTheAnswer(t *testing.T) {
	generate := func(t *testing.T) {
		t.Helper()
		mdl := newRetryingChatModel(&retryStubModel{generateSteps: []retryGenerateStep{{msg: schema.AssistantMessage("answer", nil)}}}, &config.Model{Model: "main"})
		msg, err := mdl.Generate(WithTurnContext(t.Context(), &TurnContext{ChatID: -100}), nil)
		require.NoError(t, err)
		require.Equal(t, "answer", msg.Content)
	}

	t.Run("shutdown waits for a slow write", func(t *testing.T) {
		mini := setupReplySessionRedis(t)
		trackTokenUsage(t)
		held := make(chan struct{})
		release := sync.OnceFunc(func() { close(held) })
		t.Cleanup(release)
		mini.Server().SetPreHook(func(_ *server.Peer, command string, _ ...string) bool {
			if command == "HINCRBY" {
				<-held
			}
			return false
		})
		generate(t)
		closed := make(chan struct{})
		go func() { closeTokenUsageSaves(); close(closed) }()
		select {
		case <-closed:
			t.Fatal("shutdown did not wait for the pending write")
		case <-time.After(50 * time.Millisecond):
		}
		release()
		<-closed
		got, err := orm.AgentV3GetTokenUsage(t.Context(), orm.AgentV3Scope{ChatID: -100}, beijingNow(), 1)
		require.NoError(t, err)
		require.Equal(t, map[string]orm.AgentV3TokenUsage{"main": {Calls: 1, Unreported: 1}}, got[0])
	})

	t.Run("failure is only a warning", func(t *testing.T) {
		mini := setupReplySessionRedis(t)
		trackTokenUsage(t)
		core, logs := observer.New(zap.WarnLevel)
		t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
		mini.SetError("ERR fixture failure")
		generate(t)
		closeTokenUsageSaves()
		require.Equal(t, 1, logs.FilterMessage("agentv3: failed to save token usage").Len())
	})
}

func TestTokenUsageOfAWholeRun(t *testing.T) {
	avoidMidnight()
	f := newAgentSessionFixture(t)
	allowLoopbackImageTargets(t)
	usage := map[string]orm.AgentV3TokenUsage{
		"main":   {Calls: 1, Prompt: 1000, Cached: 600, Completion: 50, Reasoning: 20},
		"child":  {Calls: 1, Prompt: 200, Cached: 10, Completion: 30, Reasoning: 7},
		"vision": {Calls: 1, Prompt: 3000, Completion: 40},
		"small":  {Calls: 1, Prompt: 90, Completion: 9},
	}
	png := makeTestPNG(t, 8, 8, color.RGBA{A: 255})
	image := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	t.Cleanup(image.Close)
	toolCall := func(index int, name, args string) map[string]any {
		return map[string]any{"index": index, "id": name, "type": "function", "function": map[string]any{"name": name, "arguments": args}}
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			fakeOpenAIRequest
			StreamOptions struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		message, finish := map[string]any{"role": "assistant", "content": body.Model + " answer"}, "stop"
		if body.Model == "main" && body.Messages[len(body.Messages)-1].Role == "user" {
			message, finish = map[string]any{"role": "assistant", "content": "", "tool_calls": []any{
				toolCall(0, "child", `{"request":"look it up"}`),
				toolCall(1, "analyze_image", fmt.Sprintf(`{"url":%q}`, image.URL+"/a.png")),
				toolCall(2, "update_progress", `{"content":"a long raw progress text"}`),
			}}, "tool_calls"
		}
		reported := map[string]any{
			"prompt_tokens":             usage[body.Model].Prompt,
			"prompt_tokens_details":     map[string]any{"cached_tokens": usage[body.Model].Cached},
			"completion_tokens":         usage[body.Model].Completion,
			"completion_tokens_details": map[string]any{"reasoning_tokens": usage[body.Model].Reasoning},
		}
		if !body.Stream {
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}}, "usage": reported})
			return
		}
		chunks := []any{
			map[string]any{"choices": []any{map[string]any{"index": 0, "delta": message}}},
			map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}},
		}
		if body.StreamOptions.IncludeUsage {
			chunks = append(chunks, map[string]any{"choices": []any{}, "usage": reported})
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range chunks {
			data, _ := json.Marshal(chunk)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(provider.Close)
	providerModel := func(name string) *config.Model {
		return &config.Model{Model: name, BaseUrl: provider.URL, ApiKey: "fixture"}
	}
	cfg := &config.AgentConfig{
		Name: "whole", ContextMode: "reply_chain", Model: providerModel("main"),
		Agent: &config.AgentOptions{
			Enable: true, Tools: []string{"analyze_image", "update_progress"},
			ToolModels: map[string]*config.Model{"analyze_image": providerModel("vision")},
			SubAgents:  []*config.SubAgentConfig{{Name: "child", Description: "research", Model: providerModel("child")}},
		},
		Format: config.AgentOutputConfig{ProgressSummary: &config.ProgressSummaryConfig{Enable: true, Model: providerModel("small")}},
	}
	tracePath := filepath.Join(t.TempDir(), "trace.jsonl")
	config.BotConfig.Agents = &config.AgentV3Configs{cfg}
	config.BotConfig.AgentV3.Observability = config.AgentV3ObservabilityConfig{Enable: true, JSONLPath: tracePath}
	oldCron := cronService.Swap(nil)
	t.Cleanup(func() { Close(); cronService.Store(oldCron) })
	require.NoError(t, Init(t.Context()))
	f.mini.Server().SetPreHook(func(_ *server.Peer, command string, _ ...string) bool {
		if command == "HINCRBY" {
			time.Sleep(50 * time.Millisecond)
		}
		return false
	})
	f.chat(t, cfg, sessionMessage(10, 7, 0, "question"), &config.AgentTrigger{Command: "ask"})
	Close()

	usage["main"] = usage["main"].Add(usage["main"])
	scope := orm.AgentV3Scope{Bot: "sessionbot", Platform: agentV3Platform, ChatID: -100}
	days, err := orm.AgentV3GetTokenUsage(t.Context(), scope, beijingNow(), 1)
	require.NoError(t, err)
	require.Equal(t, usage, days[0])

	var total orm.AgentV3TokenUsage
	for _, u := range usage {
		total = total.Add(u)
	}
	summary, err := orm.AgentV3GetTraceSummary(t.Context(), scope)
	require.NoError(t, err)
	require.NotNil(t, summary)
	line, err := os.ReadFile(tracePath)
	require.NoError(t, err)
	var trace AgentV3Trace
	require.NoError(t, json.Unmarshal(line, &trace))
	want := []int{int(total.Prompt), int(total.Cached), int(total.Completion), int(total.Reasoning)}
	require.Equal(t, want, []int{summary.PromptTokens, summary.CachedTokens, summary.CompletionTokens, summary.ReasoningTokens})
	require.Equal(t, want, []int{trace.PromptTokens, trace.CachedTokens, trace.CompletionTokens, trace.ReasoningTokens})

	conversations := lo.FilterMap(f.mini.Keys(), func(key string, _ int) (string, bool) {
		_, id, found := strings.Cut(key, ":-100:token_usage:")
		return id, found
	})
	require.Len(t, conversations, 1)
	conversation, err := orm.AgentV3GetSessionTokenUsage(t.Context(), scope, conversations[0], "")
	require.NoError(t, err)
	require.Equal(t, usage, conversation)
	conversation, err = orm.AgentV3GetSessionTokenUsage(t.Context(), scope, conversations[0], trace.RunID)
	require.NoError(t, err)
	require.Empty(t, conversation, "every call counts for the run")
}

func TestTokenUsageOfBackgroundCallsBelongsToTheChat(t *testing.T) {
	usage := orm.AgentV3TokenUsage{Calls: 1, Prompt: 500, Completion: 40}
	reporting := func(name string) model.ToolCallingChatModel {
		return newRetryingChatModel(&retryStubModel{
			generateSteps: []retryGenerateStep{{msg: usageMessage("answer", usage)}},
			streamSteps:   []retryStreamStep{{chunks: []*schema.Message{usageMessage("answer", usage)}}},
		}, &config.Model{Model: name})
	}

	t.Run("cron", func(t *testing.T) {
		f := newCronFixture(t)
		trackTokenUsage(t)
		agent, err := NewCustomAgent(t.Context(), &CustomAgentConfig{Name: "runner", Model: reporting("cron-model"), MaxSteps: 4})
		require.NoError(t, err)
		value, _ := compiledAgents.Load("runner")
		value.(*CompiledAgent).Agent = agent
		f.runTask(t, f.create(t))
		requireTokenUsage(t, "cronbot", map[string]orm.AgentV3TokenUsage{"cron-model": usage})
	})

	t.Run("session compaction", func(t *testing.T) {
		f := newAgentSessionFixture(t)
		trackTokenUsage(t)
		cfg := &config.AgentConfig{Name: "compact", ContextMode: "reply_chain"}
		f.compile(t, cfg, &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("one", nil)}, {schema.AssistantMessage("two", nil)}, {schema.AssistantMessage("three", nil)}}})
		c := attachCompactor(t, f, config.AgentV3SessionCompactConfig{Enable: true, ThresholdTokens: 1, KeepRecentTurns: 2}, reporting("summarizer"))
		_, _, last := compactChatChain(t, f, cfg, c)
		requireTokenUsage(t, "sessionbot", map[string]orm.AgentV3TokenUsage{"summarizer": usage})
		require.Equal(t, tokenUsageTable("这个对话串", map[string]orm.AgentV3TokenUsage{"summarizer": usage}), f.askTokenUsage(t, tb.ChatPrivate, &tb.Message{ID: last}))
	})
}

// askTokenUsage sends /token_usage as a reply to replyTo and returns the only answer: the Markdown of a rich message or a plain text.
func (f *agentSessionFixture) askTokenUsage(t *testing.T, chatType tb.ChatType, replyTo *tb.Message) string {
	t.Helper()
	message := sessionMessage(10, 7, 0, "/token_usage")
	message.Chat.Type, message.ReplyTo = chatType, replyTo
	ctx := &replyCaptureContext{Context: f.bot.NewContext(tb.Update{Message: message})}
	transport := f.telegramClient.Transport
	defer func() { f.telegramClient.Transport = transport }()
	var answers []string
	f.telegramClient.Transport = testRoundTripper(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		if strings.HasSuffix(req.URL.Path, "/sendRichMessage") && !f.failDelivery {
			var payload telegramSendRichMessagePayload
			if err := json.Unmarshal(body, &payload); err != nil {
				return nil, err
			}
			answers = append(answers, payload.RichMessage.Markdown)
		}
		return transport.RoundTrip(req)
	})
	require.NoError(t, TokenUsageCommand(ctx))
	answers = append(answers, ctx.replies...)
	require.Len(t, answers, 1)
	return answers[0]
}

func TestTokenUsageCommand(t *testing.T) {
	avoidMidnight()
	f := newAgentSessionFixture(t)
	run := func(chatType tb.ChatType) string { return f.askTokenUsage(t, chatType, nil) }
	require.Equal(t, "只有管理员可以查看 token 用量。", run(tb.ChatSuperGroup))
	require.Equal(t, "**本聊天的 token 用量**\n\n**今天**：没有记录\n\n**近 7 天**：没有记录\n\n**近 30 天**：没有记录", run(tb.ChatPrivate))

	scope := agentV3ScopeFromContext(f.bot.NewContext(tb.Update{Message: sessionMessage(10, 7, 0, "")}))
	otherChat := scope
	otherChat.ChatID = -200
	huge := orm.AgentV3TokenUsage{Calls: 1, Prompt: 120_000_000, Completion: 100}
	for _, add := range []struct {
		scope   orm.AgentV3Scope
		daysAgo int
		model   string
		usage   orm.AgentV3TokenUsage
	}{
		{scope, 0, "main", orm.AgentV3TokenUsage{Calls: 12, Unreported: 2, Prompt: 451_600, Cached: 285_000, Completion: 8210, Reasoning: 5120}},
		{scope, 0, "silent:q4_K_M", orm.AgentV3TokenUsage{Calls: 1, Unreported: 1}},
		{scope, 6, "vision", orm.AgentV3TokenUsage{Calls: 3, Prompt: 12_000, Completion: 900}},
		{scope, 7, "main", orm.AgentV3TokenUsage{Calls: 1, Prompt: 9_999, Completion: 1}},
		{scope, 29, "main", huge},
		{scope, 30, "main", huge},
		{otherChat, 0, "main", huge},
	} {
		require.NoError(t, orm.AgentV3AddTokenUsage(t.Context(), add.scope, beijingNow().AddDate(0, 0, -add.daysAgo), add.model, add.usage, 90))
	}
	const (
		header = "\n\n| 模型 | 调用 | 输入 | 缓存 | 输出 | 推理 |\n|:--|--:|--:|--:|--:|--:|"
		main   = "\n| `main` | 12（2 次无数据） | 45.2万 | 63% | 8210 | 5120 |"
		silent = "\n| `silent:q4_K_M` | 1（1 次无数据） | — | — | — | — |"
		vision = "\n| `vision` | 3 | 1.2万 | 0% | 900 | 0 |"
		today  = "**本聊天的 token 用量**\n\n**今天**：共 46.0万 token" + header + main + silent
	)
	require.Equal(t, today+"\n\n**近 7 天**：共 47.3万 token"+header+main+silent+vision+
		"\n\n**近 30 天**：共 1.20亿 token"+header+"\n| `main` | 14（2 次无数据） | 1.20亿 | 0% | 8311 | 5120 |"+silent+vision, run(tb.ChatPrivate))

	config.BotConfig.AgentV3.TokenUsageRetentionDays = 3
	threeDays := today + "\n\n**近 3 天**：共 46.0万 token" + header + main + silent
	require.Equal(t, threeDays, run(tb.ChatPrivate))
	stored, err := orm.GetBotMessageLifecycle(t.Context(), scope.ChatID, f.finalID)
	require.NoError(t, err)
	require.Equal(t, threeDays, stored.Message.Text)

	f.failDelivery = true
	require.Equal(t, strings.NewReplacer("**", "", "`", "").Replace(threeDays), run(tb.ChatPrivate), "Telegram refused the rich message")

	f.mini.SetError("ERR fixture failure")
	require.Equal(t, "读取 token 用量失败，请稍后重试。", run(tb.ChatPrivate))
}

func TestTokenUsageOfAConversation(t *testing.T) {
	f := newAgentSessionFixture(t)
	trackTokenUsage(t)
	f.mini.Server().SetPreHook(func(_ *server.Peer, command string, _ ...string) bool {
		if command == "HGETALL" {
			_ = tokenUsageSaves.Load().wait(t.Context()) // The calls of the question itself are stored before its skill reads.
		}
		return false
	})
	perCall := orm.AgentV3TokenUsage{Calls: 1, Prompt: 1000, Cached: 500, Completion: 50, Reasoning: 10}
	answer := usageMessage("answer", perCall)
	question := usageMessage("", perCall)
	question.ToolCalls = []schema.ToolCall{{ID: "usage", Type: "function", Function: schema.FunctionCall{Name: "load_skill", Arguments: `{"name":"token-usage"}`}}}
	stub := &scriptedToolModel{turns: [][]*schema.Message{{answer}, {answer}, {answer}, {question}, {answer}, {question}, {answer}, {answer}, {answer}}}
	cfg := &config.AgentConfig{Name: "chat", ContextMode: "reply_chain"}
	skills := buildAgentV3BuiltinSkillSnapshot(cfg, config.BotConfig.AgentV3)
	f.compile(t, cfg, newRetryingChatModel(stub, &config.Model{Model: "main"}), &loadSkillTool{}).AgentV3SkillSources = []agentV3SkillSnapshot{skills}
	chat := func(text string, replyTo int) int {
		message, trigger := sessionMessage(10, 7, 0, text), &config.AgentTrigger{Command: "ask"}
		if replyTo != 0 {
			message.ReplyTo, trigger = &tb.Message{ID: replyTo}, &config.AgentTrigger{Reply: true}
		}
		id := f.chat(t, cfg, message, trigger)
		require.NoError(t, tokenUsageSaves.Load().wait(t.Context()))
		return id
	}
	table := func(title string, calls int) string {
		usage := perCall
		for range calls - 1 {
			usage = usage.Add(perCall)
		}
		return tokenUsageTable(title, map[string]orm.AgentV3TokenUsage{"main": usage})
	}

	first := chat("first question", 0)
	chat("another conversation", 0)
	second := chat("second question", first)
	third := chat("how many tokens did we use?", second)
	fourth := chat("and now?", third)
	results := lo.FilterMap(stub.capturedInputs()[6], func(msg *schema.Message, _ int) (string, bool) { return msg.Content, msg.Role == schema.Tool })
	loaded := agentV3LoadedSkillResponse(skills.Skills[0]) + "\n\n"
	require.Equal(t, []string{loaded + table("这个对话串（不含这次提问）", 2), loaded + table("这个对话串（不含这次提问）", 4)}, results)
	for _, id := range []int{first, second, third, fourth} {
		require.Equal(t, table("这个对话串", 6), f.askTokenUsage(t, tb.ChatPrivate, &tb.Message{ID: id}))
	}

	config.BotConfig.AgentV3.Session.ContextOverflow.MaxTokens = 1
	rebuilt := chat("too long for the context", fourth)
	require.Nil(t, f.node(t, rebuilt).Parent)
	require.Equal(t, table("这个对话串", 7), f.askTokenUsage(t, tb.ChatPrivate, &tb.Message{ID: rebuilt}))
	config.BotConfig.AgentV3.Session.ContextOverflow.MaxTokens = 0
	require.NoError(t, f.repo.RejectContext(t.Context(), f.scope(), f.node(t, rebuilt).Ref, agentV3SessionContextKey(cfg)))
	rebuilt = chat("refused by the provider", rebuilt)
	require.Nil(t, f.node(t, rebuilt).Parent)
	require.Equal(t, table("这个对话串", 8), f.askTokenUsage(t, tb.ChatPrivate, &tb.Message{ID: rebuilt}))

	const unknown = "没有找到这条消息所在的对话串。请回复 agent 的回答；对话停止一段时间后，记录会被清理。"
	require.Equal(t, unknown, f.askTokenUsage(t, tb.ChatPrivate, &tb.Message{ID: 9}))
	require.Equal(t, "只有管理员可以查看 token 用量。", f.askTokenUsage(t, tb.ChatSuperGroup, &tb.Message{ID: first}))
	topic := &tb.Message{ID: 9, TopicCreated: &tb.Topic{Name: "topic"}}
	require.Contains(t, f.askTokenUsage(t, tb.ChatPrivate, topic), table("近 30 天", 9))
	f.mini.SetTime(time.Now().Add(2 * time.Hour))
	require.Equal(t, table("这个对话串", 8), f.askTokenUsage(t, tb.ChatPrivate, &tb.Message{ID: rebuilt}))
	require.NoError(t, f.service.Collect(t.Context()))
	require.Equal(t, unknown, f.askTokenUsage(t, tb.ChatPrivate, &tb.Message{ID: rebuilt}), "a lookup does not keep the archive")
	f.mini.SetError("ERR fixture failure")
	require.Equal(t, "读取 token 用量失败，请稍后重试。", f.askTokenUsage(t, tb.ChatPrivate, &tb.Message{ID: first}))
	turn := &TurnContext{V3: &AgentV3TurnState{SkillCatalog: mustAgentV3SkillCatalog(t, agentV3SkillSourceBuiltin, skills.Skills[0])}}
	_, err := (&loadSkillTool{}).InvokableRun(WithTurnContext(t.Context(), turn), `{"name":"token-usage"}`)
	require.ErrorContains(t, err, "fixture failure")
	agentSessionService.Store(nil)
	require.Equal(t, unknown, f.askTokenUsage(t, tb.ChatPrivate, &tb.Message{ID: first}))
}
