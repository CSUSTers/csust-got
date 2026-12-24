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

// avoidMidnight keeps a test within one day in Beijing: its calls would not be found under the key of the next one.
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

// requireTokenUsage compares the calls of today without their time.
func requireTokenUsage(t *testing.T, bot string, want ...orm.AgentV3TokenUsage) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		days, err := orm.AgentV3GetTokenUsage(t.Context(), orm.AgentV3Scope{Bot: bot, Platform: agentV3Platform, ChatID: -100}, beijingNow())
		require.NoError(c, err)
		assert.ElementsMatch(c, want, lo.Map(days[len(days)-1], func(call orm.AgentV3TokenUsage, _ int) orm.AgentV3TokenUsage {
			call.AskedAt = time.Time{}
			return call
		}))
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
	call := orm.AgentV3TokenUsage{SessionID: "ses_1", Question: "张三：为什么", Model: "vendor/main:free"}
	full, partial, unreported := call, call, call
	full.Prompt, full.Cached, full.Completion, full.Reasoning = 100, 60, 20, 5
	partial.Prompt, partial.Completion = 100, 3
	plain := schema.AssistantMessage("answer", nil)
	tests := []struct {
		name     string
		generate []retryGenerateStep
		stream   []retryStreamStep
		want     []orm.AgentV3TokenUsage
	}{
		{name: "generate", generate: []retryGenerateStep{{msg: usageMessage("answer", full)}}, want: []orm.AgentV3TokenUsage{full}},
		{name: "generate without usage", generate: []retryGenerateStep{{msg: plain}}, want: []orm.AgentV3TokenUsage{unreported}},
		{name: "refused generate has no answer to count", generate: []retryGenerateStep{{err: errRetryStubUpstream500}, {msg: usageMessage("answer", full)}}, want: []orm.AgentV3TokenUsage{full}},
		{name: "stream repeats its usage", stream: []retryStreamStep{{chunks: []*schema.Message{
			usageMessage("an", orm.AgentV3TokenUsage{Prompt: 100, Cached: 60, Completion: 1}),
			usageMessage("swer", orm.AgentV3TokenUsage{Prompt: 100, Completion: 20, Reasoning: 5}),
			usageMessage("", orm.AgentV3TokenUsage{}),
		}}}, want: []orm.AgentV3TokenUsage{full}},
		{name: "stream without usage", stream: []retryStreamStep{{chunks: []*schema.Message{plain}}}, want: []orm.AgentV3TokenUsage{unreported}},
		{name: "broken streams count besides their retry", stream: []retryStreamStep{
			{chunks: []*schema.Message{plain}, recvErr: errRetryStubUpstream500},
			{chunks: []*schema.Message{usageMessage("ans", partial)}, recvErr: errRetryStubUpstream500},
			{chunks: []*schema.Message{usageMessage("answer", full)}},
		}, want: []orm.AgentV3TokenUsage{unreported, partial, full}},
		{name: "refused stream has no answer to count", stream: []retryStreamStep{{err: errRetryStubUpstream500}, {chunks: []*schema.Message{usageMessage("answer", full)}}}, want: []orm.AgentV3TokenUsage{full}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupReplySessionRedis(t)
			trackTokenUsage(t)
			trace := NewAgentV3Trace("run", -100, 1)
			ctx := WithTurnContext(t.Context(), &TurnContext{
				ChatID: -100, BotUser: &tb.User{Username: "usagebot"}, SessionID: "ses_1", V3: &AgentV3TurnState{Trace: trace},
				Message: &tb.Message{Text: "/chat 为什么", Sender: &tb.User{FirstName: "张三"}},
			})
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

			sum := sumTokenUsage(tt.want)
			require.Equal(t, []int{int(sum.Prompt), int(sum.Cached), int(sum.Completion), int(sum.Reasoning)},
				[]int{trace.PromptTokens, trace.CachedTokens, trace.CompletionTokens, trace.ReasoningTokens}, "the trace is complete when the call returns")
			closeTokenUsageSaves()
			requireTokenUsage(t, "usagebot", tt.want...)
		})
	}
}

