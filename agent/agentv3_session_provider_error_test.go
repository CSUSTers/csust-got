package agentv3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"csust-got/agent/session"
	"csust-got/config"

	einoopenai "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/schema"
	openai "github.com/meguminnnnnnnnn/go-openai"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	tb "gopkg.in/telebot.v3"
)

var (
	errAgentV3ContextToolText = errors.New("tool context_length_exceeded")
	errAgentV3ContextLongText = errors.New("maximum context length exceeded")
	errAgentV3ContextCodeText = errors.New("context_length_exceeded")
	errAgentV3UnknownProvider = errors.New("unknown provider")
)

func TestAgentV3ProviderContextErrorSDKCodeAlwaysMatches(t *testing.T) {
	actual := &openai.APIError{Code: "context_length_exceeded", HTTPStatusCode: 400, Message: "PRIVATE_TOKEN <html>private error</html>"}
	modelErr := &einoopenai.APIError{Code: "context_length_exceeded", HTTPStatusCode: 400, Message: actual.Message}
	for _, err := range []error{actual, fmt.Errorf("model failed: %w", actual), modelErr, fmt.Errorf("model failed: %w", modelErr)} {
		require.True(t, isAgentV3ProviderContextLimit(err))
		safe := agentV3ContextLimitError{cause: err}
		require.ErrorIs(t, safe, err)
		require.ErrorIs(t, safe, errAgentV3ProviderContextLimit)
		require.True(t, isAgentV3ProviderContextLimit(safe))
		require.NotContains(t, safe.Error(), "PRIVATE_TOKEN")
		require.NotContains(t, safe.Error(), "<html>")
		require.NotContains(t, friendlyAgentErrorMessage(err), "PRIVATE_TOKEN")
		require.NotContains(t, friendlyAgentErrorMessage(err), "<html>")
	}
	for _, err := range []error{
		nil,
		errAgentV3ContextToolText,
		errAgentV3ContextLongText,
		&openai.APIError{Code: "rate_limit_exceeded", Message: "maximum context length exceeded"},
		&openai.APIError{Type: "context_length_exceeded", Message: "context_length_exceeded"},
		&openai.APIError{HTTPStatusCode: 429, Code: "rate_limit_exceeded", Message: "maximum context length exceeded"},
		&einoopenai.APIError{Code: "rate_limit_exceeded", Message: "context_length_exceeded"},
		&einoopenai.APIError{Code: map[string]any{"code": "context_length_exceeded"}},
		&openai.APIError{Code: []string{"context_length_exceeded"}},
		&openai.RequestError{HTTPStatusCode: 500, Body: []byte(`{"code":"context_length_exceeded"}`), Err: errAgentV3ContextCodeText},
		&openai.RequestError{HTTPStatusCode: 400, Body: []byte("invalid json"), Err: errAgentV3UnknownProvider},
		fmt.Errorf("node path: [tools]: %w", errAgentV3ContextCodeText),
	} {
		require.False(t, isAgentV3ProviderContextLimit(err), "%v", err)
	}
}

