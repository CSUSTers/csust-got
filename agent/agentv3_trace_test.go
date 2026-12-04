package agentv3

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"csust-got/config"
	"csust-got/orm"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type barrierTraceWriterState struct {
	mu      sync.Mutex
	data    []byte
	entered chan struct{}
	release <-chan struct{}
}

type barrierTraceWriter struct {
	state   *barrierTraceWriterState
	entered bool
}

func (w *barrierTraceWriter) Write(data []byte) (int, error) {
	w.state.mu.Lock()
	w.state.data = append(w.state.data, data...)
	w.state.mu.Unlock()
	if !w.entered {
		w.entered = true
		w.state.entered <- struct{}{}
		<-w.state.release
	}
	return len(data), nil
}

func (s *barrierTraceWriterState) bytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.data...)
}

func requireCompleteAgentV3TraceJSONL(t *testing.T, data []byte, wantCount int) {
	t.Helper()
	lines := splitNonEmptyJSONLLines(data)
	require.Len(t, lines, wantCount)
	seen := make(map[int]struct{}, wantCount)
	for _, line := range lines {
		var record struct {
			ID int `json:"id"`
		}
		require.NoError(t, json.Unmarshal(line, &record))
		_, duplicate := seen[record.ID]
		require.False(t, duplicate, "duplicate trace record id %d", record.ID)
		seen[record.ID] = struct{}{}
	}
	require.Len(t, seen, wantCount)
	for id := range wantCount {
		_, ok := seen[id]
		require.True(t, ok, "missing trace record id %d", id)
	}
}

func splitNonEmptyJSONLLines(data []byte) [][]byte {
	lines := make([][]byte, 0)
	start := 0
	for i, b := range data {
		if b != '\n' {
			continue
		}
		if i > start {
			lines = append(lines, data[start:i])
		}
		start = i + 1
	}
	if start < len(data) {
		lines = append(lines, data[start:])
	}
	return lines
}

func TestAppendAgentV3TraceJSONLForcedPayloadNewlineInterleave(t *testing.T) {
	release := make(chan struct{})
	state := &barrierTraceWriterState{
		entered: make(chan struct{}, 2),
		release: release,
	}
	errs := make(chan error, 2)
	for id := range 2 {
		go func() {
			errs <- writeAgentV3TraceRecord(
				&barrierTraceWriter{state: state},
				append([]byte(`{"id":`+string(rune('0'+id))+`}`), '\n'),
			)
		}()
	}
	for range 2 {
		select {
		case <-state.entered:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for both payload writes")
		}
	}
	close(release)
	for range 2 {
		require.NoError(t, <-errs)
	}

	requireCompleteAgentV3TraceJSONL(t, state.bytes(), 2)
}

func TestAppendAgentV3TraceJSONLConcurrentRecords(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "traces", "agentv3.jsonl")
	errs := make(chan error, 128)
	var writers sync.WaitGroup
	for id := range 128 {
		writers.Go(func() {
			errs <- appendAgentV3TraceJSONL(tracePath, []byte(`{"id":`+strconv.Itoa(id)+`}`))
		})
	}
	writers.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	data, err := os.ReadFile(tracePath)
	require.NoError(t, err)
	requireCompleteAgentV3TraceJSONL(t, data, 128)
}

func TestAppendAgentV3TraceJSONLTightensPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix owner modes are not represented on Windows")
	}
	traceDir := filepath.Join(t.TempDir(), "traces")
	tracePath := filepath.Join(traceDir, "agentv3.jsonl")
	require.NoError(t, os.MkdirAll(traceDir, 0o755))
	require.NoError(t, os.WriteFile(tracePath, []byte("old\n"), 0o644))
	require.NoError(t, os.Chmod(traceDir, 0o755))
	require.NoError(t, os.Chmod(tracePath, 0o644))

	require.NoError(t, appendAgentV3TraceJSONL(tracePath, []byte(`{"id":1}`)))
	assert.Equal(t, fs.FileMode(0o700), mustAgentV3TraceMode(t, traceDir).Perm())
	assert.Equal(t, fs.FileMode(0o600), mustAgentV3TraceMode(t, tracePath).Perm())
}

func mustAgentV3TraceMode(t *testing.T, path string) fs.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Mode()
}

type tracePreviewTestTool struct {
	result string
}

func (tracePreviewTestTool) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{}, nil
}

func (t tracePreviewTestTool) InvokableRun(context.Context, string, ...tool.Option) (string, error) {
	return t.result, nil
}