func TestTokenUsageSurvivesCanceledAndAbandonedCalls(t *testing.T) {
	setupReplySessionRedis(t)
	trackTokenUsage(t)
	turn := WithTurnContext(t.Context(), &TurnContext{ChatID: -100})
	usage := orm.AgentV3TokenUsage{Prompt: 100, Completion: 20}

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

	requireTokenUsage(t, agentV3DefaultBotName,
		orm.AgentV3TokenUsage{Model: "canceled", Prompt: 100, Completion: 20},
		orm.AgentV3TokenUsage{Model: "abandoned", Prompt: 100})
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
			if command == "RPUSH" {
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
		requireTokenUsage(t, agentV3DefaultBotName, orm.AgentV3TokenUsage{Model: "main"})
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
		"main":   {Prompt: 1000, Cached: 600, Completion: 50, Reasoning: 20},
		"child":  {Prompt: 200, Cached: 10, Completion: 30, Reasoning: 7},
		"vision": {Prompt: 3000, Completion: 40},
		"small":  {Prompt: 90, Completion: 9},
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
		if body.Model == "main" {
			calls := []any{toolCall(0, "load_skill", `{"name":"submit","args":"main answer"}`)}
			if body.Messages[len(body.Messages)-1].Role == "user" {
				calls = []any{
					toolCall(0, "child", `{"request":"look it up"}`),
					toolCall(1, "analyze_image", fmt.Sprintf(`{"url":%q}`, image.URL+"/a.png")),
					toolCall(2, "update_progress", `{"content":"a long raw progress text"}`),
				}
			}
			message, finish = map[string]any{"role": "assistant", "content": "", "tool_calls": calls}, "tool_calls"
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
		if command == "RPUSH" {
			time.Sleep(50 * time.Millisecond)
		}
		return false
	})
	question := sessionMessage(10, 7, 0, "a question\nthat is longer than its record")
	question.Sender.FirstName = "张三"
	f.chat(t, cfg, question, &config.AgentTrigger{Command: "ask"})
	Close()

	scope := orm.AgentV3Scope{Bot: "sessionbot", Platform: agentV3Platform, ChatID: -100}
	days, err := orm.AgentV3GetTokenUsage(t.Context(), scope, beijingNow())
	require.NoError(t, err)
	calls := days[len(days)-1]
	require.NotEmpty(t, calls)
	require.NotEmpty(t, calls[0].SessionID)
	require.Equal(t, "+08:00", calls[0].AskedAt.Format("Z07:00"))
	require.ElementsMatch(t, lo.Map([]string{"main", "main", "child", "vision", "small"}, func(name string, _ int) orm.AgentV3TokenUsage {
		call := usage[name]
		call.AskedAt, call.SessionID, call.Question, call.Model = calls[0].AskedAt, calls[0].SessionID, "张三：a question that is longer than its...", name
		return call
	}), calls, "every call counts for the question")

	summary, err := orm.AgentV3GetTraceSummary(t.Context(), scope)
	require.NoError(t, err)
	require.NotNil(t, summary)
	line, err := os.ReadFile(tracePath)
	require.NoError(t, err)
	var trace AgentV3Trace
	require.NoError(t, json.Unmarshal(line, &trace))
	total := sumTokenUsage(calls)
	want := []int{int(total.Prompt), int(total.Cached), int(total.Completion), int(total.Reasoning)}
	require.Equal(t, want, []int{summary.PromptTokens, summary.CachedTokens, summary.CompletionTokens, summary.ReasoningTokens})
	require.Equal(t, want, []int{trace.PromptTokens, trace.CachedTokens, trace.CompletionTokens, trace.ReasoningTokens})
}