func TestAgentV3ProviderContextLimitBadRequestPatterns(t *testing.T) {
	old := config.BotConfig
	config.BotConfig = nil
	t.Cleanup(func() { config.BotConfig = old })
	vllm := `{"object":"error","type":"BadRequestError","code":400,"message":"This model's maximum context length is 262144 tokens. However, you requested 300000 tokens."}`
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"vLLM body without error wrapper", &openai.RequestError{HTTPStatusCode: 400, Body: []byte(vllm)}, true},
		{"vLLM numeric code in APIError", &openai.APIError{Code: 400, HTTPStatusCode: 400, Type: "BadRequestError", Message: "This model's maximum context length is 262144 tokens."}, true},
		{"vLLM numeric code without HTTP status", &einoopenai.APIError{Code: 400, Message: "This model's maximum context length is 262144 tokens."}, true},
		{"DeepSeek invalid_request_error", &openai.APIError{Type: "invalid_request_error", HTTPStatusCode: 400, Message: "This model's maximum context length is 131072 tokens."}, true},
		{"eino converted DeepSeek error", fmt.Errorf("model: %w", &einoopenai.APIError{Type: "invalid_request_error", HTTPStatusCode: 400, Message: "maximum context length exceeded"}), true},
		{"input length range", &openai.APIError{HTTPStatusCode: 400, Code: "invalid_parameter_error", Message: "Range of input length should be [1, 30720]"}, true},
		{"too many tokens", &openai.APIError{HTTPStatusCode: 400, Message: "Too many tokens in the request"}, true},
		{"exceeds the model's maximum token", &openai.APIError{HTTPStatusCode: 400, Message: "Your prompt exceeds the model's maximum token limit"}, true},
		{"Chinese context length", &openai.APIError{HTTPStatusCode: 400, Message: "请求的上下文长度超出模型上限"}, true},
		{"Chinese exceeds length", &openai.APIError{HTTPStatusCode: 400, Message: "输入超出最大长度"}, true},
		{"generic 400 invalid json", &openai.RequestError{HTTPStatusCode: 400, Body: []byte("invalid json")}, false},
		{"generic 400 parameter error", &openai.APIError{HTTPStatusCode: 400, Code: "invalid_parameter_error", Message: "temperature must be between 0 and 2"}, false},
		{"matching message with 500", &openai.APIError{HTTPStatusCode: 500, Message: "maximum context length exceeded"}, false},
		{"matching message with 429", &openai.APIError{HTTPStatusCode: 429, Code: 429, Message: "maximum context length exceeded"}, false},
		{"empty message", &openai.APIError{HTTPStatusCode: 400}, false},
		{"plain error", errAgentV3ContextLongText, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, isAgentV3ProviderContextLimit(tt.err))
		})
	}
}

func TestAgentV3ProviderContextLimitConfiguredPatternsAndTrace(t *testing.T) {
	withAgentV3Config(t, &config.AgentV3Config{Session: config.AgentV3SessionConfig{ContextOverflow: config.AgentV3SessionContextOverflowConfig{Patterns: []string{`prompt is too long`}}}})
	custom := &openai.APIError{HTTPStatusCode: 400, Message: "prompt is too long: 250000 tokens > 200000 maximum"}
	defaultOnly := &openai.APIError{HTTPStatusCode: 400, Message: "This model's maximum context length is 8192 tokens"}
	require.True(t, isAgentV3ProviderContextLimit(custom))
	require.False(t, isAgentV3ProviderContextLimit(defaultOnly))
	config.BotConfig.AgentV3.Session.ContextOverflow.Patterns = []string{`(unclosed`}
	require.True(t, isAgentV3ProviderContextLimit(defaultOnly))
	config.BotConfig.AgentV3.Session.ContextOverflow.Patterns = nil
	require.True(t, isAgentV3ProviderContextLimit(defaultOnly))
	require.False(t, isAgentV3ProviderContextLimit(custom))
	_, err := compileAgentV3ContextLimitPatterns([]string{`(unclosed`})
	require.Error(t, err)
	compiled, err := compileAgentV3ContextLimitPatterns(nil)
	require.NoError(t, err)
	require.Len(t, compiled, len(agentV3DefaultContextLimitPatterns))

	trace := NewAgentV3Trace("run", 1, 1)
	trace.Spans = []AgentV3TraceSpan{{Name: "model_stream", Error: "raw"}, {Name: "context_build", Error: "other"}}
	setAgentV3ContextLimitTraceError(trace, &openai.APIError{HTTPStatusCode: 400, Message: strings.Repeat("x", 500)})
	require.True(t, strings.HasPrefix(trace.Error, errAgentV3ProviderContextLimit.Error()+": "))
	require.True(t, strings.HasSuffix(trace.Error, "..."))
	require.Equal(t, trace.Error, trace.Spans[0].Error)
	require.Equal(t, "other", trace.Spans[1].Error)
}

func TestAgentV3ProviderContextClassificationUsesActualModelSDK(t *testing.T) {
	for _, body := range []string{"structured", "vllm", "unrelated"} {
		t.Run(body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				switch body {
				case "structured":
					_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded","type":"invalid_request_error","message":"PRIVATE_TOKEN <html>private error</html>"}}`))
				case "vllm":
					_, _ = w.Write([]byte(`{"object":"error","type":"BadRequestError","code":400,"message":"This model's maximum context length is 262144 tokens."}`))
				default:
					_, _ = w.Write([]byte(`<html>bad request PRIVATE_TOKEN</html>`))
				}
			}))
			defer server.Close()
			mdl, err := buildModel(t.Context(), &config.Model{Model: "fixture", BaseUrl: server.URL, ApiKey: "PRIVATE_TOKEN"})
			require.NoError(t, err)
			input := []*schema.Message{schema.UserMessage("request")}
			_, generateErr := mdl.Generate(t.Context(), input)
			require.Error(t, generateErr)
			want := body != "unrelated"
			require.Equal(t, want, isAgentV3ProviderContextLimit(generateErr))
			_, streamErr := mdl.Stream(t.Context(), input)
			require.Error(t, streamErr)
			require.Equal(t, want, isAgentV3ProviderContextLimit(streamErr))
		})
	}
}