func TestAgentV3TracePersistsSensitiveToolPreviewPolicy(t *testing.T) {
	setupReplySessionRedis(t)
	tracePath := filepath.Join(t.TempDir(), "agentv3.jsonl")
	config.BotConfig.AgentV3 = &config.AgentV3Config{
		Observability: config.AgentV3ObservabilityConfig{
			Enable:         true,
			JSONLPath:      tracePath,
			CaptureContent: "preview",
			PreviewChars:   512,
		},
	}

	calls := []struct {
		name   string
		args   string
		result string
	}{
		{agentV3ToolLoadSkill, `{"name":"fixture-skill","token":"fixture-secret-token"}`, "fixture-skill-body fixture-secret-token"},
		{agentV3ToolSearXNGWebSearch, `{"query":"fixture-private-query","token":"fixture-secret-token"}`, "fixture-private-result https://search.fixture.invalid/private-result fixture-secret-token"},
		{agentV3ToolSearXNGSuggestions, `{"query":"fixture-private-query","token":"fixture-secret-token"}`, "fixture-private-query-suggestion fixture-secret-token"},
		{agentV3ToolSearXNGInstanceInfo, `{"include_engines":true,"token":"fixture-secret-token"}`, "fixture-instance-result https://search.fixture.invalid/instance fixture-secret-token"},
		{"delegate", `{"cron":"* * * * *","prompt":"fixture-cron-secret"}`, "fixture-cron-created-secret"},
		{"cron_tasks", `{"action":"get","task_id":"fixture-private-task"}`, "fixture-cron-result-secret"},
		{"fixture_generic_tool", `{"query":"fixture-generic-args"}`, "fixture-generic-result"},
	}
	trace := NewAgentV3Trace("trace-preview-test", -100, 42)
	agent := &CustomAgent{invokables: make(map[string]tool.InvokableTool, len(calls))}
	for _, call := range calls {
		agent.invokables[call.name] = tracePreviewTestTool{result: call.result}
	}
	scope := orm.AgentV3Scope{Bot: "test-bot", Platform: agentV3Platform, ChatID: -100}
	ctx := WithTurnContext(t.Context(), &TurnContext{V3: &AgentV3TurnState{Trace: trace}})

	for _, call := range calls {
		msg := agent.executeToolCall(ctx, schema.ToolCall{
			ID: "call-" + call.name,
			Function: schema.FunctionCall{
				Name:      call.name,
				Arguments: call.args,
			},
		})
		require.Equal(t, call.result, msg.Content)
	}
	trace.Finish(ctx, scope)

	data, err := os.ReadFile(tracePath)
	require.NoError(t, err)
	var persisted AgentV3Trace
	require.NoError(t, json.Unmarshal(data, &persisted))
	assert.Equal(t, len(calls), persisted.ToolCallCount)

	for _, marker := range []string{
		"fixture-skill-body",
		"fixture-private-query",
		"fixture-private-result",
		"fixture-secret-token",
		"https://search.fixture.invalid/",
		"fixture-cron-secret",
		"fixture-private-task",
		"fixture-cron-result-secret",
	} {
		assert.NotContains(t, string(data), marker)
	}

	for _, call := range calls[:6] {
		attrs := persistedAgentV3ToolSpanAttrs(t, persisted.Spans, call.name)
		assert.Equal(t, call.name, attrs["tool"])
		assert.NotEmpty(t, attrs["args_hash"])
		assert.Equal(t, float64(len(call.result)), attrs["result_chars"])
		assert.NotContains(t, attrs, "args_preview")
		assert.NotContains(t, attrs, "result_preview")
	}

	generic := calls[len(calls)-1]
	genericAttrs := persistedAgentV3ToolSpanAttrs(t, persisted.Spans, generic.name)
	assert.Equal(t, generic.args, genericAttrs["args_preview"])
	assert.Equal(t, generic.result, genericAttrs["result_preview"])
	assert.NotEmpty(t, genericAttrs["args_hash"])
	assert.Equal(t, float64(len(generic.result)), genericAttrs["result_chars"])

	summary, err := orm.AgentV3GetTraceSummary(t.Context(), scope)
	require.NoError(t, err)
	require.NotNil(t, summary)
	summaryPayload, err := json.Marshal(summary)
	require.NoError(t, err)
	for _, marker := range []string{
		"fixture-skill-body",
		"fixture-private-query",
		"fixture-private-result",
		"fixture-secret-token",
		"https://search.fixture.invalid/",
		"fixture-cron-secret",
		"fixture-private-task",
		"fixture-cron-result-secret",
	} {
		assert.NotContains(t, string(summaryPayload), marker)
	}
}

type traceErrorTestTool struct{}

var errBackgroundToolSecretUnderTest = errors.New("BACKGROUND_TOOL_ERROR_SECRET")

