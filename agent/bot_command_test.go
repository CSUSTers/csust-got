package agentv3

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"csust-got/config"

	"github.com/cloudwego/eino/schema"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

var (
	fakeBotDirPattern  = regexp.MustCompile(`^bot\(\) \{ local d=(\S+) n=1;`)
	fakeBotCallPattern = regexp.MustCompile(`(?ms)^bot ([^\n]*?)(?: <<'ANSWER'\n(.*?)^ANSWER| < (\S+))?$`)
	fakeBotWordPattern = regexp.MustCompile(`'([^']*)'|(\S+)`)
)

// useBotRuntime gives the agents a fake Runtime that knows the shell command bot.
func useBotRuntime(t *testing.T, files map[string][]byte) *fakeWorkspaceRuntimeServer {
	t.Helper()
	server := newFakeWorkspaceRuntimeServer(t, files, 12000)
	server.enableReadBytes = true
	config.BotConfig.AgentV3.Runtime = config.AgentV3RuntimeConfig{Enable: true, Mode: "remote_http", Endpoint: server.server.URL}
	return server
}

// storeBotCommands does what the shell does with calls of bot in the first column.
func (f *fakeWorkspaceRuntimeServer) storeBotCommands(command string) bool {
	function, shell, _ := strings.Cut(command, "\n")
	dir := fakeBotDirPattern.FindStringSubmatch(function)
	if dir == nil {
		return false
	}
	calls := fakeBotCallPattern.FindAllStringSubmatch(shell, -1)
	for i, call := range calls {
		words := lo.Map(fakeBotWordPattern.FindAllStringSubmatch(call[1], -1), func(word []string, _ int) string { return word[1] + word[2] })
		request := strconv.Itoa(len(words)) + "\x00" + strings.Join(words, "\x00") + "\x00" + call[2] + string(f.files[call[3]])
		f.files[dir[1]+"/"+strconv.Itoa(i+1)+"/request"] = []byte(request)
	}
	return len(calls) > 0
}

func TestBotShellFunction(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs bash")
	}
	root := t.TempDir()
	run := func(command string) (output string, requests []botCommand) {
		shell, dir := withBotShellFunction(command)
		local := filepath.Join(root, dir)
		out, _ := exec.CommandContext(t.Context(), bash, "-c", strings.ReplaceAll(shell, dir, local)).CombinedOutput()
		for n := 1; ; n++ {
			data, err := os.ReadFile(filepath.Join(local, strconv.Itoa(n), "request"))
			if err != nil {
				return string(out), requests
			}
			request, err := parseBotCommand(string(data))
			require.NoError(t, err)
			requests = append(requests, request)
		}
	}
	text := "价格 $5，`code` 和 \\frac{a}{b}\n\n\"引号\" 'x' EOF\n"
	output, requests := run("cd / && bot submit --rich --file /workspace/a.md --caption '两 个词' --name '' <<'ANSWER'\n" + text + "ANSWER\nbot token-usage")
	require.Empty(t, output)
	require.Equal(t, []botCommand{
		{args: []string{"submit", "--rich", "--file", "/workspace/a.md", "--caption", "两 个词", "--name", ""}, input: text},
		{args: []string{"token-usage"}},
	}, requests)

	output, requests = run("echo work; printf 'a\\nb' | bot submit; false")
	require.Equal(t, "work\n", output)
	require.Equal(t, []botCommand{{args: []string{"submit"}, input: "a\nb"}}, requests)

	output, requests = run("for i in 1 2 3 4 5 6 7 8 9; do bot token-usage; done")
	require.Equal(t, "bot: at most 8 calls in one command\n", output)
	require.Len(t, requests, botCommandsPerCall)

	output, requests = run("robot=1; echo bot submit")
	require.Equal(t, "bot submit\n", output)
	require.Empty(t, requests)
}

func TestBotShellFunctionCleansOldRequests(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs bash")
	}
	root := t.TempDir()
	shell, dir := withBotShellFunction("bot token-usage")
	local := filepath.Join(root, dir)
	parent := filepath.Dir(local)
	oldRequest := filepath.Join(parent, "old-request")
	newRequest := filepath.Join(parent, "new-request")
	require.NoError(t, os.MkdirAll(oldRequest, 0o755))
	require.NoError(t, os.MkdirAll(newRequest, 0o755))
	old := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(oldRequest, old, old))

	output, err := exec.CommandContext(t.Context(), bash, "-c", strings.ReplaceAll(shell, dir, local)).CombinedOutput()
	require.NoError(t, err, string(output))
	require.NoDirExists(t, oldRequest)
	require.DirExists(t, newRequest)
}

func TestCallsBotCommand(t *testing.T) {
	for command, want := range map[string]bool{
		"bot submit": true,
		"cd /workspace && bot submit --rich <<'A'\nA": true,
		"cat a.md | bot submit":                       true,
		"make\n  bot submit < a.md":                   true,
		"if true; then bot submit < a.md; fi":         true,
		"bot token-usage":                             false,
		"grep 'bot submit' docs":                      false,
		"robot submit":                                false,
		"bot submit-later":                            false,
	} {
		require.Equal(t, want, callsBotCommand(command, agentV3SubmitSkillName), command)
	}
}

