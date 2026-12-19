package agentv3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"csust-got/config"

	einoopenai "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	goopenai "github.com/meguminnnnnnnnn/go-openai"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
)

var (
	errRetryStubUpstream500        = errors.New("upstream returned 500")
	errRetryStubConnectionReset    = errors.New("connection reset by peer")
	errRetryStubHTTP408            = errors.New("HTTP status 408: timeout")
	errRetryStubExpected200        = errors.New("expected status 200")
	errRetryStubUnrelatedStatusNum = errors.New("status check failed after 1234ms")
)

func assertJitteredSleeps(t *testing.T, initial time.Duration, sleeps []time.Duration, wantCount int) {
	t.Helper()
	require.Len(t, sleeps, wantCount)
	for i, got := range sleeps {
		base := min(initial<<min(i, 30), maxRetryBackoffDelay)
		lo := base - base/4
		hi := min(base+base/4, maxRetryBackoffDelay)
		assert.GreaterOrEqual(t, got, lo, "retry %d sleep below jitter lower bound", i)
		assert.LessOrEqual(t, got, hi, "retry %d sleep above jitter upper bound", i)
	}
}

func TestRetryingChatModelGenerateBackoffAndNonRetryable(t *testing.T) {
	errBadRequest := &einoopenai.APIError{HTTPStatusCode: http.StatusBadRequest}
	tests := []struct {
		name           string
		steps          []retryGenerateStep
		want           string
		wantErr        error
		wantCalls      int
		wantSleepCount int
	}{
		{
			name:           "429 retries once",
			steps:          []retryGenerateStep{{err: &einoopenai.APIError{HTTPStatusCode: http.StatusTooManyRequests}}, {msg: schema.AssistantMessage("ok", nil)}},
			want:           "ok",
			wantCalls:      2,
			wantSleepCount: 1,
		},
		{
			name: "5xx exponential backoff",
			steps: []retryGenerateStep{
				{err: &einoopenai.APIError{HTTPStatusCode: http.StatusInternalServerError}},
				{err: &einoopenai.APIError{HTTPStatusCode: http.StatusBadGateway}},
				{err: &einoopenai.APIError{HTTPStatusCode: http.StatusServiceUnavailable}},
				{msg: schema.AssistantMessage("recovered", nil)},
			},
			want:           "recovered",
			wantCalls:      4,
			wantSleepCount: 3,
		},
		{
			name:      "400 does not retry",
			steps:     []retryGenerateStep{{err: errBadRequest}},
			wantErr:   errBadRequest,
			wantCalls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &retryStubModel{generateSteps: tt.steps}
			var sleeps []time.Duration
			wrapped := &retryingChatModel{
				inner:        stub,
				retries:      3,
				initialDelay: 500 * time.Millisecond,
				sleep: func(_ context.Context, d time.Duration) error {
					sleeps = append(sleeps, d)
					return nil
				},
			}
			msg, err := wrapped.Generate(t.Context(), []*schema.Message{schema.UserMessage("hello")})
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				assert.Nil(t, msg)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.want, msg.Content)
			}
			assert.Equal(t, tt.wantCalls, stub.generateCalls)
			assertJitteredSleeps(t, 500*time.Millisecond, sleeps, tt.wantSleepCount)
		})
	}
}

func TestRetryingChatModelRetriesInitialStreamError(t *testing.T) {
	stub := &retryStubModel{
		streamSteps: []retryStreamStep{
			{err: errRetryStubUpstream500},
			{chunks: []*schema.Message{schema.AssistantMessage("stream ok", nil)}},
		},
	}
	var sleeps []time.Duration
	wrapped := &retryingChatModel{
		inner:        stub,
		retries:      3,
		initialDelay: 500 * time.Millisecond,
		sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	}

	stream, err := wrapped.Stream(t.Context(), nil)
	require.NoError(t, err)
	defer stream.Close()
	msg, recvErr := stream.Recv()

	require.NoError(t, recvErr)
	assert.Equal(t, "stream ok", msg.Content)
	assert.Equal(t, 2, stub.streamCalls)
	assertJitteredSleeps(t, 500*time.Millisecond, sleeps, 1)
}

