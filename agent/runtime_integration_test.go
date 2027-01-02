//go:build runtime_integration

package agentv3

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"csust-got/config"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newIntegrationRuntimeClient(t *testing.T, tokenOverride, requiredSandbox string) *RemoteRuntimeClient {
	t.Helper()
	endpoint := strings.TrimSpace(os.Getenv("AGENT_RUNTIME_INTEGRATION_ENDPOINT"))
	require.NotEmpty(t, endpoint, "AGENT_RUNTIME_INTEGRATION_ENDPOINT must be set")
	token := strings.TrimSpace(os.Getenv("AGENT_RUNTIME_INTEGRATION_TOKEN"))
	require.NotEmpty(t, token, "AGENT_RUNTIME_INTEGRATION_TOKEN must be set")
	if tokenOverride != "" {
		token = tokenOverride
	}
	const tokenEnv = "AGENT_RUNTIME_INTEGRATION_CLIENT_TOKEN"
	t.Setenv(tokenEnv, token)
	return NewRemoteRuntimeClient(&config.AgentV3RuntimeConfig{
		Endpoint:            endpoint,
		AuthTokenEnv:        tokenEnv,
		RequiredBashSandbox: requiredSandbox,
	}, 15*time.Second, 30*time.Second)
}

func newIntegrationTurn(t *testing.T, client *RemoteRuntimeClient, catalog agentV3SkillCatalog, runtimeEnv map[string]string) (*TurnContext, *CustomAgent) {
	t.Helper()
	namespace := "integration-" + strings.ToLower(rand.Text())
	tc := &TurnContext{
		Config:        &config.AgentConfig{Name: "integration"},
		Namespace:     namespace,
		RunID:         "run-" + strings.ToLower(rand.Text()),
		RuntimeClient: client,
		V3: &AgentV3TurnState{
			SkillCatalog: catalog,
			runtimeEnv:   runtimeEnv,
		},
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 15*time.Second)
		defer cancel()
		_, _ = client.Reset(ctx, runtimeResetRequest{
			runtimeCommonRequest: runtimeCommonRequest{Namespace: namespace, RunID: "cleanup"},
		})
	})
	loop := &CustomAgent{
		name: "integration",
		invokables: map[string]tool.InvokableTool{
			agentV3ToolRead:      &remoteReadTool{},
			agentV3ToolGrep:      &remoteGrepTool{},
			agentV3ToolWrite:     &remoteWriteTool{},
			agentV3ToolEdit:      &remoteEditTool{},
			agentV3ToolBash:      &remoteBashTool{bot: len(catalog.botCommands()) > 0},
			agentV3ToolLoadSkill: &loadSkillTool{},
		},
	}
	return tc, loop
}

func callIntegrationTool(t *testing.T, ctx context.Context, loop *CustomAgent, name string, args map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	msg := loop.executeToolCall(ctx, schema.ToolCall{
		ID:       "call-" + name,
		Function: schema.FunctionCall{Name: name, Arguments: string(raw)},
	})
	return msg.Content
}

func TestRuntimeIntegrationStatusAndSkillsSnapshot(t *testing.T) {
	client := newIntegrationRuntimeClient(t, "", "")
	status, err := client.Status(t.Context())
	require.NoError(t, err)
	assert.True(t, status.OK)
	assert.True(t, status.RuntimeEnv)
	assert.Equal(t, agentV3BashEnvVersion, status.BashEnvVersion)
	assert.Equal(t, "/runtime/workspaces", status.WorkspaceRoot)
	assert.Equal(t, "/runtime/skills", status.SkillsRoot)
	if wantSandbox := strings.TrimSpace(os.Getenv("AGENT_RUNTIME_INTEGRATION_EXPECT_SANDBOX")); wantSandbox != "" {
		assert.True(t, status.BashReady, "readiness_error=%q", status.ReadinessError)
		assert.Equal(t, wantSandbox, status.BashSandbox)
		if wantSandbox == "namespace" {
			assert.True(t, status.BashSandboxPtraceBlocked)
		}
	}

	snapshot, err := client.SkillsSnapshot(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, snapshot.SchemaVersion)

	catalog, _, err := mergeAgentV3SkillSnapshots(emptyAgentV3SkillSnapshot(agentV3SkillSourceBotLocal), snapshot)
	require.NoError(t, err)
	assert.Contains(t, catalog.ByName, "repo-inspect")
	assert.Contains(t, catalog.ByName, "web-research")
}

