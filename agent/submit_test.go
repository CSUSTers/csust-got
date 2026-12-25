package agentv3

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	"csust-got/agent/session"
	"csust-got/config"
	"csust-got/orm"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
)

// submitFixture is a chat with an agent that hands in its answers with the command bot submit.
type submitFixture struct {
	*agentSessionFixture
	runtime *fakeWorkspaceRuntimeServer
	cfg     *config.AgentConfig
	model   *submitModel
	calls   []string // What went to the chat, in order
	refuse  string   // Telegram refuses calls that contain it
	flood   string   // Telegram lets the next call that contains it wait
}

// submitModel plays its script and records the tools of every call.
type submitModel struct {
	*agentSessionModel
	bound []string
	tools *[][]string
}

func (m *submitModel) WithTools(infos []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	names := lo.Map(infos, func(info *schema.ToolInfo, _ int) string { return info.Name })
	return &submitModel{agentSessionModel: m.agentSessionModel, bound: names, tools: m.tools}, nil
}

func (m *submitModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	*m.tools = append(*m.tools, m.bound)
	return m.agentSessionModel.Stream(ctx, input, opts...)
}

func newSubmitFixture(t *testing.T, rich bool, files map[string][]byte) *submitFixture {
	t.Helper()
	f := &submitFixture{agentSessionFixture: newAgentSessionFixture(t), cfg: &config.AgentConfig{
		Name: "submitting", ContextMode: "reply_chain", Model: &config.Model{Model: "fixture"}, Agent: &config.AgentOptions{Enable: true, Rich: rich},
	}}
	telegram := httptest.NewServer(http.HandlerFunc(f.telegram))
	t.Cleanup(telegram.Close)
	f.bot.URL = telegram.URL
	f.runtime = useBotRuntime(t, files)

	f.model = &submitModel{agentSessionModel: &agentSessionModel{scriptedToolModel: &scriptedToolModel{}}, tools: &[][]string{}}
	f.limit(t, 5)
	return f
}

// limit compiles the agent with so many model calls per turn.
func (f *submitFixture) limit(t *testing.T, steps int) {
	t.Helper()
	agent, err := NewCustomAgent(t.Context(), &CustomAgentConfig{
		Name: f.cfg.Name, Model: f.model, Tools: []tool.BaseTool{&loadSkillTool{}, lookupTool{}, &remoteBashTool{bot: true}}, MaxSteps: steps, SkillAdmission: &agentV3SkillAdmission{}, Submits: true,
	})
	require.NoError(t, err)
	compiledAgents.Store(f.cfg.Name, &CompiledAgent{
		Name: f.cfg.Name, Config: f.cfg, Agent: agent, AgentV3SkillSources: []agentV3SkillSnapshot{buildAgentV3BuiltinSkillSnapshot(f.cfg, config.BotConfig.AgentV3)},
	})
}