func TestRetryingChatModelRetriesStreamRecvErrorAndClearsPartial(t *testing.T) {
	stub := &retryStubModel{
		streamSteps: []retryStreamStep{
			{
				chunks:  []*schema.Message{schema.AssistantMessage("partial", nil)},
				recvErr: errRetryStubUpstream500,
			},
			{chunks: []*schema.Message{schema.AssistantMessage("final", nil)}},
		},
	}
	var sleeps []time.Duration
	wrapped := &retryingChatModel{
		inner:        stub,
		retries:      3,
		initialDelay: 500 * time.Millisecond,
		sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	}

	stream, err := wrapped.Stream(t.Context(), nil)
	require.NoError(t, err)
	defer stream.Close()

	first, recvErr := stream.Recv()
	require.NoError(t, recvErr)
	assert.Equal(t, "partial", first.Content)

	clearMsg, recvErr := stream.Recv()
	require.NoError(t, recvErr)
	assert.True(t, isClearStreamOutputMessage(clearMsg))

	final, recvErr := stream.Recv()
	require.NoError(t, recvErr)
	assert.Equal(t, "final", final.Content)

	_, recvErr = stream.Recv()
	assert.ErrorIs(t, recvErr, io.EOF)
	assert.Equal(t, 2, stub.streamCalls)
	assertJitteredSleeps(t, 500*time.Millisecond, sleeps, 1)
}

func TestRetryingChatModelClearsPartialBeforeTerminalStreamError(t *testing.T) {
	stub := &retryStubModel{
		streamSteps: []retryStreamStep{
			{
				chunks:  []*schema.Message{schema.AssistantMessage("partial", nil)},
				recvErr: errRetryStubUpstream500,
			},
			{err: errRetryStubUpstream500},
		},
	}
	var sleeps []time.Duration
	wrapped := &retryingChatModel{
		inner:        stub,
		retries:      1,
		initialDelay: 500 * time.Millisecond,
		sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	}

	stream, err := wrapped.Stream(t.Context(), nil)
	require.NoError(t, err)
	defer stream.Close()

	first, recvErr := stream.Recv()
	require.NoError(t, recvErr)
	assert.Equal(t, "partial", first.Content)

	clearMsg, recvErr := stream.Recv()
	require.NoError(t, recvErr)
	assert.True(t, isClearStreamOutputMessage(clearMsg))

	_, recvErr = stream.Recv()
	assert.ErrorIs(t, recvErr, errRetryStubUpstream500)
	assert.Equal(t, 2, stub.streamCalls)
	assertJitteredSleeps(t, 500*time.Millisecond, sleeps, 1)
}

func TestRetryableModelErrorsIncludeTransientTransportErrors(t *testing.T) {
	assert.True(t, isRetryableModelError(context.DeadlineExceeded))
	assert.True(t, isRetryableModelError(io.ErrUnexpectedEOF))
	assert.True(t, isRetryableModelError(&temporaryNetError{}))
	assert.True(t, isRetryableModelError(errRetryStubConnectionReset))
	assert.True(t, isRetryableModelError(errRetryStubHTTP408))

	assert.False(t, isRetryableModelError(context.Canceled))
	assert.False(t, isRetryableModelError(&einoopenai.APIError{HTTPStatusCode: http.StatusUnauthorized}))
}

type retryGenerateStep struct {
	msg *schema.Message
	err error
}

type retryStreamStep struct {
	chunks  []*schema.Message
	err     error
	recvErr error
}

type temporaryNetError struct{}

func (e *temporaryNetError) Error() string   { return "temporary network error" }
func (e *temporaryNetError) Timeout() bool   { return true }
func (e *temporaryNetError) Temporary() bool { return false }

var _ net.Error = (*temporaryNetError)(nil)

type retryStubModel struct {
	mu            sync.Mutex
	generateSteps []retryGenerateStep
	streamSteps   []retryStreamStep
	generateCalls int
	streamCalls   int
}

func (m *retryStubModel) Generate(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.generateCalls++
	idx := m.generateCalls - 1
	if idx >= len(m.generateSteps) {
		return schema.AssistantMessage("", nil), nil
	}
	step := m.generateSteps[idx]
	return step.msg, step.err
}

