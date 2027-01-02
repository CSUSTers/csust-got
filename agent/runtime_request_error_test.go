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
	"time"

	"csust-got/config"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelSeesWhyTheRuntimeRefusedARequest(t *testing.T) {
	const token = "runtime-secret-token"
	var status int
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	tc := &TurnContext{
		Config:        &config.AgentConfig{Name: "test"},
		RuntimeClient: &RemoteRuntimeClient{Endpoint: server.URL, AuthToken: token},
	}
	edit := &remoteEditTool{}
	loop := &CustomAgent{name: "test", invokables: map[string]tool.InvokableTool{agentV3ToolEdit: edit}}

	for name, test := range map[string]struct {
		status     int
		body, want string
	}{
		"wrong patch": {400, `{"error":"invalid unified diff: it has no hunk that starts with a line like ` + "`@@ -1,5 +1,5 @@`" + `","code":"invalid_patch","retryable":false}`,
			"HTTP 400, invalid_patch: invalid unified diff: it has no hunk that starts with a line like `@@ -1,5 +1,5 @@`"},
		"old Runtime without codes":      {404, `{"error":"file not found"}`, "HTTP 404: file not found"},
		"line breaks":                    {409, `{"error":"a\n\n  b","code":"patch_conflict"}`, "HTTP 409, patch_conflict: a b"},
		"long reason":                    {400, `{"error":"` + strings.Repeat("长", 600) + `"}`, "HTTP 400: " + truncateRunes(strings.Repeat("长", 600), 512)},
		"token and address":              {400, `{"error":"` + token + ` at ` + server.URL + `/v1/edit"}`, "HTTP 400: " + stageMediaRedactedPlaceholder + " at [redacted URL]"},
		"error of the server":            {500, `{"error":"/srv/host/path is broken","code":"internal"}`, "HTTP 500, internal"},
		"full disk":                      {507, `{"error":"no space in /srv","code":"disk_full"}`, "HTTP 507, disk_full"},
		"wrong token":                    {401, `{"error":"bad ` + token + `","code":"unauthorized"}`, "HTTP 401, unauthorized"},
		"code that is not a code":        {400, `{"error":"x","code":"A b"}`, "HTTP 400: x"},
		"answer of something in between": {502, `<html>` + token + `</html>`, "HTTP 502"},
	} {
		t.Run(name, func(t *testing.T) {
			status, body = test.status, test.body
			ctx := WithTurnContext(t.Context(), tc)
			result := loop.executeToolCall(ctx, schema.ToolCall{ID: "1", Function: schema.FunctionCall{Name: agentV3ToolEdit, Arguments: `{"path":"a.md","patch":"-a\n+b"}`}})
			require.Equal(t, "[Tool Error] "+test.want, result.Content)
			_, err := edit.InvokableRun(ctx, `{"path":"a.md","patch":"x"}`)
			require.ErrorIs(t, err, errRuntimeHTTPStatus)
			require.NotContains(t, err.Error(), token)
		})
	}
}

func TestModelSeesTheCodeOfARefusedCommandWithEnv(t *testing.T) {
	err := protectedRuntimeError(http.StatusTooManyRequests, []byte(`{"error":"secret value","code":"too_many_commands","retryable":true}`), nil)
	require.ErrorIs(t, err, errRuntimeEnvResponse)
	require.Equal(t, errRuntimeEnvResponse.Error()+": HTTP 429, code too_many_commands, retryable true", safeAgentError(fmt.Errorf("bash: %w", err)))

	proxyErr := protectedRuntimeError(http.StatusBadGateway, []byte(`<html>secret-token</html>`), nil)
	require.ErrorIs(t, proxyErr, errRuntimeEnvResponse)
	require.Equal(t, errRuntimeEnvResponse.Error()+": HTTP 502", safeAgentError(proxyErr))
	require.NotContains(t, safeAgentError(proxyErr), "secret-token")

	skillErr := protectedRuntimeError(http.StatusBadRequest, []byte(`{"code":"runtime_env_skill","error":"runtime_env_skill"}`), []string{"repo-inspect"})
	require.ErrorIs(t, skillErr, errRuntimeEnvResponse)
	require.Contains(t, safeAgentError(skillErr), "repo-inspect")
	require.Contains(t, safeAgentError(skillErr), "restart the bot")

	legacySkillErr := protectedRuntimeError(http.StatusBadRequest, []byte(`{"error":"runtime_env_skill"}`), []string{"demo"})
	require.ErrorIs(t, legacySkillErr, errRuntimeEnvResponse)
	require.Contains(t, safeAgentError(legacySkillErr), "demo")
}