func (f *submitFixture) telegram(w http.ResponseWriter, r *http.Request) {
	method, file := path.Base(r.URL.Path), ""
	values := map[string]any{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		_ = r.ParseMultipartForm(1 << 20)
		for name, value := range r.MultipartForm.Value {
			values[name] = value[0]
		}
		for _, uploads := range r.MultipartForm.File {
			file = " [" + uploads[0].Filename + "]"
		}
	} else {
		_ = json.NewDecoder(r.Body).Decode(&values)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if method == "sendChatAction" {
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		return
	}
	parts := []string{method + file}
	if topic := values["message_thread_id"]; topic != nil {
		parts = append(parts, fmt.Sprintf("(topic %v)", topic))
	}
	for _, name := range []string{"text", "caption", "rich_message", "message_id"} {
		value := values[name]
		if encoded, ok := value.(string); ok && name == "rich_message" {
			_ = json.Unmarshal([]byte(encoded), &value)
		}
		if rich, ok := value.(map[string]any); ok {
			value = rich["markdown"]
		}
		if value != nil {
			parts = append(parts, fmt.Sprint(value))
		}
	}
	call := strings.Join(parts, " ")
	if f.refuse != "" && strings.Contains(call, f.refuse) {
		f.calls = append(f.calls, call+" -> refused")
		_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: refused by the fixture"}`))
		return
	}
	if f.flood != "" && strings.Contains(call, f.flood) {
		f.flood = ""
		f.calls = append(f.calls, call+" -> flood")
		_, _ = w.Write([]byte(deliveryFloodBody(2)))
		return
	}
	f.calls = append(f.calls, call)
	if method == "deleteMessage" {
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		return
	}
	if method != "editMessageText" {
		f.nextID++
		f.finalID = f.nextID
	}
	_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"chat":{"id":-100},"from":{"id":99,"is_bot":true}}}`, f.finalID)
}

// ask plays a turn and returns what went to the chat and the results of the tools.
func (f *submitFixture) ask(t *testing.T, replyTo int, script ...*schema.Message) (calls, results []string) {
	t.Helper()
	message, trigger := sessionMessage(10, 7, 0, "question"), &config.AgentTrigger{Command: "ask"}
	message.TopicMessage, message.ThreadID = true, 9
	if replyTo != 0 {
		message.ReplyTo, trigger = &tb.Message{ID: replyTo}, &config.AgentTrigger{Reply: true}
	}
	f.model.next, f.model.inputs, f.model.turns, *f.model.tools = 0, nil, nil, nil
	for _, turn := range script {
		f.model.turns = append(f.model.turns, []*schema.Message{turn})
	}
	f.calls = nil
	f.chat(t, f.cfg, message, trigger)
	node := f.archive(t, f.node(t, f.finalID))
	return f.calls, lo.FilterMap(node.Delta, func(record session.Record, _ int) (string, bool) {
		return record.Message.Content, record.Message.Role == schema.Tool
	})
}

// submission hands in a text with options as they stand in the shell.
func submission(id, text string, options ...string) *schema.Message {
	command := strings.Join(append([]string{"bot submit"}, options...), " ")
	if text != "" {
		command += " <<'ANSWER'\n" + text + "\nANSWER"
	}
	return bashCall(id, command)
}

func bashCall(id, command string) *schema.Message {
	arguments, _ := json.Marshal(remoteBashArgs{Command: command})
	return &schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: id, Type: "function", Function: schema.FunctionCall{Name: agentV3ToolBash, Arguments: string(arguments)}}}}
}

func TestParseSubmittedAnswer(t *testing.T) {
	args := func(args ...string) []string { return args }
	for _, tt := range []struct {
		name string
		args []string
		text string
		want submittedAnswer
		err  string
	}{
		{"text", nil, "\n第一行\n\n--第二段-- \n", submittedAnswer{text: "第一行\n\n--第二段--"}, ""},
		{"rich", args("--rich"), "# 标题\n正文\n", submittedAnswer{text: "# 标题\n正文", rich: true}, ""},
		{"files", args("--file", "/workspace/report.md", "--caption", "报错 明细", "--file=/workspace/a.csv", "--name=数据 1.csv", "--as", "document", "--rich"), "正文", submittedAnswer{
			text: "正文", rich: true, files: []submittedFile{{path: "/workspace/report.md", caption: "报错 明细"}, {path: "/workspace/a.csv", name: "数据 1.csv", sendAs: "document"}},
		}, ""},
		{"only a file", args("--file", "/workspace/a.csv"), "", submittedAnswer{files: []submittedFile{{path: "/workspace/a.csv"}}}, ""},
		{"a file in the text", nil, "用 --file /workspace/a.csv 就行", submittedAnswer{text: "用 --file /workspace/a.csv 就行"}, ""},
		{"nothing", args("--rich"), "\n", submittedAnswer{}, string(errSubmitEmpty)},
		{"unknown option", args("--title", "日报"), "正文", submittedAnswer{}, "unknown option --title"},
		{"no value", args("--file"), "正文", submittedAnswer{}, "a value is missing after --file"},
		{"name without file", args("--name", "a.csv"), "正文", submittedAnswer{}, string(errSubmitNoFile)},
		{"text on the command line", args("正文"), "", submittedAnswer{}, string(errSubmitArgument)},
		{"options before the text", nil, "--rich\n正文", submittedAnswer{text: "--rich\n正文"}, ""},
		{"options after the text", nil, "正文\n--file /workspace/a.csv", submittedAnswer{text: "正文\n--file /workspace/a.csv"}, ""},
		{"file option documentation", nil, "--file /workspace/a.txt 用于指定文件", submittedAnswer{text: "--file /workspace/a.txt 用于指定文件"}, ""},
		{"formula", args("--rich"), `$\frac{a}{b}$`, submittedAnswer{text: `$\frac{a}{b}$`, rich: true}, ""},
		{"formula after a lost backslash", args("--rich"), "$\frac{a}{b}$", submittedAnswer{}, `a backslash got lost: in the JSON of the call \frac is written \\frac`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSubmittedAnswer(botCommand{args: tt.args, input: tt.text})
			if tt.err != "" {
				require.EqualError(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestSubmitSendsTheAnswerAndEndsTheTurn(t *testing.T) {
	f := newSubmitFixture(t, false, map[string][]byte{
		"/workspace/report.md": []byte("# report"), "/workspace/a.csv": []byte("a,b"), "/workspace/empty.md": {},
	})
	both := submission("both", "一共 12 处报错。")
	both.ToolCalls = append(append(sessionToolMessage("before").ToolCalls, both.ToolCalls...), sessionToolMessage("after").ToolCalls...)
	for _, tt := range []struct {
		name    string
		script  []*schema.Message
		calls   []string
		results []string
	}{
		{"text", []*schema.Message{submission("1", "一共 12 处报错。")}, []string{"sendMessage (topic 9) 一共 12 处报错。"}, []string{"Submitted."}},
		{"text and files", []*schema.Message{submission("1", "一共 12 处报错。", "--file /workspace/report.md --caption 明细 --file /workspace/a.csv --name '数据 1.csv'")}, []string{
			"sendMessage (topic 9) 一共 12 处报错。", "sendDocument [report.md] (topic 9) 明细", "sendDocument [数据 1.csv] (topic 9)",
		}, []string{"Submitted."}},
		{"only a file", []*schema.Message{submission("1", "", "--file /workspace/report.md")}, []string{"sendDocument [report.md] (topic 9)"}, []string{"Submitted."}},
		{"other calls in the same response", []*schema.Message{both}, []string{"sendMessage (topic 9) 一共 12 处报错。"}, []string{
			"tool result", "Submitted.", "[Tool Error] Not run: the answer is already submitted.",
		}},
		{"nothing goes out if a file is wrong", []*schema.Message{
			submission("1", "正文", "--file /workspace/report.md --file /workspace/empty.md"),
			submission("2", "正文", strings.Repeat("--file /workspace/a.csv ", 4)),
			submission("3", "正文", "--rich"),
			submission("4", "正文"),
		}, []string{"sendMessage (topic 9) 正文"}, []string{
			"Not sent: /workspace/empty.md: workspace file is empty.", "Not sent: more than 3 files.", "Not sent: --rich is not enabled for this agent.", "Submitted.",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls, results := f.ask(t, 0, tt.script...)
			require.Equal(t, tt.calls, calls)
			require.Equal(t, tt.results, results)
			require.Len(t, f.model.inputs, len(tt.script))
		})
	}

	f.refuse = "[a.csv]"
	calls, results := f.ask(t, 0, submission("1", "正文", "--file /workspace/report.md --file /workspace/a.csv"), submission("2", "还差一个文件。"))
	require.Equal(t, []string{"sendMessage (topic 9) 正文", "sendDocument [report.md] (topic 9)", "sendDocument [a.csv] (topic 9) -> refused", "sendMessage (topic 9) 还差一个文件。"}, calls)
	require.Equal(t, []string{
		"Not sent: /workspace/a.csv: telegram: Bad Request: refused by the fixture (400). Already in the chat: the text, /workspace/report.md. Submit only the rest.", "Submitted.",
	}, results)
	last := f.finalID
	require.Equal(t, f.node(t, last).Ref, f.node(t, last-2).Ref, "a reply to any message of the answer continues the conversation")

	calls, _ = f.ask(t, 0, submission("1", "正文", "--file /workspace/a.csv"), schema.AssistantMessage("文件发不出去。", nil))
	require.Equal(t, []string{"sendMessage (topic 9) 正文", "sendDocument [a.csv] (topic 9) -> refused", "sendMessage (topic 9) 文件发不出去。"}, calls)
	require.Len(t, f.model.inputs, 2, "no reminder to hand in an answer whose text is out")
	require.Equal(t, f.node(t, f.finalID).Ref, f.node(t, f.finalID-1).Ref)
}

func TestSubmitSaysWhatIsWrongWithAFile(t *testing.T) {
	f := newSubmitFixture(t, false, map[string][]byte{"/workspace/big.md": make([]byte, 2<<20)})
	config.BotConfig.AgentV3.Runtime.MaxSendFileBytes = 1 << 20
	_, results := f.ask(t, 0, submission("1", "", "--file /workspace/a+b.md"), submission("2", "", "--file /workspace/a.py"), submission("3", "", "--file /workspace/big.md"), submission("4", "好。"))
	require.Equal(t, []string{
		"Not sent: /workspace/a+b.md: invalid workspace file path: must be under /workspace/ and have only ASCII letters, digits, . _ - and no hidden parts.",
		"Not sent: /workspace/a.py: files of this type cannot be sent, pack it into a .zip.",
		"Not sent: /workspace/big.md: larger than 1 MiB.",
		"Submitted.",
	}, results)

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/bash" || !strings.Contains(string(body), "big.md") {
			r.Body = io.NopCloser(bytes.NewReader(body))
			f.runtime.server.Config.Handler.ServeHTTP(w, r)
			return
		}
		http.Error(w, "<html>Bad Gateway</html>", http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	config.BotConfig.AgentV3.Runtime.Endpoint = proxy.URL
	_, results = f.ask(t, 0, submission("1", "", "--file /workspace/big.md"), submission("2", "好。"))
	require.Equal(t, "Not sent: /workspace/big.md: failed to read workspace file from runtime: HTTP 502.", results[0])
}

func TestSubmitWaitsForTheFloodLimit(t *testing.T) {
	f := newSubmitFixture(t, true, map[string][]byte{"/workspace/a.mp4": []byte("video"), "/workspace/a.png": []byte("\x89PNG\r\n\x1a\n")})
	slept := stubFloodSleep(t)
	for _, tt := range []struct {
		flood, text, options string
		calls                []string
	}{
		{"sendVideo", "正文", "--file /workspace/a.mp4", []string{"sendMessage (topic 9) 正文", "sendVideo [a.mp4] (topic 9) -> flood", "sendVideo [a.mp4] (topic 9)"}},
		{"sendRichMessage", "正文", "--rich", []string{"sendRichMessage (topic 9) 正文 -> flood", "sendRichMessage (topic 9) 正文"}},
		{"sendRichMessage", "![](workspace://a.png)", "--rich", []string{"sendRichMessage [a.png] (topic 9) ![](tg://photo?id=kf_1) -> flood", "sendRichMessage [a.png] (topic 9) ![](tg://photo?id=kf_1)"}},
	} {
		*slept, f.flood = nil, tt.flood
		calls, results := f.ask(t, 0, skillVisibilityCall("1", agentV3SubmitSkillName), submission("2", tt.text, tt.options))
		require.Equal(t, tt.calls, calls)
		require.Equal(t, "Submitted.", results[1])
		require.Equal(t, []time.Duration{2 * time.Second}, *slept)
	}
}

func TestSubmitHidesTheTokenInErrors(t *testing.T) {
	f := newSubmitFixture(t, false, nil)
	broken := 2 // The text goes out formatted and, if that fails, raw.
	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if broken > 0 && path.Base(r.URL.Path) == "sendMessage" {
			broken--
			panic(http.ErrAbortHandler)
		}
		f.telegram(w, r)
	}))
	t.Cleanup(telegram.Close)
	f.bot.URL = telegram.URL
	calls, results := f.ask(t, 0, submission("1", "正文"), submission("2", "正文"))
	require.Equal(t, []string{"sendMessage (topic 9) 正文"}, calls)
	require.Contains(t, results[0], "Not sent: ")
	require.NotContains(t, results[0], f.bot.Token)
	require.NotContains(t, results[0], telegram.URL)
}

func TestSubmittedAnswerShowsTheReasoning(t *testing.T) {
	f := newSubmitFixture(t, false, nil)
	f.cfg.Format.Reason = "quote"
	answer := submission("1", "一共 12 处报错。")
	answer.ReasoningContent = "先数一数"
	calls, _ := f.ask(t, 0, answer)
	require.Len(t, calls, 1)
	require.Contains(t, calls[0], "先数一数")
}

func TestAnswerAtTheDeadline(t *testing.T) {
	f := newSubmitFixture(t, false, nil)
	f.cfg.Timeout = 1
	answer := []string{"sendMessage (topic 9) 一共 12 处报错。"}
	var turn context.Context
	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if path.Base(r.URL.Path) == "sendMessage" {
			<-turn.Done()
		}
		f.telegram(w, r)
	}))
	t.Cleanup(telegram.Close)
	f.bot.URL = telegram.URL
	f.model.before = func(ctx context.Context, _ []*schema.Message) error {
		turn = ctx
		deadline, _ := ctx.Deadline()
		time.Sleep(time.Until(deadline) - 300*time.Millisecond)
		return nil
	}
	calls, results := f.ask(t, 0, submission("1", "一共 12 处报错。"))
	require.Equal(t, answer, calls, "no time is left for tools, but for the answer")
	require.Equal(t, []string{"Submitted."}, results)

	f.model.before = func(ctx context.Context, _ []*schema.Message) error {
		if len(f.model.inputs) > 0 {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	calls, _ = f.ask(t, 0, schema.AssistantMessage("一共 12 处报错。", nil))
	require.Equal(t, answer, calls, "the time runs out after the reminder")
}

func TestSubmittedAnswerIsKeptInTheConversation(t *testing.T) {
	f := newSubmitFixture(t, false, nil)
	f.ask(t, 0, submission("1", "一共 12 处报错。"))
	f.ask(t, f.finalID, submission("2", "第 12 行。"))
	messages := lo.Filter(sessionConversation(f.model.inputs[0]), func(message *schema.Message, _ int) bool { return message.Role != schema.User })
	require.Len(t, messages, 2)
	require.Contains(t, messages[0].ToolCalls[0].Function.Arguments, "一共 12 处报错。")
	require.Equal(t, "Submitted.", messages[1].Content)
}

func TestSubmitReplacesTheStatusMessage(t *testing.T) {
	f := newSubmitFixture(t, false, nil)
	f.cfg.Format.ProgressSummary, f.cfg.Format.StreamOutput = &config.ProgressSummaryConfig{Enable: true}, true
	calls, _ := f.ask(t, 0, sessionToolMessage("1"), submission("2", "一共 12 处报错。"))
	require.Len(t, calls, 4)
	status := f.finalID - 1
	require.Equal(t, "sendMessage ...", calls[0])
	require.Contains(t, calls[1], "editMessageText")
	require.Equal(t, []string{"sendMessage (topic 9) 一共 12 处报错。", fmt.Sprintf("deleteMessage %d", status)}, calls[2:])
	require.Empty(t, buildAgentV3StageMarker(submission("1", "一共 12 处报错。").ToolCalls))
}

func TestRichAnswerNeedsItsSyntaxInTheConversation(t *testing.T) {
	f := newSubmitFixture(t, true, nil)
	catalog, _, err := mergeAgentV3SkillSnapshots(buildAgentV3BuiltinSkillSnapshot(f.cfg, config.BotConfig.AgentV3))
	require.NoError(t, err)
	usage := agentV3LoadedSkillResponse(catalog.ByName[agentV3SubmitSkillName])
	require.Contains(t, usage, "At most 3 files of 20 MiB each.")
	refusal := richSyntaxNotice + "\n\n" + usage
	sent := []string{"sendRichMessage (topic 9) # 标题"}
	rich := func(id string) *schema.Message { return submission(id, "# 标题", "--rich") }

	calls, results := f.ask(t, 0, rich("1"), rich("2"))
	require.Equal(t, sent, calls)
	require.Equal(t, []string{refusal, "Submitted."}, results)
	calls, results = f.ask(t, f.finalID, rich("3"))
	require.Equal(t, sent, calls, "the conversation knows the syntax by now")
	require.Equal(t, []string{"Submitted."}, results)

	calls, results = f.ask(t, 0, skillVisibilityCall("4", agentV3SubmitSkillName), rich("5"))
	require.Equal(t, sent, calls, "a new conversation reads it first")
	require.Equal(t, []string{usage, "Submitted."}, results)

	unread := skillVisibilityCall("6", agentV3SubmitSkillName)
	unread.ToolCalls = append(unread.ToolCalls, rich("7").ToolCalls...)
	calls, results = f.ask(t, 0, unread, rich("8"))
	require.Equal(t, sent, calls, "text from the same response cannot follow the syntax")
	require.Equal(t, []string{usage, refusal, "Submitted."}, results)

	f.refuse = "# 标题"
	calls, results = f.ask(t, f.finalID, rich("9"), submission("10", "标题"))
	require.Equal(t, []string{"sendRichMessage (topic 9) # 标题 -> refused", "sendMessage (topic 9) 标题"}, calls)
	require.Equal(t, []string{"Not sent: telegram: Bad Request: refused by the fixture (400).", "Submitted."}, results)
}

func TestReminderToSubmit(t *testing.T) {
	f := newSubmitFixture(t, false, nil)
	say := func(text string) *schema.Message { return schema.AssistantMessage(text, nil) }
	for _, tt := range []struct {
		name     string
		script   []*schema.Message
		answer   string
		requests int
	}{
		{"it submits", []*schema.Message{say("12 处报错"), submission("1", "一共 12 处报错。")}, "一共 12 处报错。", 2},
		{"an announcement, then the work", []*schema.Message{say("我先看看日志。"), sessionToolMessage("1"), submission("2", "一共 12 处报错。")}, "一共 12 处报错。", 3},
		{"it says that all is done", []*schema.Message{sessionToolMessage("1"), say("一共 12 处报错。"), say("上面就是全部结果。")}, "一共 12 处报错。", 3},
		{"it says nothing", []*schema.Message{say("一共 12 处报错。")}, "一共 12 处报错。", 3},
		{"only one reminder", []*schema.Message{say("我先看看日志。"), sessionToolMessage("1"), say("一共 12 处报错。")}, "一共 12 处报错。", 3},
		{"it reads how to submit and says nothing", []*schema.Message{say("一共 12 处报错。"), skillVisibilityCall("1", agentV3SubmitSkillName)}, "一共 12 处报错。", 4},
		{"it could not submit and says why", []*schema.Message{say("我先看看日志。"), submission("1", "", "--file /workspace/none.md"), say("一共 12 处报错。")}, "一共 12 处报错。", 3},
		{"only thoughts before", []*schema.Message{{Role: schema.Assistant, ReasoningContent: "先数一数"}, say("一共 12 处报错。")}, "一共 12 处报错。", 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls, _ := f.ask(t, 0, tt.script...)
			require.Equal(t, []string{"sendMessage (topic 9) " + tt.answer}, calls)
			require.Len(t, f.model.inputs, tt.requests)
			reminders := lo.Filter(f.model.inputs[tt.requests-1], func(message *schema.Message, _ int) bool { return strings.Contains(message.Content, submitReminder) })
			require.Len(t, reminders, 1)
			if first := tt.script[0]; first.Content != "" && len(first.ToolCalls) == 0 {
				require.Contains(t, replySessionSchemaText(f.model.inputs[1]), first.Content, "the model still sees its reply")
			}
			f.ask(t, f.finalID, submission("later", "好。"))
			history, err := json.Marshal(sessionConversation(f.model.inputs[0]))
			require.NoError(t, err)
			require.NotContains(t, string(history), submitReminder)
			require.NotContains(t, string(history), "我先看看日志。")
			require.Contains(t, string(history), tt.answer)
		})
	}

	f.model.before = func(context.Context, []*schema.Message) error {
		if len(f.model.inputs) > 0 {
			return errAgentSessionFixtureModel
		}
		return nil
	}
	calls, _ := f.ask(t, 0, say("一共 12 处报错。"))
	require.Equal(t, []string{"sendMessage (topic 9) 一共 12 处报错。"}, calls, "the model fails after the reminder")
}

func TestSubmitInTheLastRound(t *testing.T) {
	f := newSubmitFixture(t, false, nil)
	f.limit(t, 2)
	all, last := []string{agentV3ToolLoadSkill, "lookup", agentV3ToolBash}, []string{agentV3ToolBash}

	calls, _ := f.ask(t, 0, sessionToolMessage("1"), submission("2", "一共 12 处报错。"))
	require.Equal(t, []string{"sendMessage (topic 9) 一共 12 处报错。"}, calls)
	require.Equal(t, [][]string{all, last}, *f.model.tools)
	require.Contains(t, replySessionSchemaText(f.model.inputs[1]), submitGuidance)

	mixed := submission("2", "一共 12 处报错。")
	mixed.ToolCalls = append(sessionToolMessage("late").ToolCalls, mixed.ToolCalls...)
	_, results := f.ask(t, 0, sessionToolMessage("1"), mixed)
	require.Equal(t, []string{"tool result", "[Tool Error] Skipped to reserve time for the final answer.", "Submitted."}, results)

	calls, _ = f.ask(t, 0, sessionToolMessage("1"), schema.AssistantMessage("一共 12 处报错。", nil))
	require.Equal(t, []string{"sendMessage (topic 9) 一共 12 处报错。"}, calls)
	require.Len(t, f.model.inputs, 2, "no reminder in the last round")

	calls, _ = f.ask(t, 0, schema.AssistantMessage("一共 12 处报错。", nil), skillVisibilityCall("1", agentV3SubmitSkillName))
	require.Equal(t, []string{"sendMessage (topic 9) 一共 12 处报错。"}, calls, "no round is left to submit")
	require.Len(t, f.model.inputs, 2)

	calls, results = f.ask(t, 0, sessionToolMessage("1"), submission("2", "正文", "--file /workspace/missing.md"), schema.AssistantMessage("文件没有生成。", nil))
	require.Equal(t, []string{"sendMessage (topic 9) 文件没有生成。"}, calls)
	require.Len(t, results, 2)
	require.Contains(t, results[1], "Not sent: /workspace/missing.md: ")
	require.Equal(t, [][]string{all, last, nil}, *f.model.tools)
}

func TestSubmittedAnswerIsInTheCacheOfTheChat(t *testing.T) {
	f := newSubmitFixture(t, true, map[string][]byte{"/workspace/a.csv": []byte("a,b")})
	f.ask(t, 0, submission("1", "", "--file /workspace/a.csv --caption 明细"))
	cached, err := orm.GetMessage(-100, f.finalID)
	require.NoError(t, err)
	require.Equal(t, f.finalID, cached.ID)
	f.ask(t, 0, skillVisibilityCall("2", agentV3SubmitSkillName), submission("3", "# 标题", "--rich"))
	cached, err = orm.GetMessage(-100, f.finalID)
	require.NoError(t, err)
	require.Equal(t, "# 标题", cached.Text)
}

func TestConfiguredAgentSubmits(t *testing.T) {
	f := newAgentSessionFixture(t)
	useBotRuntime(t, nil)
	requests := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body fakeOpenAIRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		requests++
		writeFakeOpenAIResponse(w, body.Stream, map[string]any{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{
			"index": 0, "id": "1", "type": "function", "function": map[string]any{"name": agentV3ToolBash, "arguments": `{"command":"bot submit <<'ANSWER'\nanswer\nANSWER"}`},
		}}}, "tool_calls")
	}))
	t.Cleanup(provider.Close)
	cfg := &config.AgentConfig{Name: "real", ContextMode: "reply_chain", Model: &config.Model{Model: "main", BaseUrl: provider.URL, ApiKey: "fixture"}, Agent: &config.AgentOptions{Enable: true}}
	config.BotConfig.Agents = &config.AgentV3Configs{cfg}
	old := cronService.Swap(nil)
	t.Cleanup(func() { Close(); cronService.Store(old) })
	require.NoError(t, Init(t.Context()))
	f.chat(t, cfg, sessionMessage(10, 7, 0, "question"), &config.AgentTrigger{Command: "ask"})
	require.Equal(t, 1, requests, "the submission ends the turn")
}