func TestAgentV3SessionContextIdentityIsHashedAndIsolated(t *testing.T) {
	old := config.BotConfig
	config.BotConfig = nil
	t.Cleanup(func() { config.BotConfig = old })
	base := &config.AgentConfig{Name: "first", Model: &config.Model{Name: "provider", Model: "model-a", BaseUrl: "https://provider.invalid/private-key", ApiKey: "SECRET"}}
	key := agentV3SessionContextKey(base)
	require.Len(t, key, 64)
	require.NotContains(t, key, "SECRET")
	require.NotContains(t, key, "private-key")
	for _, change := range []func(*config.AgentConfig){
		func(c *config.AgentConfig) { c.Name = "second" },
		func(c *config.AgentConfig) { c.Model.Model = "model-b" },
		func(c *config.AgentConfig) { c.Model.Name = "other-provider" },
		func(c *config.AgentConfig) { c.Model.BaseUrl = "https://other.invalid" },
	} {
		other, model := *base, *base.Model
		other.Model = &model
		change(&other)
		require.NotEqual(t, key, agentV3SessionContextKey(&other))
	}
	base.Model.ApiKey = "ROTATED_SECRET"
	require.Equal(t, key, agentV3SessionContextKey(base))
	config.BotConfig = &config.Config{AgentV3: &config.AgentV3Config{Model: &config.Model{Model: "global-override"}}}
	require.NotEqual(t, key, agentV3SessionContextKey(base))
}

func TestAgentV3SessionProviderContextRejectsParentOnNextInvocation(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
			f := newAgentSessionFixture(t)
			cfg := &config.AgentConfig{Name: "provider-reject", ContextMode: "reply_chain", Session: config.AgentSessionConfig{LoadContext: true}, Format: config.AgentOutputConfig{StreamOutput: streaming}}
			var attempts atomic.Int32
			var failedTrace *AgentV3Trace
			mdl := &agentSessionModel{scriptedToolModel: &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("fallback final", nil)}}}}
			mdl.before = func(ctx context.Context, input []*schema.Message) error {
				if attempts.Add(1) == 1 {
					failedTrace = GetTurnContext(ctx).V3.Trace
					require.NotNil(t, GetTurnContext(ctx).Session.parent)
					return fmt.Errorf("model: %w", &openai.APIError{Code: "context_length_exceeded", HTTPStatusCode: 400, Message: "PRIVATE_PROVIDER_TOKEN <html>private error</html>"})
				}
				require.Nil(t, GetTurnContext(ctx).Session.parent)
				require.NotContains(t, replySessionSchemaText(input), "REJECTED_ARCHIVE")
				return nil
			}
			f.compile(t, cfg, mdl)
			root := seedAgentSession(t, f, cfg, 50, []*schema.Message{schema.UserMessage("REJECTED_ARCHIVE"), schema.AssistantMessage("old", nil)}, nil)
			before := f.archive(t, root)
			repo := installAgentSessionGate(t, f, session.Options{})
			f.chat(t, cfg, sessionMessage(1100, 7, 0, "first input"), nil)
			traceJSON, err := json.Marshal(failedTrace)
			require.NoError(t, err)
			require.Contains(t, string(traceJSON), errAgentV3ProviderContextLimit.Error())
			require.EqualValues(t, 1, attempts.Load())
			require.EqualValues(t, 1, repo.confirms.Load())
			f.chat(t, cfg, sessionMessage(1200, 7, 60, "second input"), nil)
			require.EqualValues(t, 2, attempts.Load())
			require.EqualValues(t, 1, repo.confirms.Load())
			require.EqualValues(t, 1, repo.releases.Load())
			require.Equal(t, before, f.archive(t, root))
			require.Equal(t, root, f.node(t, 50))
		})
	}
}

