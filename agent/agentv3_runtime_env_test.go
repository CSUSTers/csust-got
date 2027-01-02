package agentv3

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"csust-got/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentV3BashEnvLayersAreTurnLocalAndOrdered(t *testing.T) {
	local := mustAgentV3SkillCatalog(t, agentV3SkillSourceBotLocal, agentV3SkillDescriptor{
		Name: "alpha", Description: "Alpha skill.", Content: alphaSkillContent,
		VirtualPath: "/skills/alpha/SKILL.md", environment: map[string]string{"KEY": "local"},
	})
	global := mustAgentV3SkillCatalog(t, agentV3SkillSourceRuntimeGlobal, agentV3SkillDescriptor{
		Name: "beta", Description: "Beta skill.", Content: "# Beta\nBeta skill.\n", VirtualPath: "/skills/beta/SKILL.md",
	})
	catalog, _, err := mergeAgentV3SkillSnapshots(
		mustSnapshot(t, local.ByName["alpha"]), mustSnapshot(t, global.ByName["beta"]),
	)
	require.NoError(t, err)
	var requests []map[string]json.RawMessage
	statusCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/status" {
			statusCalls++
			_, _ = w.Write([]byte(`{"ok":true,"bash_ready":true,"runtime_env":true,"bash_env_version":1}`))
			return
		}
		var raw map[string]json.RawMessage
		require.NoError(t, json.NewDecoder(r.Body).Decode(&raw))
		requests = append(requests, raw)
		_, _ = w.Write([]byte(`{"bash_env_version":1,"exit_code":0,"stdout":"ok"}`))
	}))
	defer srv.Close()
	client := &RemoteRuntimeClient{Endpoint: srv.URL, HTTPClient: srv.Client()}
	newTurn := func() *TurnContext {
		return &TurnContext{RuntimeClient: client, V3: &AgentV3TurnState{
			SkillCatalog: catalog, runtimeEnv: map[string]string{"KEY": "base", "LITERAL": "$TOKEN"},
		}}
	}
	first, second := newTurn(), newTurn()
	firstCtx := WithTurnContext(t.Context(), first)
	secondCtx := WithTurnContext(t.Context(), second)
	for _, name := range []string{"beta", "alpha", "beta"} {
		out, err := (&loadSkillTool{}).InvokableRun(firstCtx, `{"name":"`+name+`"}`)
		require.NoError(t, err)
		assert.NotContains(t, out, "$TOKEN")
	}
	_, err = (&remoteBashTool{}).InvokableRun(firstCtx, `{"command":"true"}`)
	require.NoError(t, err)
	_, err = (&remoteBashTool{}).InvokableRun(secondCtx, `{"command":"true"}`)
	require.NoError(t, err)
	require.Equal(t, 1, statusCalls, "verified /v1/status capability is cached on the client")
	require.Len(t, requests, 2)
	assert.JSONEq(t, `[{"source":"runtime-global","name":"beta","skill_sha256":"`+global.ByName["beta"].SHA256+`"},{"source":"bot-local","name":"alpha","env":{"KEY":"local"}}]`, string(requests[0]["skill_env"]))
	assert.JSONEq(t, `{"KEY":"base","LITERAL":"$TOKEN"}`, string(requests[0]["env"]))
	assert.Equal(t, "1", string(requests[0]["bash_env_version"]))
	assert.NotContains(t, requests[1], "skill_env")
	assert.NotContains(t, string(requests[0]["skill_env"]), "virtual_path")
}

func TestRemoteRuntimeStatusParsesAllFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/status", r.URL.Path)
		_, _ = w.Write([]byte(`{"runtime_env":true,"bash_env_version":1,"ok":true,"version":"v1","workspace_root":"/workspace","skills_root":"/skills","bash_sandbox":"proot","bash_ready":true,"fetch_enabled":true,"fetch_ready":false,"supervisor_dumpable":false,"policy_version":"policy-v1","readiness_error":"fetch broker unavailable",
			"bash_sandbox_configured":"auto","bash_sandbox_landlock_policy":"auto","bash_sandbox_fallback_reason":"namespace denied",
			"bash_sandbox_landlock_abi":6,"bash_sandbox_landlock_error":"not supported","bash_sandbox_ptrace_blocked":true}`))
	}))
	defer srv.Close()

	status, err := (&RemoteRuntimeClient{Endpoint: srv.URL, HTTPClient: srv.Client()}).Status(t.Context())
	require.NoError(t, err)
	assert.True(t, status.RuntimeEnv)
	assert.Equal(t, 1, status.BashEnvVersion)
	assert.True(t, status.OK)
	assert.Equal(t, "v1", status.Version)
	assert.Equal(t, "/workspace", status.WorkspaceRoot)
	assert.Equal(t, "/skills", status.SkillsRoot)
	assert.Equal(t, "proot", status.BashSandbox)
	assert.Equal(t, "auto", status.BashSandboxConfigured)
	assert.Equal(t, "auto", status.BashSandboxLandlockPolicy)
	assert.Equal(t, "namespace denied", status.BashSandboxFallbackReason)
	assert.Equal(t, uint32(6), status.BashSandboxLandlockABI)
	assert.Equal(t, "not supported", status.BashSandboxLandlockError)
	assert.True(t, status.BashSandboxPtraceBlocked)
	assert.True(t, status.BashReady)
	assert.True(t, status.FetchEnabled)
	assert.False(t, status.FetchReady)
	assert.False(t, status.SupervisorDumpable)
	assert.Equal(t, "policy-v1", status.PolicyVersion)
	assert.Equal(t, "fetch broker unavailable", status.ReadinessError)
}

func TestRemoteRuntimeRequiredBashSandbox(t *testing.T) {
	var bashCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/status" {
			sandbox := "namespace"
			if bashCalls.Load() != 0 {
				sandbox = "proot"
			}
			_, _ = w.Write([]byte(`{"ok":true,"bash_ready":true,"runtime_env":true,"bash_env_version":1,"bash_sandbox":"` + sandbox + `","bash_sandbox_fallback_reason":"private-detail"}`))
			return
		}
		bashCalls.Add(1)
		_, _ = w.Write([]byte(`{"exit_code":0,"bash_env_version":1}`))
	}))
	defer srv.Close()
	client := NewRemoteRuntimeClient(&config.AgentV3RuntimeConfig{Endpoint: srv.URL, RequiredBashSandbox: "namespace"}, 0, 0)
	_, err := client.Bash(t.Context(), runtimeBashRequest{Command: "true", BashEnvVersion: 1})
	require.NoError(t, err)
	for _, version := range []int{0, 1} {
		_, err = client.Bash(t.Context(), runtimeBashRequest{Command: "true", BashEnvVersion: version})
		require.ErrorContains(t, err, "namespace")
		assert.NotContains(t, err.Error(), "private-detail")
	}
	assert.Equal(t, int32(1), bashCalls.Load())
}

func mustSnapshot(t *testing.T, d agentV3SkillDescriptor) agentV3SkillSnapshot {
	t.Helper()
	snapshot, err := newAgentV3SkillSnapshot(d.Source, []agentV3SkillDescriptor{d})
	require.NoError(t, err)
	return snapshot
}

func TestAgentV3BashEnvCapabilityAndErrorRedaction(t *testing.T) {
	const secret = "synthetic-secret-value"
	for _, tc := range []struct {
		name       string
		status     string
		bashStatus int
		bashBody   string
		wantBash   bool
		wantError  string
	}{
		{"old status", `{"ok":true}`, 200, `{"stdout":"ignored"}`, false, "does not support"},
		{"wrong status version", `{"ok":true,"bash_ready":true,"runtime_env":true,"bash_env_version":2}`, 200, `{"stdout":"ignored"}`, false, "does not support"},
		{"missing response version", `{"ok":true,"bash_ready":true,"runtime_env":true,"bash_env_version":1}`, 200, `{"stdout":"ok"}`, true, "does not support"},
		{"bad status body", `{"ok":true,"bash_ready":true,"runtime_env":true,"bash_env_version":1}`, 400, secret, true, "HTTP 400"},
		{"error code", `{"ok":true,"bash_ready":true,"runtime_env":true,"bash_env_version":1}`, 429, `{"code":"too_many_commands","retryable":true,"error":"` + secret + `"}`, true, "HTTP 429, code too_many_commands, retryable true"},
		{"invalid error code", `{"ok":true,"bash_ready":true,"runtime_env":true,"bash_env_version":1}`, 400, `{"code":"Not a code: ` + secret + `"}`, true, "HTTP 400"},
		{"runtime error", `{"ok":true,"bash_ready":true,"runtime_env":true,"bash_env_version":1}`, 200, `{"bash_env_version":1,"error":"` + secret + `"}`, true, "request failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bashCalls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/status" {
					_, _ = w.Write([]byte(tc.status))
					return
				}
				bashCalls++
				w.WriteHeader(tc.bashStatus)
				_, _ = w.Write([]byte(tc.bashBody))
			}))
			defer srv.Close()
			client := &RemoteRuntimeClient{Endpoint: srv.URL, HTTPClient: srv.Client()}
			_, err := client.Bash(t.Context(), runtimeBashRequest{BashEnvVersion: 1, Env: map[string]string{"SECRET": secret}, Command: "true"})
			require.ErrorContains(t, err, tc.wantError)
			assert.NotContains(t, err.Error(), secret)
			assert.Equal(t, tc.wantBash, bashCalls > 0)
		})
	}
}