func (traceErrorTestTool) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "fixture_sensitive"}, nil
}
func (traceErrorTestTool) InvokableRun(context.Context, string, ...tool.Option) (string, error) {
	return "", &url.Error{
		Op:  "Get",
		URL: "https://api.telegram.invalid/botBACKGROUND_FAKE_TOKEN/getFile?prompt=BACKGROUND_PRIVATE_PROMPT",
		Err: errBackgroundToolSecretUnderTest,
	}
}

func TestBackgroundTraceNeverPersistsPayloadContent(t *testing.T) {
	for _, capture := range []string{"preview", "full"} {
		t.Run(capture, func(t *testing.T) {
			setupReplySessionRedis(t)
			tracePath := filepath.Join(t.TempDir(), "agentv3.jsonl")
			config.BotConfig.AgentV3 = &config.AgentV3Config{Observability: config.AgentV3ObservabilityConfig{Enable: true, JSONLPath: tracePath, CaptureContent: capture, PreviewChars: 512}}

			trace := NewAgentV3Trace("background-trace", -100, 0)
			trace.SetContentRedacted(true)
			model := &scriptedToolModel{turns: [][]*schema.Message{
				{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "sensitive", Function: schema.FunctionCall{Name: "fixture_sensitive", Arguments: `{"prompt":"BACKGROUND_ARGS_SECRET"}`}}}}},
				{{Role: schema.Assistant, Content: "BACKGROUND_MODEL_SECRET"}},
			}}
			wrappedTools := wrapToolsWithErrorHandler([]tool.BaseTool{traceErrorTestTool{}})
			agent, err := NewCustomAgent(t.Context(), &CustomAgentConfig{Name: "background", Model: model, Tools: wrappedTools, MaxSteps: 4})
			require.NoError(t, err)
			ctx := WithTurnContext(t.Context(), &TurnContext{Background: true, V3: &AgentV3TurnState{Trace: trace}})
			response, err := agent.Generate(ctx, []*schema.Message{schema.UserMessage("BACKGROUND_INPUT_SECRET")})
			require.NoError(t, err)
			require.Equal(t, "BACKGROUND_MODEL_SECRET", response.Content)
			modelInputs, err := json.Marshal(model.capturedInputs())
			require.NoError(t, err)
			for _, marker := range []string{"BACKGROUND_FAKE_TOKEN", "BACKGROUND_PRIVATE_PROMPT", "BACKGROUND_TOOL_ERROR_SECRET"} {
				require.NotContains(t, string(modelInputs), marker)
			}
			require.Contains(t, string(modelInputs), "background tool invocation failed")
			trace.Finish(ctx, orm.AgentV3Scope{Bot: "test-bot", Platform: agentV3Platform, ChatID: -100})

			data, err := os.ReadFile(tracePath)
			require.NoError(t, err)
			for _, marker := range []string{"BACKGROUND_INPUT_SECRET", "BACKGROUND_ARGS_SECRET", "BACKGROUND_FAKE_TOKEN", "BACKGROUND_PRIVATE_PROMPT", "BACKGROUND_TOOL_ERROR_SECRET", "BACKGROUND_MODEL_SECRET"} {
				require.NotContains(t, string(data), marker)
			}
			require.Contains(t, string(data), `"args_hash"`)
			require.Contains(t, string(data), `"result_chars"`)
		})
	}
}

func persistedAgentV3ToolSpanAttrs(t *testing.T, spans []AgentV3TraceSpan, toolName string) map[string]any {
	t.Helper()
	for _, span := range spans {
		if span.Name == "tool_call" && span.Attrs["tool"] == toolName {
			return span.Attrs
		}
	}
	t.Fatalf("missing persisted tool trace span for %q", toolName)
	return nil
}

func TestAgentV3TraceWriterLifecycleQueueAndRotation(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "traces", "agentv3.jsonl")
	w := newAgentV3TraceWriter(tracePath, 0, 0, 64)
	for id := range 32 {
		require.NoError(t, w.Enqueue([]byte(`{"id":`+strconv.Itoa(id)+`}`)))
	}
	require.NoError(t, w.Close(t.Context()))
	require.Zero(t, w.Dropped())
	data, err := os.ReadFile(tracePath)
	require.NoError(t, err)
	requireCompleteAgentV3TraceJSONL(t, data, 32)
	if runtime.GOOS != "windows" {
		assert.Equal(t, fs.FileMode(0o600), mustAgentV3TraceMode(t, tracePath).Perm())
		assert.Equal(t, fs.FileMode(0o700), mustAgentV3TraceMode(t, filepath.Dir(tracePath)).Perm())
	}
	require.ErrorIs(t, w.Enqueue([]byte(`{"id":99}`)), errAgentV3TraceWriterClosed)

	full := &agentV3TraceWriter{path: tracePath, queue: make(chan []byte, 2), done: make(chan struct{})}
	require.NoError(t, full.Enqueue([]byte(`{"id":1}`)))
	require.NoError(t, full.Enqueue([]byte(`{"id":2}`)))
	require.ErrorIs(t, full.Enqueue([]byte(`{"id":3}`)), errAgentV3TraceQueueFull)
	require.EqualValues(t, 1, full.Dropped())
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, full.Close(ctx), context.DeadlineExceeded)

	rotatePath := filepath.Join(t.TempDir(), "agentv3.jsonl")
	rw := newAgentV3TraceWriter(rotatePath, 1, 2, 1024)
	payload := []byte(`{"blob":"` + string(make([]byte, 300*1024)) + `"}`)
	for range 8 {
		require.NoError(t, rw.Enqueue(payload))
	}
	require.NoError(t, rw.Close(t.Context()))
	entries, err := os.ReadDir(filepath.Dir(rotatePath))
	require.NoError(t, err)
	require.Greater(t, len(entries), 1)
	require.LessOrEqual(t, len(entries), 3)
}