func TestTokenUsageOfBackgroundCallsBelongsToTheChat(t *testing.T) {
	usage := orm.AgentV3TokenUsage{Prompt: 500, Completion: 40}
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
		require.NoError(t, tokenUsageSaves.Load().wait(t.Context()))
		days, err := orm.AgentV3GetTokenUsage(t.Context(), orm.AgentV3Scope{Bot: "cronbot", Platform: agentV3Platform, ChatID: -100}, beijingNow())
		require.NoError(t, err)
		require.Len(t, days[len(days)-1], 1)
		require.Equal(t, "定时任务：A self-contained scheduled task.", days[len(days)-1][0].Question)
	})

	t.Run("session compaction", func(t *testing.T) {
		f := newAgentSessionFixture(t)
		trackTokenUsage(t)
		cfg := &config.AgentConfig{Name: "compact", ContextMode: "reply_chain"}
		f.compile(t, cfg, &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("one", nil)}, {schema.AssistantMessage("two", nil)}, {schema.AssistantMessage("three", nil)}}})
		c := attachCompactor(t, f, config.AgentV3SessionCompactConfig{Enable: true, ThresholdTokens: 1, KeepRecentTurns: 2}, reporting("summarizer"))
		_, _, last := compactChatChain(t, f, cfg, c)
		require.NoError(t, tokenUsageSaves.Load().wait(t.Context()))
		call := usage
		call.Model = "summarizer"
		require.Equal(t, tokenUsageTable("这个对话串", []orm.AgentV3TokenUsage{call}), f.askTokenUsage(t, &tb.Message{ID: last}))
	})
}

// askTokenUsage sends /token_usage as a reply to replyTo and returns the only answer: the Markdown of a rich message or a plain text.
func (f *agentSessionFixture) askTokenUsage(t *testing.T, replyTo *tb.Message) string {
	t.Helper()
	message := sessionMessage(10, 7, 0, "/token_usage")
	message.ReplyTo = replyTo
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
	run := func() string { return f.askTokenUsage(t, nil) }
	require.Equal(t, "**本聊天的 token 用量**\n\n**今天**：没有记录\n\n**近 7 天**：没有记录\n\n**近 30 天**：没有记录", run())

	scope := agentV3ScopeFromContext(f.bot.NewContext(tb.Update{Message: sessionMessage(10, 7, 0, "")}))
	otherChat := scope
	otherChat.ChatID = -200
	huge := orm.AgentV3TokenUsage{Model: "main", Prompt: 120_000_000, Completion: 100}
	for _, add := range []struct {
		scope   orm.AgentV3Scope
		daysAgo int
		call    orm.AgentV3TokenUsage
	}{
		{scope, 0, orm.AgentV3TokenUsage{Model: "main", Prompt: 400_000, Cached: 285_000, Completion: 8000, Reasoning: 5000}},
		{scope, 0, orm.AgentV3TokenUsage{Model: "main", Prompt: 51_600, Completion: 210, Reasoning: 120}},
		{scope, 0, orm.AgentV3TokenUsage{Model: "main"}},
		{scope, 0, orm.AgentV3TokenUsage{Model: "silent:q4_K_M"}},
		{scope, 6, orm.AgentV3TokenUsage{Model: "vision", Prompt: 12_000, Completion: 900}},
		{scope, 7, orm.AgentV3TokenUsage{Model: "main", Prompt: 9_999, Completion: 1}},
		{scope, 29, huge},
		{scope, 30, huge},
		{otherChat, 0, huge},
	} {
		add.call.AskedAt = beijingNow().AddDate(0, 0, -add.daysAgo)
		require.NoError(t, orm.AgentV3AddTokenUsage(t.Context(), add.scope, add.call))
	}
	const (
		header = "\n\n| 模型 | 调用 | 输入 | 缓存 | 输出 | 推理 |\n|:--|--:|--:|--:|--:|--:|"
		main   = "\n| `main` | 3（1 次无数据） | 45.2万 | 63% | 8210 | 5120 |"
		silent = "\n| `silent:q4_K_M` | 1（1 次无数据） | — | — | — | — |"
		vision = "\n| `vision` | 1 | 1.2万 | 0% | 900 | 0 |"
		want   = "**本聊天的 token 用量**\n\n**今天**：共 46.0万 token" + header + main + silent +
			"\n\n**近 7 天**：共 47.3万 token" + header + main + silent + vision +
			"\n\n**近 30 天**：共 1.20亿 token" + header + "\n| `main` | 5（1 次无数据） | 1.20亿 | 0% | 8311 | 5120 |" + silent + vision
	)
	require.Equal(t, want, run())
	stored, err := orm.GetBotMessageLifecycle(t.Context(), scope.ChatID, f.finalID)
	require.NoError(t, err)
	require.Equal(t, want, stored.Message.Text)

	f.failDelivery = true
	require.Equal(t, strings.NewReplacer("**", "", "`", "").Replace(want), run(), "Telegram refused the rich message")

	f.mini.SetError("ERR fixture failure")
	require.Equal(t, "读取 token 用量失败，请稍后重试。", run())
}