func TestBackgroundTurnSurfacesRedactedRuntimeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"path_not_found","error":"read failed: path not found"}`))
	}))
	defer srv.Close()

	tc := &TurnContext{
		Background:    true,
		Config:        &config.AgentConfig{Name: "cron"},
		RuntimeClient: &RemoteRuntimeClient{Endpoint: srv.URL, HTTPClient: srv.Client()},
	}
	loop := &CustomAgent{
		name:       "cron",
		invokables: map[string]tool.InvokableTool{agentV3ToolRead: &remoteReadTool{}},
	}
	msg := loop.executeToolCall(WithTurnContext(t.Context(), tc), schema.ToolCall{
		ID:       "1",
		Function: schema.FunctionCall{Name: agentV3ToolRead, Arguments: `{"path":"/workspace/missing.txt"}`},
	})
	require.Equal(t, "[Tool Error] HTTP 400, path_not_found: read failed: path not found", msg.Content)
}

func TestRuntimeStatusCheckDistinguishesFetchFailureUnavailableProbeAndSandbox(t *testing.T) {
	t.Run("fetch broker down does not block env bash", func(t *testing.T) {
		var bashCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/status" {
				_, _ = w.Write([]byte(`{"ok":false,"bash_ready":true,"fetch_enabled":true,"fetch_ready":false,"runtime_env":true,"bash_env_version":1,"readiness_error":"fetch broker unavailable"}`))
				return
			}
			bashCalls.Add(1)
			_, _ = w.Write([]byte(`{"bash_env_version":1,"exit_code":0,"stdout":"ok"}`))
		}))
		defer srv.Close()
		client := &RemoteRuntimeClient{Endpoint: srv.URL, HTTPClient: srv.Client()}
		resp, err := client.Bash(t.Context(), runtimeBashRequest{BashEnvVersion: 1, Env: map[string]string{"KEY": "val"}, Command: "true"})
		require.NoError(t, err)
		assert.Equal(t, "ok", resp.Stdout)
		assert.Equal(t, int32(1), bashCalls.Load())
	})

	t.Run("bash disabled reports unavailable without leaking readiness_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"ok":false,"bash_ready":false,"runtime_env":true,"bash_env_version":1,"readiness_error":"/sys/fs/cgroup/secret-host-path"}`))
		}))
		defer srv.Close()
		client := &RemoteRuntimeClient{Endpoint: srv.URL, HTTPClient: srv.Client()}
		_, err := client.Bash(t.Context(), runtimeBashRequest{BashEnvVersion: 1, Env: map[string]string{"KEY": "val"}, Command: "true"})
		require.ErrorIs(t, err, errRuntimeBashUnavailable)
		require.False(t, errors.Is(err, errRuntimeEnvCapability))
		assert.Equal(t, errRuntimeBashUnavailable.Error(), safeAgentError(err))
		assert.NotContains(t, safeAgentError(err), "secret-host-path")
	})

	t.Run("supervisor dumpable refuses bash", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"ok":false,"bash_ready":true,"supervisor_dumpable":true,"runtime_env":true,"bash_env_version":1}`))
		}))
		defer srv.Close()
		client := &RemoteRuntimeClient{Endpoint: srv.URL, HTTPClient: srv.Client()}
		_, err := client.Bash(t.Context(), runtimeBashRequest{BashEnvVersion: 1, Env: map[string]string{"KEY": "val"}, Command: "true"})
		require.ErrorIs(t, err, errRuntimeSupervisorDumpable)
		assert.Equal(t, errRuntimeSupervisorDumpable.Error(), safeAgentError(err))
	})

	t.Run("status probe HTTP 403 reports status code", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"forbidden"}`))
		}))
		defer srv.Close()
		client := &RemoteRuntimeClient{Endpoint: srv.URL, HTTPClient: srv.Client()}
		_, err := client.Bash(t.Context(), runtimeBashRequest{BashEnvVersion: 1, Env: map[string]string{"KEY": "val"}, Command: "true"})
		require.ErrorIs(t, err, errRuntimeStatusProbe)
		require.False(t, errors.Is(err, errRuntimeEnvCapability))
		assert.Equal(t, errRuntimeStatusProbe.Error()+": HTTP 403", safeAgentError(err))
	})

	t.Run("required_bash_sandbox without env skips env version check and surfaces sandbox error", func(t *testing.T) {
		sandbox := "namespace"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/status" {
				_, _ = w.Write([]byte(`{"ok":true,"bash_ready":true,"runtime_env":false,"bash_env_version":0,"bash_sandbox":"` + sandbox + `"}`))
				return
			}
			_, _ = w.Write([]byte(`{"exit_code":0,"stdout":"ok"}`))
		}))
		defer srv.Close()
		client := NewRemoteRuntimeClient(&config.AgentV3RuntimeConfig{Endpoint: srv.URL, RequiredBashSandbox: "namespace"}, 0, 0)
		_, err := client.Bash(t.Context(), runtimeBashRequest{Command: "true"})
		require.NoError(t, err)

		sandbox = "proot"
		_, err = client.Bash(t.Context(), runtimeBashRequest{Command: "true"})
		require.ErrorIs(t, err, errRuntimeBashSandbox)
		assert.Equal(t, errRuntimeBashSandbox.Error()+` "namespace"`, safeAgentError(err))
	})
}