func TestEnqueueAgentV3TraceJSONLUsesWriterWhenPathMatches(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "agentv3.jsonl")
	withAgentV3Config(t, &config.AgentV3Config{Observability: config.AgentV3ObservabilityConfig{Enable: true, JSONLPath: tracePath, TraceQueue: 8}})
	t.Cleanup(func() { closeAgentV3TraceWriter(t.Context()) })

	initAgentV3TraceWriter()
	w := agentV3TraceWriterRef.Load()
	require.NotNil(t, w)
	require.Equal(t, tracePath, w.path)

	require.NoError(t, enqueueAgentV3TraceJSONL(t.Context(), tracePath, []byte(`{"id":0}`)))
	otherPath := filepath.Join(t.TempDir(), "other.jsonl")
	require.NoError(t, enqueueAgentV3TraceJSONL(t.Context(), otherPath, []byte(`{"id":0}`)))
	closeAgentV3TraceWriter(t.Context())
	require.Nil(t, agentV3TraceWriterRef.Load())

	data, err := os.ReadFile(tracePath)
	require.NoError(t, err)
	requireCompleteAgentV3TraceJSONL(t, data, 1)
	other, err := os.ReadFile(otherPath)
	require.NoError(t, err)
	requireCompleteAgentV3TraceJSONL(t, other, 1)
}

func TestAgentV3TracePreviewCompactionUsageAndDetachedContext(t *testing.T) {
	withAgentV3Config(t, &config.AgentV3Config{Observability: config.AgentV3ObservabilityConfig{CaptureContent: "preview", PreviewChars: 5}})
	preview, ok := agentV3TracePreview("hello world")
	require.True(t, ok)
	assert.Equal(t, "hello\n[truncated]", preview)

	spans := compactAgentV3TraceSpans([]AgentV3TraceSpan{
		{Name: "context_cache", DurationMS: 12, Attrs: map[string]any{"cache_hit": true, "long": strings.Repeat("x", 300)}},
		{Name: "tool_call", DurationMS: 7, Error: "failed", Attrs: map[string]any{"tool": "bash"}},
	})
	require.Len(t, spans, 2)
	assert.Contains(t, spans[0].Attrs["long"], "[truncated]")
	assert.Equal(t, "failed", spans[1].Error)

	trace := NewAgentV3Trace("run_test", -100, 1)
	trace.RecordUsage(&schema.Message{ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 10, PromptTokenDetails: schema.PromptTokenDetails{CachedTokens: 4}}}})
	trace.RecordUsage(&schema.Message{ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 7, PromptTokenDetails: schema.PromptTokenDetails{CachedTokens: 2}}}})
	assert.Equal(t, 17, trace.PromptTokens)
	assert.Equal(t, 6, trace.CachedTokens)

	type ctxKey struct{}
	parent, cancelParent := context.WithTimeout(context.WithValue(t.Context(), ctxKey{}, "trace-value"), time.Minute)
	cancelParent()
	saveCtx, cancelSave := agentV3TraceSaveContext(parent)
	t.Cleanup(cancelSave)
	require.NoError(t, saveCtx.Err())
	assert.Equal(t, "trace-value", saveCtx.Value(ctxKey{}))
	cancelSave()
	assert.ErrorIs(t, saveCtx.Err(), context.Canceled)
}

func TestCheckedAgentV3TraceRecordSizeRejectsOverflow(t *testing.T) {
	size, err := checkedAgentV3TraceRecordSize(math.MaxInt - 1)
	require.NoError(t, err)
	assert.Equal(t, math.MaxInt, size)

	size, err = checkedAgentV3TraceRecordSize(math.MaxInt)
	assert.Zero(t, size)
	assert.ErrorIs(t, err, errAgentV3TracePayloadTooLarge)
}