func TestTokenUsageOfAConversation(t *testing.T) {
	f := newAgentSessionFixture(t)
	trackTokenUsage(t)
	f.mini.Server().SetPreHook(func(_ *server.Peer, command string, _ ...string) bool {
		if command == "LRANGE" {
			_ = tokenUsageSaves.Load().wait(t.Context()) // The calls of the question itself are stored before its skill reads.
		}
		return false
	})
	perCall := orm.AgentV3TokenUsage{Model: "main", Prompt: 1000, Cached: 500, Completion: 50, Reasoning: 10}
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
	used := func(calls int) []orm.AgentV3TokenUsage {
		return lo.RepeatBy(calls, func(int) orm.AgentV3TokenUsage { return perCall })
	}
	table := func(title string, calls int) string { return tokenUsageTable(title, used(calls)) }

	first := chat("first question", 0)
	chat("another conversation", 0)
	second := chat("second question", first)
	third := chat("how many tokens did we use?", second)
	fourth := chat("and now?", third)
	results := lo.FilterMap(stub.capturedInputs()[6], func(msg *schema.Message, _ int) (string, bool) { return msg.Content, msg.Role == schema.Tool })
	loaded := func(conversation, chat int) string {
		days := make([][]orm.AgentV3TokenUsage, 30)
		days[29] = used(chat)
		return agentV3LoadedSkillResponse(skills.Skills[1]) + "\n\n" + table("这个对话串（不含这次提问）", conversation) + "\n\n" + chatTokenUsage(days) +
			"\n\n**每天**：" + beijingNow().Format(time.DateOnly) + " " + tokenCount(used(chat))
	}
	require.Equal(t, []string{loaded(2, 4), loaded(4, 6)}, results)
	for _, id := range []int{first, second, third, fourth} {
		require.Equal(t, table("这个对话串", 6), f.askTokenUsage(t, &tb.Message{ID: id}))
	}

	config.BotConfig.AgentV3.Session.ContextOverflow.MaxTokens = 1
	rebuilt := chat("too long for the context", fourth)
	require.Nil(t, f.node(t, rebuilt).Parent)
	require.Equal(t, table("这个对话串", 7), f.askTokenUsage(t, &tb.Message{ID: rebuilt}))
	config.BotConfig.AgentV3.Session.ContextOverflow.MaxTokens = 0
	require.NoError(t, f.repo.RejectContext(t.Context(), f.scope(), f.node(t, rebuilt).Ref, agentV3SessionContextKey(cfg)))
	rebuilt = chat("refused by the provider", rebuilt)
	require.Nil(t, f.node(t, rebuilt).Parent)
	require.Equal(t, table("这个对话串", 8), f.askTokenUsage(t, &tb.Message{ID: rebuilt}))

	const unknown = "没有找到这条消息所在的对话串。请回复 agent 的回答；对话停止一段时间后，记录会被清理。"
	require.Equal(t, unknown, f.askTokenUsage(t, &tb.Message{ID: 9}))

	topic := &tb.Message{ID: 9, TopicCreated: &tb.Topic{Name: "topic"}}
	require.Contains(t, f.askTokenUsage(t, topic), table("近 30 天", 9))
	f.mini.SetTime(time.Now().Add(2 * time.Hour))
	require.Equal(t, table("这个对话串", 8), f.askTokenUsage(t, &tb.Message{ID: rebuilt}))
	require.NoError(t, f.service.Collect(t.Context()))
	require.Equal(t, unknown, f.askTokenUsage(t, &tb.Message{ID: rebuilt}), "a lookup does not keep the archive")
	f.mini.SetError("ERR fixture failure")
	require.Equal(t, "读取 token 用量失败，请稍后重试。", f.askTokenUsage(t, &tb.Message{ID: first}))
	turn := &TurnContext{V3: &AgentV3TurnState{SkillCatalog: mustAgentV3SkillCatalog(t, agentV3SkillSourceBuiltin, skills.Skills[1])}}
	for _, day := range []string{"", "2026-12-24"} {
		_, err := (&loadSkillTool{}).InvokableRun(WithTurnContext(t.Context(), turn), `{"name":"token-usage","args":"`+day+`"}`)
		require.ErrorContains(t, err, "ERR fixture failure")
	}
	f.mini.SetError("")
	agentSessionService.Store(nil)
	require.Equal(t, unknown, f.askTokenUsage(t, &tb.Message{ID: first}))
}