func TestRemoteBashToolTimeoutValidationAndCapping(t *testing.T) {
	var gotReq runtimeBashRequest
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
		_, _ = w.Write([]byte(`{"exit_code":0,"stdout":"ok"}`))
	}))
	defer srv.Close()

	tc := &TurnContext{
		RuntimeClient: &RemoteRuntimeClient{
			Endpoint:       srv.URL,
			HTTPClient:     srv.Client(),
			CommandTimeout: 60 * time.Second,
		},
	}
	loop := &CustomAgent{
		name:       "test",
		invokables: map[string]tool.InvokableTool{agentV3ToolBash: &remoteBashTool{}},
	}
	ctx := WithTurnContext(t.Context(), tc)

	out := loop.executeToolCall(ctx, schema.ToolCall{
		ID:       "1",
		Function: schema.FunctionCall{Name: agentV3ToolBash, Arguments: `{"command":"true","timeout":"1.5s"}`},
	})
	assert.Contains(t, out.Content, "exit_code: 0")
	assert.NotContains(t, out.Content, "timeout_capped_to:")
	assert.Equal(t, "1500ms", gotReq.Timeout)

	out = loop.executeToolCall(ctx, schema.ToolCall{
		ID:       "2",
		Function: schema.FunctionCall{Name: agentV3ToolBash, Arguments: `{"command":"true"}`},
	})
	assert.Contains(t, out.Content, "exit_code: 0")
	assert.Equal(t, "60000ms", gotReq.Timeout)

	out = loop.executeToolCall(ctx, schema.ToolCall{
		ID:       "3",
		Function: schema.FunctionCall{Name: agentV3ToolBash, Arguments: `{"command":"true","timeout":"300s"}`},
	})
	assert.Contains(t, out.Content, "timeout_capped_to: 60000ms")
	assert.Equal(t, "60000ms", gotReq.Timeout)

	beforeInvalid := calls.Load()
	out = loop.executeToolCall(ctx, schema.ToolCall{
		ID:       "4",
		Function: schema.FunctionCall{Name: agentV3ToolBash, Arguments: `{"command":"true","timeout":"90 seconds"}`},
	})
	assert.Contains(t, out.Content, "invalid timeout")
	assert.Contains(t, out.Content, "1.5s")
	assert.Equal(t, beforeInvalid, calls.Load())

	shortCtx, cancelShort := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancelShort()
	out = loop.executeToolCall(shortCtx, schema.ToolCall{
		ID:       "5",
		Function: schema.FunctionCall{Name: agentV3ToolBash, Arguments: `{"command":"true"}`},
	})
	assert.Contains(t, out.Content, "not enough remaining time")
	assert.Equal(t, beforeInvalid, calls.Load())

	boundedCtx, cancelBounded := context.WithTimeout(ctx, 5*time.Second)
	defer cancelBounded()
	out = loop.executeToolCall(boundedCtx, schema.ToolCall{
		ID:       "6",
		Function: schema.FunctionCall{Name: agentV3ToolBash, Arguments: `{"command":"true"}`},
	})
	assert.NotContains(t, out.Content, "timeout_capped_to:")
	parsedSent, err := time.ParseDuration(gotReq.Timeout)
	require.NoError(t, err)
	assert.Greater(t, parsedSent, 2*time.Second)
	assert.LessOrEqual(t, parsedSent, 4*time.Second)

	out = loop.executeToolCall(boundedCtx, schema.ToolCall{
		ID:       "7",
		Function: schema.FunctionCall{Name: agentV3ToolBash, Arguments: `{"command":"true","timeout":"30s"}`},
	})
	assert.Contains(t, out.Content, "timeout_capped_to:")
	parsedSent, err = time.ParseDuration(gotReq.Timeout)
	require.NoError(t, err)
	assert.Greater(t, parsedSent, 2*time.Second)
	assert.LessOrEqual(t, parsedSent, 4*time.Second)
}

func TestSkillDotenvErrorReportsReservedVariableNameWithoutValue(t *testing.T) {
	_, err := parseAgentV3SkillDotenv([]byte("LD_PRELOAD=secret-payload\n"))
	require.ErrorIs(t, err, errAgentV3SkillEnvInvalid)
	assert.Contains(t, err.Error(), "runtime_env_reserved: LD_PRELOAD")
	assert.NotContains(t, err.Error(), "secret-payload")
}