func TestAgentV3SessionActualSDKReaderFailureKeepsSafeErrorIdentity(t *testing.T) {
	f := newAgentSessionFixture(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if requests.Add(1) == 1 {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"partial answer\"}}]}\n\n"))
			w.(http.Flusher).Flush()
			_, _ = w.Write([]byte("data: {\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"PRIVATE_SDK_TOKEN <html>private</html>\"}}\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"fallback answer\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()
	modelConfig := &config.Model{Model: "fixture", BaseUrl: server.URL, ApiKey: "PRIVATE_SDK_TOKEN"}
	mdl, err := einoopenai.NewChatModel(t.Context(), &einoopenai.ChatModelConfig{Model: modelConfig.Model, BaseURL: modelConfig.BaseUrl, APIKey: modelConfig.ApiKey})
	require.NoError(t, err)
	save := false
	cfg := &config.AgentConfig{Name: "sdk-reader", ContextMode: "reply_chain", Session: config.AgentSessionConfig{SaveContext: &save, LoadContext: true}, Format: config.AgentOutputConfig{StreamOutput: true, EditInterval: "1h"}}
	f.compile(t, cfg, mdl)
	cfg.Model = modelConfig
	seedAgentSession(t, f, cfg, 50, []*schema.Message{schema.UserMessage("old"), schema.AssistantMessage("answer", nil)}, nil)
	repo := installAgentSessionGate(t, f, session.Options{})
	oldStream := streamAgentV3
	var turn *TurnContext
	streamAgentV3 = func(_ *CustomAgent, ctx context.Context, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		turn = GetTurnContext(ctx)
		return mdl.Stream(ctx, input)
	}
	t.Cleanup(func() { streamAgentV3 = oldStream })
	core, logs := observer.New(zap.DebugLevel)
	restore := zap.ReplaceGlobals(zap.New(core))
	defer restore()
	err = Chat(f.bot.NewContext(tb.Update{Message: sessionMessage(1100, 7, 0, "first")}), cfg, nil)
	require.ErrorIs(t, err, errAgentV3ProviderContextLimit)
	var apiErr *openai.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, "context_length_exceeded", apiErr.Code)
	require.NotContains(t, err.Error(), "PRIVATE_SDK_TOKEN")
	require.NotContains(t, err.Error(), "<html>")
	traceJSON, err := json.Marshal(turn.V3.Trace)
	require.NoError(t, err)
	require.Contains(t, string(traceJSON), errAgentV3ProviderContextLimit.Error())
	require.EqualValues(t, 1, requests.Load())
	f.chat(t, cfg, sessionMessage(1200, 7, 60, "next"), nil)
	require.EqualValues(t, 2, requests.Load())
	require.EqualValues(t, 1, repo.confirms.Load())
	for _, entry := range logs.All() {
		require.NotContains(t, fmt.Sprint(entry.ContextMap()), "PRIVATE_SDK_TOKEN")
	}
}

func TestAgentV3SessionUnknownProviderErrorDoesNotRejectParent(t *testing.T) {
	for _, fault := range []error{
		errAgentV3ContextToolText,
		&openai.APIError{HTTPStatusCode: 429, Code: "rate_limit_exceeded", Message: "context_length_exceeded"},
		&openai.RequestError{HTTPStatusCode: 400, Body: []byte("<html>bad request</html>"), Err: errAgentV3UnknownProvider},
		&openai.RequestError{HTTPStatusCode: 502, Body: []byte("This model's maximum context length is 262144 tokens"), Err: errAgentV3UnknownProvider},
	} {
		t.Run(fmt.Sprintf("%T", fault), func(t *testing.T) {
			f := newAgentSessionFixture(t)
			save := false
			cfg := &config.AgentConfig{Name: "not-rejected", ContextMode: "reply_chain", Session: config.AgentSessionConfig{SaveContext: &save, LoadContext: true}}
			var attempts atomic.Int32
			mdl := &agentSessionModel{scriptedToolModel: &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("success", nil)}}}, before: func(ctx context.Context, _ []*schema.Message) error {
				require.NotNil(t, GetTurnContext(ctx).Session.parent)
				if attempts.Add(1) == 1 {
					return fault
				}
				return nil
			}}
			f.compile(t, cfg, mdl)
			seedAgentSession(t, f, cfg, 50, []*schema.Message{schema.UserMessage("old"), schema.AssistantMessage("answer", nil)}, nil)
			repo := installAgentSessionGate(t, f, session.Options{})
			f.chat(t, cfg, sessionMessage(1100, 7, 0, "first"), nil)
			f.chat(t, cfg, sessionMessage(1200, 7, 60, "second"), nil)
			require.EqualValues(t, 2, repo.confirms.Load())
		})
	}
}