func TestSubmissionThatTheShellWouldDamage(t *testing.T) {
	f := newSubmitFixture(t, false, nil)
	calls, results := f.ask(t, 0,
		bashCall("1", "bot submit <<ANSWER\n一共 $5\nANSWER"),
		submission("2", strings.Repeat("长", botShellMaxBytes/3)),
		submission("3", "一共 $5"))
	require.Equal(t, []string{"sendMessage (topic 9) 一共 $5"}, calls)
	require.Contains(t, results[0], "Not run, nothing was sent: without quotes")
	require.Contains(t, results[1], "Not run, nothing was sent: the command is too long.")
	require.Equal(t, 1, f.runtime.bashCalls)
	require.Empty(t, refuseSubmission("bot submit <<ANSWER\n一共 5\nANSWER"))
	require.Empty(t, refuseSubmission("bot submit < /workspace/answer.md; echo $?"))
}

func TestLongAnswerFromAFile(t *testing.T) {
	f := newSubmitFixture(t, false, map[string][]byte{"/workspace/answer.md": []byte("一共 12 处报错。\n")})
	calls, results := f.ask(t, 0, submission("1", "", "< /workspace/answer.md"))
	require.Equal(t, []string{"sendMessage (topic 9) 一共 12 处报错。"}, calls)
	require.Equal(t, []string{"Submitted."}, results)
}

func TestSeveralBotCommands(t *testing.T) {
	f := newSubmitFixture(t, false, nil)
	calls, results := f.ask(t, 0, bashCall("1", "bot dance"), bashCall("2", "bot submit <<'ANSWER'\n一\nANSWER\nbot submit <<'ANSWER'\n二\nANSWER"))
	require.Equal(t, []string{"sendMessage (topic 9) 一"}, calls)
	require.Equal(t, []string{`bot: there is no command "dance". Commands: cmd, submit, token-usage.`, "Submitted.\n\nNot run: the answer is already submitted."}, results)
}

func TestAnswerWithoutAShell(t *testing.T) {
	f := newSubmitFixture(t, false, nil)
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusBadGateway) }))
	t.Cleanup(broken.Close)
	config.BotConfig.AgentV3.Runtime.Endpoint = broken.URL
	calls, results := f.ask(t, 0, submission("1", "一共 12 处报错。"), schema.AssistantMessage("一共 12 处报错。", nil))
	require.Equal(t, []string{"sendMessage (topic 9) 一共 12 处报错。"}, calls)
	require.Len(t, f.model.inputs, 2, "no reminder to use a shell that is down")
	require.True(t, strings.HasPrefix(results[0], "[Tool Error]"))
	require.True(t, strings.HasSuffix(results[0], submitFailedNotice))
}

func TestLostRequestIsNotTakenForAnAnswer(t *testing.T) {
	f := newSubmitFixture(t, false, nil)
	f.runtime.enableReadBytes = false
	_, results := f.ask(t, 0, submission("1", "一"), schema.AssistantMessage("一", nil))
	require.True(t, strings.HasPrefix(results[0], "Not sent: no answer has arrived from the command ("), results[0])
}

func TestOldSubmissionThroughLoadSkill(t *testing.T) {
	f := newSubmitFixture(t, true, nil)
	arguments, err := json.Marshal(map[string]string{"name": agentV3SubmitSkillName, "args": "--rich\n# 标题"})
	require.NoError(t, err)
	old := bashCall("1", "")
	old.ToolCalls[0].Function = schema.FunctionCall{Name: agentV3ToolLoadSkill, Arguments: string(arguments)}
	calls, results := f.ask(t, 0, old, submission("2", "# 标题", "--rich"))
	require.Equal(t, []string{"sendRichMessage (topic 9) # 标题"}, calls, "the old call sends nothing, but shows how to do it")
	require.True(t, strings.HasPrefix(results[0], "load_skill takes no args: nothing was run or sent."))
	require.Equal(t, "Submitted.", results[1])
}

func TestSubagentHasNoBotCommand(t *testing.T) {
	f := newSubmitFixture(t, false, nil)
	client := f.runtime.client("")
	turn := &TurnContext{RuntimeClient: client, V3: &AgentV3TurnState{}}
	ctx := context.WithValue(WithTurnContext(t.Context(), turn), subAgentKey{}, true)
	out, err := (&remoteBashTool{bot: true}).InvokableRun(ctx, `{"command":"bot submit"}`)
	require.NoError(t, err)
	require.Contains(t, out, "exit_code: 2")
	info, err := (&remoteBashTool{}).Info(t.Context())
	require.NoError(t, err)
	require.NotContains(t, info.Desc, "bot submit")
}