func (m *retryStubModel) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.streamCalls++
	idx := m.streamCalls - 1
	if idx >= len(m.streamSteps) {
		return schema.StreamReaderFromArray([]*schema.Message{schema.AssistantMessage("", nil)}), nil
	}
	step := m.streamSteps[idx]
	if step.err != nil {
		return nil, step.err
	}
	if step.recvErr != nil {
		sr, sw := schema.Pipe[*schema.Message](len(step.chunks) + 1)
		go func() {
			defer sw.Close()
			for _, chunk := range step.chunks {
				sw.Send(chunk, nil)
			}
			sw.Send(nil, step.recvErr)
		}()
		return sr, nil
	}
	return schema.StreamReaderFromArray(step.chunks), nil
}

func (m *retryStubModel) WithTools([]*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

// stallingStreamModel stalls a configured number of attempts (at open or mid-stream) until the attempt context is cancelled.
type stallingStreamModel struct {
	mu          sync.Mutex
	stallOpens  int
	stallChunks int
	calls       int
	final       string
}

func (m *stallingStreamModel) Generate(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
	return schema.AssistantMessage(m.final, nil), nil
}

func (m *stallingStreamModel) Stream(ctx context.Context, _ []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	m.mu.Lock()
	m.calls++
	call := m.calls
	m.mu.Unlock()
	if call <= m.stallOpens {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if call <= m.stallOpens+m.stallChunks {
		sr, sw := schema.Pipe[*schema.Message](2)
		go func() {
			defer sw.Close()
			sw.Send(schema.AssistantMessage("partial ", nil), nil)
			<-ctx.Done()
			sw.Send(nil, ctx.Err())
		}()
		return sr, nil
	}
	return schema.StreamReaderFromArray([]*schema.Message{schema.AssistantMessage(m.final, nil)}), nil
}

func (m *stallingStreamModel) WithTools([]*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

func (m *stallingStreamModel) streamCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func TestRetryingChatModelIdleWatchdogRetriesStalledStream(t *testing.T) {
	tests := []struct {
		name        string
		stallOpens  int
		stallChunks int
		wantCalls   int
		wantClear   bool
	}{
		{"stalled mid stream", 0, 1, 2, true},
		{"stalled before first chunk", 1, 0, 2, false},
		{"stalled twice within budget", 1, 1, 3, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &stallingStreamModel{stallOpens: tt.stallOpens, stallChunks: tt.stallChunks, final: "recovered"}
			wrapped := &retryingChatModel{
				inner:        stub,
				retries:      3,
				initialDelay: time.Millisecond,
				idleTimeout:  40 * time.Millisecond,
				sleep:        func(context.Context, time.Duration) error { return nil },
			}
			stream, err := wrapped.Stream(t.Context(), []*schema.Message{schema.UserMessage("hello")})
			require.NoError(t, err)
			defer stream.Close()
			var visible string
			sawClear := false
			for {
				chunk, recvErr := stream.Recv()
				if errors.Is(recvErr, io.EOF) {
					break
				}
				require.NoError(t, recvErr)
				if isClearStreamOutputMessage(chunk) {
					sawClear = true
					visible = ""
					continue
				}
				visible += chunk.Content
			}
			assert.Equal(t, "recovered", visible)
			assert.Equal(t, tt.wantClear, sawClear)
			assert.Equal(t, tt.wantCalls, stub.streamCalls())
		})
	}
}

func TestRetryingChatModelIdleWatchdogIsDisabledByZero(t *testing.T) {
	stub := &stallingStreamModel{stallChunks: 1, final: "never"}
	wrapped := &retryingChatModel{inner: stub, retries: 3, initialDelay: time.Millisecond, sleep: func(context.Context, time.Duration) error { return nil }}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	stream, err := wrapped.Stream(ctx, nil)
	require.NoError(t, err)
	defer stream.Close()
	first, err := stream.Recv()
	require.NoError(t, err)
	assert.Equal(t, "partial ", first.Content)
	for err == nil {
		_, err = stream.Recv()
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, 1, stub.streamCalls())
}

func TestIdleWatchdogDecisionIsAtomicWithTouch(t *testing.T) {
	assert.True(t, isRetryableModelError(errModelStreamIdle))
	assert.True(t, isRetryableModelError(fmt.Errorf("wrapped: %w", errModelStreamIdle)))
	assert.False(t, isRetryableModelError(context.Canceled))

	for range 200 {
		ctx, cancel := context.WithCancel(t.Context())
		attempt := &streamAttempt{cancel: cancel}
		attempt.armWatchdog(time.Hour)
		attempt.mu.Lock()
		attempt.deadline = time.Now().Add(-time.Millisecond)
		attempt.mu.Unlock()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); attempt.onIdleTimer() }()
		go func() { defer wg.Done(); attempt.touch() }()
		wg.Wait()

		if attempt.idle.Load() {
			require.ErrorIs(t, ctx.Err(), context.Canceled)
		} else {
			require.NoError(t, ctx.Err())
		}
		attempt.close()
	}
}