func TestAgentV3BashEnvRejectsCombinedOverBudgetBeforeHTTP(t *testing.T) {
	client := &RemoteRuntimeClient{Endpoint: "http://runtime.invalid", HTTPClient: &http.Client{Transport: testRoundTripper(func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid env contacted runtime")
		return nil, nil
	})}}
	first := make(map[string]string)
	for i := range 64 {
		first["ITEM_"+strconv.Itoa(i)] = "x"
	}
	_, err := client.Bash(t.Context(), runtimeBashRequest{
		BashEnvVersion: 1, Env: map[string]string{"ITEM_0": "override"},
		SkillEnv: []runtimeSkillEnvLayer{{Source: agentV3SkillSourceBotLocal, Name: "alpha", Env: first}},
	})
	require.ErrorIs(t, err, errRuntimeEnvResponse)
}

func TestAgentV3BashEnvRejectsOversizedResponseWithValidPrefix(t *testing.T) {
	const secret = "synthetic-secret-tail"
	prefix := `{"bash_env_version":1,"stdout":"` + strings.Repeat("x", 2*1024*1024-len(`{"bash_env_version":1,"stdout":"`)-len(`"}`)) + `"}`
	require.Len(t, prefix, 2*1024*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/status" {
			_, _ = w.Write([]byte(`{"ok":true,"bash_ready":true,"runtime_env":true,"bash_env_version":1}`))
			return
		}
		_, _ = w.Write([]byte(prefix + secret))
	}))
	defer srv.Close()
	client := &RemoteRuntimeClient{Endpoint: srv.URL, HTTPClient: srv.Client()}
	_, err := client.Bash(t.Context(), runtimeBashRequest{BashEnvVersion: 1, Env: map[string]string{"SECRET": "value"}, Command: "true"})
	require.ErrorIs(t, err, errRuntimeEnvResponse)
	assert.NotContains(t, err.Error(), secret)
}

func TestAgentV3BashEnvDoesNotFollowRedirects(t *testing.T) {
	for _, redirected := range []string{"status", "bash"} {
		t.Run(redirected, func(t *testing.T) {
			targetCalls := 0
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetCalls++ }))
			defer target.Close()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.TrimPrefix(r.URL.Path, "/v1/") == redirected {
					http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
					return
				}
				_, _ = w.Write([]byte(`{"ok":true,"bash_ready":true,"runtime_env":true,"bash_env_version":1}`))
			}))
			defer srv.Close()
			client := &RemoteRuntimeClient{Endpoint: srv.URL, HTTPClient: srv.Client(), AuthToken: "token"}
			_, err := client.Bash(t.Context(), runtimeBashRequest{BashEnvVersion: 1, Env: map[string]string{"SECRET": "value"}, Command: "true"})
			require.Error(t, err)
			assert.Zero(t, targetCalls)
		})
	}
}

func TestAgentV3BotLocalSkillWithoutEnvKeepsLegacyRuntimeBash(t *testing.T) {
	for name, env := range map[string]map[string]string{"missing": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			catalog := mustAgentV3SkillCatalog(t, agentV3SkillSourceBotLocal, agentV3SkillDescriptor{
				Name: "alpha", Description: "Alpha skill.", Content: alphaSkillContent,
				VirtualPath: "/skills/alpha/SKILL.md", environment: env,
			})
			statusCalls := 0
			var request map[string]json.RawMessage
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/status" {
					statusCalls++
					_, _ = w.Write([]byte(`{"ok":true}`))
					return
				}
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				_, _ = w.Write([]byte(`{"exit_code":0,"stdout":"ok"}`))
			}))
			defer srv.Close()
			tc := &TurnContext{
				RuntimeClient: &RemoteRuntimeClient{Endpoint: srv.URL, HTTPClient: srv.Client()},
				V3:            &AgentV3TurnState{SkillCatalog: catalog},
			}
			ctx := WithTurnContext(t.Context(), tc)
			_, err := (&loadSkillTool{}).InvokableRun(ctx, `{"name":"alpha"}`)
			require.NoError(t, err)
			require.True(t, tc.skills.loaded("alpha"))
			_, layers := tc.runtimeEnvironment()
			assert.Empty(t, layers)
			out, err := (&remoteBashTool{}).InvokableRun(ctx, `{"command":"true"}`)
			require.NoError(t, err)
			assert.Contains(t, out, "stdout:\nok")
			assert.Zero(t, statusCalls)
			require.NotNil(t, request)
			for _, field := range []string{"bash_env_version", "env", "skill_env"} {
				assert.NotContains(t, request, field)
			}
		})
	}
}