func TestTokenUsageOfADay(t *testing.T) {
	setupReplySessionRedis(t)
	scope := orm.AgentV3Scope{Bot: "usagebot", Platform: agentV3Platform, ChatID: -100}
	for _, add := range []struct {
		at   string
		call orm.AgentV3TokenUsage
	}{
		{"2026-12-23T23:58:00+08:00", orm.AgentV3TokenUsage{SessionID: "ses_1", Question: "张三：帮我看看这个报错", Model: "main", Prompt: 11_000, Completion: 1000}},
		{"2026-12-24T08:00:00+08:00", orm.AgentV3TokenUsage{SessionID: "ses_2", Question: "定时任务：汇总昨天的消息", Model: "main", Prompt: 20_000, Completion: 500}},
		{"2026-12-24T08:00:00+08:00", orm.AgentV3TokenUsage{SessionID: "ses_2", Question: "定时任务：汇总昨天的消息", Model: "small", Prompt: 3000, Completion: 100}},
		{"2026-12-24T09:40:00+08:00", orm.AgentV3TokenUsage{SessionID: "ses_1", Question: "李四：为什么", Model: "main", Prompt: 12_000, Cached: 11_000, Completion: 200}},
		{"2026-12-24T00:03:00+08:00", orm.AgentV3TokenUsage{SessionID: "ses_1", Question: "张三：那怎么改", Model: "main", Prompt: 15_000, Cached: 11_000, Completion: 300}},
	} {
		at, err := time.Parse(time.RFC3339, add.at)
		require.NoError(t, err)
		add.call.AskedAt = at
		require.NoError(t, orm.AgentV3AddTokenUsage(t.Context(), scope, add.call))
	}
	skill := buildAgentV3BuiltinSkillSnapshot(nil, &config.AgentV3Config{}).Skills[1]
	turn := &TurnContext{V3: &AgentV3TurnState{
		Scope: scope, SkillCatalog: mustAgentV3SkillCatalog(t, agentV3SkillSourceBuiltin, skill),
		frameTime: time.Date(2026, 12, 24, 15, 0, 0, 0, beijingFallbackLocation),
	}}
	load := func(args string) (string, error) {
		got, err := (&loadSkillTool{}).InvokableRun(WithTurnContext(t.Context(), turn), `{"name":"token-usage","args":"`+args+`"}`)
		return strings.TrimPrefix(got, agentV3LoadedSkillResponse(skill)+"\n\n"), err
	}

	got, err := load("2026-12-24")
	require.NoError(t, err)
	require.Equal(t, `**2026-12-24**：共 5.1万 token

| 模型 | 调用 | 输入 | 缓存 | 输出 | 推理 |
|:--|--:|--:|--:|--:|--:|
| `+"`main`"+` | 3 | 4.7万 | 47% | 1000 | 0 |
| `+"`small`"+` | 1 | 3000 | 0% | 100 | 0 |

**每小时**：00时 1.5万，08时 2.4万，09时 1.2万

**每个对话串**：
- 张三：帮我看看这个报错（共 2.8万：输入 2.7万，其中缓存 2.2万，输出 500；00:03:00 1.5万，09:40:00 1.2万）
- 定时任务：汇总昨天的消息（共 2.4万：输入 2.3万，其中缓存 0，输出 600；08:00:00 2.4万）`, got)

	got, err = load("2026-12-01")
	require.NoError(t, err)
	require.Equal(t, "**2026-12-01**：没有记录\n\n**每小时**：\n\n**每个对话串**：", got)

	_, err = load("today")
	require.Equal(t, "args must be a day such as 2026-12-24", safeAgentError(err))
}