func TestStreamAttemptClosePreventsIdleTimerRace(t *testing.T) {
	for range 200 {
		_, cancel := context.WithCancel(t.Context())
		attempt := &streamAttempt{cancel: cancel}
		attempt.armWatchdog(time.Hour)
		attempt.mu.Lock()
		attempt.deadline = time.Now().Add(-time.Millisecond)
		attempt.mu.Unlock()

		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); attempt.close() }()
		go func() { defer wg.Done(); attempt.onIdleTimer() }()
		go func() { defer wg.Done(); attempt.touch() }()
		wg.Wait()
		attempt.close()
	}
}

func TestRetryBackoffDelayCapsAt30sWithJitter(t *testing.T) {
	for _, retryIdx := range []int{0, 1, 6, 20, 40} {
		for range 32 {
			d := retryBackoffDelay(500*time.Millisecond, retryIdx)
			assert.LessOrEqual(t, d, maxRetryBackoffDelay)
			assert.Positive(t, d)
		}
	}
	assert.LessOrEqual(t, retryBackoffDelay(60*time.Second, 0), maxRetryBackoffDelay)
}

func TestRetryingChatModelReleasesSlotDuringRetrySleep(t *testing.T) {
	withConcurrencyConfig(t, config.AgentV3ConcurrencyConfig{MaxModelCalls: 1})
	stub := &retryStubModel{
		generateSteps: []retryGenerateStep{
			{err: &goopenai.APIError{HTTPStatusCode: http.StatusTooManyRequests}},
			{msg: schema.AssistantMessage("ok", nil)},
		},
	}
	var inFlightDuringSleep int64 = -1
	wrapped := &retryingChatModel{
		inner:        stub,
		retries:      2,
		initialDelay: time.Millisecond,
		sleep: func(_ context.Context, _ time.Duration) error {
			_, inFlightDuringSleep = AgentConcurrencySnapshot()
			return nil
		},
	}
	msg, err := wrapped.Generate(t.Context(), []*schema.Message{schema.UserMessage("hi")})
	require.NoError(t, err)
	assert.Equal(t, "ok", msg.Content)
	assert.Zero(t, inFlightDuringSleep, "model call slot must not be held during retry backoff sleep")
}

func TestSafeAgentErrorAndHTTPStatusClassification(t *testing.T) {
	statusErr := telegramPhotoStatusError{code: http.StatusServiceUnavailable}
	code, ok := modelErrorHTTPStatus(statusErr)
	assert.True(t, ok)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, "HTTP 503", safeAgentError(statusErr))

	wrappedPhotoErr := safeTelegramPhotoError(statusErr, &tb.Bot{Token: "secret-tok", URL: "https://api.example"})
	code, ok = modelErrorHTTPStatus(wrappedPhotoErr)
	assert.True(t, ok)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, "HTTP 503", safeAgentError(wrappedPhotoErr))

	_, ok = modelErrorHTTPStatus(errRetryStubExpected200)
	assert.False(t, ok)
	_, ok = modelErrorHTTPStatus(errRetryStubUnrelatedStatusNum)
	assert.False(t, ok)

	assert.Equal(t, errStageMediaNotInChat.Error(), safeAgentError(fmt.Errorf("stage_telegram_media: %w", errStageMediaNotInChat)))
	assert.Equal(t, errSendFileExtNotAllowed.Error(), safeAgentError(fmt.Errorf("send_telegram_file: %w", errSendFileExtNotAllowed)))
	assert.Equal(t, errRuntimeReadBytesUpgradeRequired.Error(), safeAgentError(fmt.Errorf("send_telegram_file: %w (file_size=3000000)", errRuntimeReadBytesUpgradeRequired)))
	rtErr := safeRuntimeMessage("disk full for token-xyz", errStageMediaRuntimeFailed, &RemoteRuntimeClient{AuthToken: "token-xyz"})
	assert.Contains(t, safeAgentError(rtErr), "disk full")
	assert.NotContains(t, safeAgentError(rtErr), "token-xyz")
}