func TestAgentV3SessionProviderContextFailureAfterToolRoundKeepsParent(t *testing.T) {
	f := newAgentSessionFixture(t)
	cfg := &config.AgentConfig{Name: "tool-once", ContextMode: "reply_chain", Session: config.AgentSessionConfig{LoadContext: true}}
	var attempts atomic.Int32
	mdl := &agentSessionModel{scriptedToolModel: &scriptedToolModel{turns: [][]*schema.Message{{sessionToolMessage("side-effect")}, {schema.AssistantMessage("next fallback", nil)}}}, before: func(context.Context, []*schema.Message) error {
		if attempts.Add(1) == 2 {
			return &openai.APIError{Code: "context_length_exceeded", HTTPStatusCode: 400}
		}
		return nil
	}}
	tool := &countingLookupTool{}
	f.compile(t, cfg, mdl, tool)
	seedAgentSession(t, f, cfg, 50, []*schema.Message{schema.UserMessage("old"), schema.AssistantMessage("answer", nil)}, nil)
	repo := installAgentSessionGate(t, f, session.Options{})
	f.chat(t, cfg, sessionMessage(1100, 7, 0, "first"), nil)
	require.EqualValues(t, 2, attempts.Load())
	tool.mu.Lock()
	require.Equal(t, 1, tool.calls)
	tool.mu.Unlock()
	f.chat(t, cfg, sessionMessage(1200, 7, 60, "second"), nil)
	require.EqualValues(t, 3, attempts.Load())
	require.EqualValues(t, 2, repo.confirms.Load())
	tool.mu.Lock()
	require.Equal(t, 1, tool.calls)
	tool.mu.Unlock()
	require.Len(t, mdl.capturedInputs(), 2)
	require.NotContains(t, replySessionSchemaText(mdl.capturedInputs()[1]), "side-effect")
}

func TestAgentV3SessionContextRejectionDoesNotPoisonOtherAgentOrModel(t *testing.T) {
	f := newAgentSessionFixture(t)
	save := false
	cfg := &config.AgentConfig{Name: "original-context", ContextMode: "reply_chain", Session: config.AgentSessionConfig{SaveContext: &save, LoadContext: true}}
	var attempts atomic.Int32
	mdl := &agentSessionModel{scriptedToolModel: &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("new model works", nil)}, {schema.AssistantMessage("fallback works", nil)}}}, before: func(ctx context.Context, _ []*schema.Message) error {
		switch attempts.Add(1) {
		case 1:
			require.NotNil(t, GetTurnContext(ctx).Session.parent)
			return &openai.APIError{Code: "context_length_exceeded", HTTPStatusCode: 400}
		case 2:
			require.NotNil(t, GetTurnContext(ctx).Session.parent)
		default:
			require.Nil(t, GetTurnContext(ctx).Session.parent)
		}
		return nil
	}}
	f.compile(t, cfg, mdl)
	root := seedAgentSession(t, f, cfg, 50, []*schema.Message{schema.UserMessage("old"), schema.AssistantMessage("answer", nil)}, nil)
	repo := installAgentSessionGate(t, f, session.Options{})
	f.chat(t, cfg, sessionMessage(1100, 7, 0, "first"), nil)
	other := &config.AgentConfig{Name: "other-context", ContextMode: "reply_chain"}
	otherModel := &agentSessionModel{scriptedToolModel: &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("other works", nil)}}}, before: func(ctx context.Context, _ []*schema.Message) error {
		require.NotNil(t, GetTurnContext(ctx).Session.parent)
		return nil
	}}
	f.compile(t, other, otherModel)
	current := sessionMessage(1200, 7, 60, "other")
	current.ReplyTo = sessionMessage(50, 8, 0, "quote")
	f.chat(t, other, current, &config.AgentTrigger{Reply: true})
	cfg.Model.Model = "other-model"
	f.chat(t, cfg, sessionMessage(1300, 7, 120, "changed model"), nil)
	cfg.Model.Model = "fixture"
	f.chat(t, cfg, sessionMessage(1400, 7, 180, "original model"), nil)
	require.EqualValues(t, 3, repo.confirms.Load())
	require.Equal(t, root, f.node(t, 50))
}
