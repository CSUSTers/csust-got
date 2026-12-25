package agentv3

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"csust-got/config"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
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
	err := protectedRuntimeError(http.StatusTooManyRequests, []byte(`{"error":"secret value","code":"too_many_commands","retryable":true}`))
	require.ErrorIs(t, err, errRuntimeEnvResponse)
	require.Equal(t, errRuntimeEnvResponse.Error()+": HTTP 429, code too_many_commands, retryable true", safeAgentError(fmt.Errorf("bash: %w", err)))
}