func TestRuntimeIntegrationFileToolsAndBinaryStreams(t *testing.T) {
	client := newIntegrationRuntimeClient(t, "", "")
	tc, loop := newIntegrationTurn(t, client, agentV3SkillCatalog{}, nil)
	ctx := WithTurnContext(t.Context(), tc)

	writeOut := callIntegrationTool(t, ctx, loop, agentV3ToolWrite, map[string]any{
		"path":    "/workspace/notes.txt",
		"content": "alpha\nbeta\n",
	})
	assert.Equal(t, "write ok: 11 bytes", writeOut)

	readOut := callIntegrationTool(t, ctx, loop, agentV3ToolRead, map[string]any{
		"path": "/workspace/notes.txt",
	})
	assert.Equal(t, "alpha\nbeta\n", readOut)

	editOut := callIntegrationTool(t, ctx, loop, agentV3ToolEdit, map[string]any{
		"path":  "/workspace/notes.txt",
		"patch": "@@ -1,2 +1,2 @@\n alpha\n-beta\n+gamma\n",
	})
	assert.Equal(t, "edit ok", editOut)

	grepOut := callIntegrationTool(t, ctx, loop, agentV3ToolGrep, map[string]any{
		"pattern": "gamma",
	})
	assert.Contains(t, grepOut, "gamma")

	payload := []byte{0x00, 0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0xfe, 0xff}
	wantHash := sha256.Sum256(payload)
	uploaded, err := client.WriteFileStream(ctx, runtimeWriteBytesRequest{
		runtimeCommonRequest: runtimeCommon(tc, ""),
		Path:                 "/workspace/blob.bin",
		MaxBytes:             int64(len(payload)),
	}, bytes.NewReader(payload))
	require.NoError(t, err)
	assert.True(t, uploaded.OK)
	assert.Equal(t, int64(len(payload)), uploaded.BytesWritten)
	assert.Equal(t, hex.EncodeToString(wantHash[:]), uploaded.SHA256)

	stream, err := client.ReadFileStream(ctx, runtimeReadBytesRequest{
		runtimeCommonRequest: runtimeCommon(tc, ""),
		Path:                 "/workspace/blob.bin",
		MaxBytes:             int64(len(payload)),
	})
	require.NoError(t, err)
	downloaded, err := io.ReadAll(stream.Body)
	require.NoError(t, stream.Body.Close())
	require.NoError(t, err)
	assert.Equal(t, payload, downloaded)
	assert.Equal(t, int64(len(payload)), stream.ContentLength)

	_, err = client.ReadFileStream(ctx, runtimeReadBytesRequest{
		runtimeCommonRequest: runtimeCommon(tc, ""),
		Path:                 "/workspace/blob.bin",
		MaxBytes:             4,
	})
	require.ErrorIs(t, err, errRuntimeReadBytesTooLarge)

	resetResp, err := client.Reset(ctx, runtimeResetRequest{runtimeCommonRequest: runtimeCommon(tc, "")})
	require.NoError(t, err)
	assert.True(t, resetResp.OK)
	assert.True(t, resetResp.Removed)

	afterReset := callIntegrationTool(t, ctx, loop, agentV3ToolRead, map[string]any{
		"path": "/workspace/notes.txt",
	})
	assert.True(t, strings.HasPrefix(afterReset, "[Tool Error] HTTP 400, path_not_found:"), "got %q", afterReset)
}