func TestAgentV3SkillEnvironmentUsesOnlyCatalogWinner(t *testing.T) {
	local := mustSnapshot(t, agentV3SkillDescriptor{
		Name: "same", Source: agentV3SkillSourceBotLocal, Description: "Local skill.",
		Content: "# Local\nLocal skill.\n", VirtualPath: "/skills/same/SKILL.md",
		environment: map[string]string{"PRIVATE": "synthetic-hidden-value"},
	})
	builtin := mustSnapshot(t, agentV3SkillDescriptor{
		Name: "same", Source: agentV3SkillSourceBuiltin, Description: "Built-in skill.",
		Content: "# Built-in\nBuilt-in skill.\n",
	})
	catalog, _, err := mergeAgentV3SkillSnapshots(local, builtin)
	require.NoError(t, err)
	tc := &TurnContext{V3: &AgentV3TurnState{SkillCatalog: catalog}}
	ctx := WithTurnContext(t.Context(), tc)
	_, layers := tc.runtimeEnvironment()
	assert.Empty(t, layers)
	missing, err := (&loadSkillTool{}).InvokableRun(ctx, `{"name":"missing"}`)
	require.NoError(t, err)
	assert.Contains(t, missing, "Skill Error")
	out, err := (&loadSkillTool{}).InvokableRun(ctx, `{"name":"same"}`)
	require.NoError(t, err)
	assert.Contains(t, out, `source="builtin"`)
	assert.NotContains(t, out, "synthetic-hidden-value")
	_, layers = tc.runtimeEnvironment()
	assert.Empty(t, layers)
}

func TestAgentV3BashEnvCapabilityCacheInvalidatesOnErrorAndEndpointChange(t *testing.T) {
	var statusCalls, bashCalls, srv2StatusCalls atomic.Int32
	var downgrade atomic.Bool
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/status" {
			statusCalls.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"bash_ready":true,"runtime_env":true,"bash_env_version":1}`))
			return
		}
		bashCalls.Add(1)
		if downgrade.Load() {
			_, _ = w.Write([]byte(`{"bash_env_version":0,"exit_code":0,"stdout":"legacy"}`))
			return
		}
		_, _ = w.Write([]byte(`{"bash_env_version":1,"exit_code":0,"stdout":"ok"}`))
	}))
	defer srv1.Close()

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/status" {
			srv2StatusCalls.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"bash_ready":true,"runtime_env":true,"bash_env_version":1}`))
			return
		}
		_, _ = w.Write([]byte(`{"bash_env_version":1,"exit_code":0,"stdout":"ok2"}`))
	}))
	defer srv2.Close()

	req := runtimeBashRequest{BashEnvVersion: 1, Env: map[string]string{"KEY": "val"}, Command: "true"}
	client := &RemoteRuntimeClient{Endpoint: srv1.URL, HTTPClient: srv1.Client()}
	_, err := client.Bash(t.Context(), req)
	require.NoError(t, err)
	_, err = client.Bash(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, int32(1), statusCalls.Load(), "same endpoint reuses verified capability")

	downgrade.Store(true)
	_, err = client.Bash(t.Context(), req)
	require.ErrorIs(t, err, errRuntimeEnvCapability)
	downgrade.Store(false)
	_, err = client.Bash(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, int32(2), statusCalls.Load(), "capability mismatch invalidates cached status")
	assert.Equal(t, int32(4), bashCalls.Load())

	client.Endpoint = srv2.URL
	_, err = client.Bash(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, int32(1), srv2StatusCalls.Load(), "mutating endpoint must re-verify capability")
}