func TestRuntimeIntegrationRefusalErrorsAndRedaction(t *testing.T) {
	client := newIntegrationRuntimeClient(t, "", "")
	tc, loop := newIntegrationTurn(t, client, agentV3SkillCatalog{}, nil)
	ctx := WithTurnContext(t.Context(), tc)

	writeOut := callIntegrationTool(t, ctx, loop, agentV3ToolWrite, map[string]any{
		"path":    "/workspace/file.txt",
		"content": "one\n",
	})
	require.Equal(t, "write ok: 4 bytes", writeOut)

	badPatch := callIntegrationTool(t, ctx, loop, agentV3ToolEdit, map[string]any{
		"path":  "/workspace/file.txt",
		"patch": "-one\n+two\n",
	})
	assert.True(t, strings.HasPrefix(badPatch, "[Tool Error] HTTP 400, invalid_patch:"), "got %q", badPatch)
	assert.NotContains(t, badPatch, client.AuthToken)
	assert.NotContains(t, badPatch, client.Endpoint)

	missing := callIntegrationTool(t, ctx, loop, agentV3ToolRead, map[string]any{
		"path": "/workspace/does-not-exist.txt",
	})
	assert.True(t, strings.HasPrefix(missing, "[Tool Error] HTTP 400, path_not_found:"), "got %q", missing)

	outside := callIntegrationTool(t, ctx, loop, agentV3ToolRead, map[string]any{
		"path": "/etc/passwd",
	})
	assert.Equal(t, "[Tool Error] HTTP 403, path_not_allowed", outside)
	assert.NotContains(t, outside, client.AuthToken)

	badAuthClient := newIntegrationRuntimeClient(t, "wrong-runtime-token-secret", "")
	badTC, badLoop := newIntegrationTurn(t, badAuthClient, agentV3SkillCatalog{}, nil)
	unauth := callIntegrationTool(t, WithTurnContext(t.Context(), badTC), badLoop, agentV3ToolRead, map[string]any{
		"path": "/workspace/file.txt",
	})
	assert.Equal(t, "[Tool Error] HTTP 401, unauthorized", unauth)
	assert.NotContains(t, unauth, "wrong-runtime-token-secret")
}

func TestRuntimeIntegrationBashSandboxEnvAndBotCommand(t *testing.T) {
	client := newIntegrationRuntimeClient(t, "", "")
	status, err := client.Status(t.Context())
	require.NoError(t, err)
	wantSandbox := strings.TrimSpace(os.Getenv("AGENT_RUNTIME_INTEGRATION_EXPECT_SANDBOX"))
	if !status.BashReady {
		require.Empty(t, wantSandbox, "expected ready bash sandbox %q, got readiness_error=%q", wantSandbox, status.ReadinessError)
		t.Skipf("runtime bash is not ready: %s", status.ReadinessError)
	}

	runtimeSnapshot, err := client.SkillsSnapshot(t.Context())
	require.NoError(t, err)
	localSnapshot, err := newAgentV3SkillSnapshot(agentV3SkillSourceBotLocal, []agentV3SkillDescriptor{
		{
			Name:        "alpha-env",
			Description: "Alpha env skill.",
			Content:     "# Alpha\nAlpha env skill.\n",
			VirtualPath: "/skills/alpha-env/SKILL.md",
			environment: map[string]string{"SHARED": "alpha", "ONLY_ALPHA": "a1"},
		},
		{
			Name:        "beta-env",
			Description: "Beta env skill.",
			Content:     "# Beta\nBeta env skill.\n",
			VirtualPath: "/skills/beta-env/SKILL.md",
			environment: map[string]string{"SHARED": "beta", "ONLY_BETA": "b2"},
		},
	})
	require.NoError(t, err)

	var capturedCmd botCommand
	builtinSnapshot, err := newAgentV3SkillSnapshot(agentV3SkillSourceBuiltin, []agentV3SkillDescriptor{
		{
			Name:        "echo-test",
			Description: "Capture bot command arguments and stdin.",
			Content:     "# Echo\nTest bot command.\n",
			run: func(_ context.Context, _ string, cmd botCommand) string {
				capturedCmd = cmd
				return "captured ok"
			},
		},
	})
	require.NoError(t, err)
	catalog, _, err := mergeAgentV3SkillSnapshots(builtinSnapshot, localSnapshot, runtimeSnapshot)
	require.NoError(t, err)

	tc, loop := newIntegrationTurn(t, client, catalog, map[string]string{
		"BASE_VAR":    "from-runtime-env",
		"LITERAL":     "$NOT_EXPANDED",
		"NODE_ENV":    "production",
		"HTTPS_PROXY": "http://proxy.invalid:8080",
	})
	ctx := WithTurnContext(t.Context(), tc)

	require.Equal(t, "write ok: 12 bytes", callIntegrationTool(t, ctx, loop, agentV3ToolWrite, map[string]any{
		"path":    "/workspace/hello.txt",
		"content": "hello world\n",
	}))

	pwdOut := callIntegrationTool(t, ctx, loop, agentV3ToolBash, map[string]any{
		"command": "pwd && cat /workspace/hello.txt",
	})
	assert.Contains(t, pwdOut, "exit_code: 0")
	assert.Contains(t, pwdOut, "/workspace\nhello world")

	for _, name := range []string{"repo-inspect", "alpha-env", "beta-env"} {
		loaded := callIntegrationTool(t, ctx, loop, agentV3ToolLoadSkill, map[string]any{"name": name})
		assert.Contains(t, loaded, "<loaded_skill name=\""+name+"\"")
	}
	envOut := callIntegrationTool(t, ctx, loop, agentV3ToolBash, map[string]any{
		"command": `printf 'BASE=%s|SHARED=%s|ALPHA=%s|BETA=%s|LIT=%s|NODE=%s|PROXY=%s\n' "$BASE_VAR" "$SHARED" "$ONLY_ALPHA" "$ONLY_BETA" "$LITERAL" "$NODE_ENV" "$HTTPS_PROXY"`,
	})
	assert.Contains(t, envOut, "exit_code: 0")
	assert.Contains(t, envOut, "BASE=from-runtime-env|SHARED=beta|ALPHA=a1|BETA=b2|LIT=$NOT_EXPANDED|NODE=production|PROXY=http://proxy.invalid:8080")

	freshTC, freshLoop := newIntegrationTurn(t, client, catalog, nil)
	freshEnvOut := callIntegrationTool(t, WithTurnContext(t.Context(), freshTC), freshLoop, agentV3ToolBash, map[string]any{
		"command": `printf 'ALPHA=%s|BETA=%s\n' "${ONLY_ALPHA:-unset}" "${ONLY_BETA:-unset}"`,
	})
	assert.Contains(t, freshEnvOut, "ALPHA=unset|BETA=unset")

	wrongSandbox := "proot"
	if status.BashSandbox == "proot" {
		wrongSandbox = "namespace"
	}
	strictClient := newIntegrationRuntimeClient(t, "", wrongSandbox)
	_, err = strictClient.Bash(ctx, runtimeBashRequest{
		runtimeCommonRequest: runtimeCommon(tc, ""),
		Command:              "true",
	})
	require.ErrorIs(t, err, errRuntimeBashSandbox)

	timeoutOut := callIntegrationTool(t, ctx, loop, agentV3ToolBash, map[string]any{
		"command": "echo before-timeout; sleep 5",
		"timeout": "1.5s",
	})
	assert.Contains(t, timeoutOut, "exit_code: -1")
	assert.Contains(t, timeoutOut, "termination: timeout (the command did not finish by itself)")
	assert.Contains(t, timeoutOut, "before-timeout")

	netOut := callIntegrationTool(t, ctx, loop, agentV3ToolBash, map[string]any{
		"command": "exec 3<>/dev/tcp/1.1.1.1/443",
	})
	assert.NotContains(t, netOut, "exit_code: 0")

	botOut := callIntegrationTool(t, ctx, loop, agentV3ToolBash, map[string]any{
		"command": "bot echo-test --flag value <<'EOF'\nhello from real runtime\nEOF",
	})
	assert.Equal(t, "captured ok", botOut)
	assert.Equal(t, []string{"--flag", "value"}, capturedCmd.args)
	assert.Equal(t, "hello from real runtime\n", capturedCmd.input)
}
