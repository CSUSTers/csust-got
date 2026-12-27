package agentv3

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"csust-got/config"
	"csust-got/cronjob"
	"csust-got/orm"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v4"
)

// submittingRunner lets the runner of the scheduled tasks hand in its answers with the command bot submit.
func submittingRunner(t *testing.T, script ...*schema.Message) *agentSessionModel {
	t.Helper()
	useBotRuntime(t, map[string][]byte{"/workspace/report.md": []byte("# report")})
	value, _ := compiledAgents.Load("runner")
	compiled := value.(*CompiledAgent)
	compiled.Config.Agent.Rich = true
	snapshot := buildAgentV3BuiltinSkillSnapshot(compiled.Config, config.BotConfig.AgentV3)
	compiled.AgentV3SkillSources = []agentV3SkillSnapshot{snapshot}
	model := &agentSessionModel{scriptedToolModel: &scriptedToolModel{}}
	for _, turn := range script {
		model.turns = append(model.turns, []*schema.Message{turn})
	}
	var err error
	compiled.Agent, err = NewCustomAgent(t.Context(), &CustomAgentConfig{Name: "runner", Model: model, Tools: []tool.BaseTool{&loadSkillTool{}, lookupTool{}, &remoteBashTool{bot: true}}, MaxSteps: 4, Submits: true})
	require.NoError(t, err)
	return model
}

type cronRichRequest struct {
	method  string
	payload map[string]any
}

func cronRichTelegram(t *testing.T, f *cronFixture, fail func(int, cronRichRequest) bool) *[]cronRichRequest {
	t.Helper()
	requests := &[]cronRichRequest{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := map[string]any{}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			_ = r.ParseMultipartForm(1 << 20)
			for name, value := range r.MultipartForm.Value {
				payload[name] = value[0]
			}
		} else if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "invalid payload", http.StatusBadRequest)
			return
		}
		request := cronRichRequest{method: r.URL.Path, payload: payload}
		*requests = append(*requests, request)
		if fail != nil && fail(len(*requests), request) {
			_, _ = w.Write([]byte(`{"ok":false,"error_code":500,"description":"temporary failure"}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"chat":{"id":-100}}}`, 100+len(*requests))
	}))
	t.Cleanup(server.Close)
	f.s.bot.URL = server.URL
	return requests
}

func TestCronRichAnswerIsReportedAndResumed(t *testing.T) {
	f := newCronFixture(t)
	markdown := "# 状态 🙂\n\n**完成**"
	rich := submission("2", markdown, "--rich")
	rich.ReasoningContent = "PRIVATE_REASONING"
	model := submittingRunner(t, skillVisibilityCall("1", agentV3SubmitSkillName), rich)
	failRich := true
	requests := cronRichTelegram(t, f, func(_ int, req cronRichRequest) bool {
		return failRich && strings.HasSuffix(req.method, "/sendRichMessage")
	})
	task := f.runTask(t, f.create(t))
	require.Equal(t, cronjob.OutcomeSucceeded, task.LatestResult.Outcome)
	require.Equal(t, cronRichFormatV2, task.LatestResult.Format)
	require.Equal(t, markdown, task.LatestResult.Text)
	require.Empty(t, *requests, "the text goes out with the report")
	get := f.invoke(t, true, map[string]any{"action": "get", "task_id": task.ID})
	publicResult := get["latest_result"].(map[string]any)
	require.Equal(t, markdown, publicResult["text"])
	require.NotContains(t, publicResult, "format")
	require.Len(t, model.capturedInputs(), 2)
	runID, resultVersion, next := task.LatestResult.RunID, task.LatestResult.TaskVersion, task.NextRunAt
	task = f.deliver(t, task)
	require.Equal(t, cronjob.DeliveryPending, task.Report.State)
	require.Equal(t, []int{101}, task.Report.Receipt.MessageIDs)
	require.True(t, task.Report.Receipt.DeliveredAt.IsZero())
	require.Len(t, *requests, 2)
	require.True(t, strings.HasSuffix((*requests)[0].method, "/sendMessage"))
	require.True(t, strings.HasSuffix((*requests)[1].method, "/sendRichMessage"))
	require.Equal(t, cronReportMetadata(task), (*requests)[0].payload["text"])
	require.NotContains(t, (*requests)[0].payload["text"], markdown)
	require.NotContains(t, (*requests)[1].payload, "text")
	var sentRich tb.InputRichMessage
	require.NoError(t, json.Unmarshal([]byte((*requests)[1].payload["rich_message"].(string)), &sentRich))
	require.Equal(t, markdown, sentRich.Markdown)
	for _, req := range *requests {
		require.Equal(t, "-100", fmt.Sprint(req.payload["chat_id"]))
		require.Equal(t, "77", req.payload["message_thread_id"])
	}
	var replyParams tb.ReplyParams
	require.NoError(t, json.Unmarshal([]byte((*requests)[1].payload["reply_parameters"].(string)), &replyParams))
	require.Equal(t, 50, replyParams.MessageID)
	require.True(t, replyParams.AllowWithoutReply)
	// Exhaust automatic attempts; explicit report_only retry must retain the cursor.
	for range 2 {
		f.now = task.Report.NextAttemptAt
		task = f.deliver(t, task)
	}
	require.Equal(t, cronjob.DeliveryExhausted, task.Report.State)
	require.Equal(t, []int{101}, task.Report.Receipt.MessageIDs)
	require.Len(t, *requests, 4)
	args := map[string]any{"action": "retry", "task_id": task.ID, "expected_version": task.Version, "run_id": runID}
	require.Equal(t, "report_only", f.invoke(t, true, args)["mode"])
	(*config.BotConfig.Agents)[1].Agent.Rich = false
	(*config.BotConfig.Agents)[1].Format.Reason = "quote"
	failRich = false
	task = f.deliver(t, task)
	require.Equal(t, cronjob.DeliveryDelivered, task.Report.State)
	require.Equal(t, []int{101, 105}, task.Report.Receipt.MessageIDs)
	require.False(t, task.Report.Receipt.DeliveredAt.IsZero())
	require.Equal(t, runID, task.LatestResult.RunID)
	require.Equal(t, markdown, task.LatestResult.Text)
	require.Equal(t, resultVersion, task.LatestResult.TaskVersion)
	require.Equal(t, next, task.NextRunAt)
	require.Equal(t, resultVersion+1, task.Report.TaskVersion)
	require.Len(t, model.capturedInputs(), 2, "report-only retry must not invoke the model")
	for _, req := range (*requests)[1:] {
		require.True(t, strings.HasSuffix(req.method, "/sendRichMessage"))
		var sentRich tb.InputRichMessage
		require.NoError(t, json.Unmarshal([]byte(req.payload["rich_message"].(string)), &sentRich))
		require.Equal(t, markdown, sentRich.Markdown)
	}
}

func TestCronAnswerIsReportedAsPlainText(t *testing.T) {
	long := strings.Repeat("🙂", 12001)
	for _, tt := range []struct {
		name   string
		script []*schema.Message
		want   string
	}{
		{"submitted", []*schema.Message{submission("1", "日报写好了。")}, "日报写好了。"},
		{"submitted after the reminder", []*schema.Message{sessionToolMessage("1"), schema.AssistantMessage("写好了", nil), submission("2", "日报写好了。")}, "日报写好了。"},
		{"never submitted", []*schema.Message{schema.AssistantMessage("日报写好了。", nil), schema.AssistantMessage("上面就是全部结果。", nil)}, "日报写好了。"},
		{"rich text that was cut", []*schema.Message{skillVisibilityCall("1", agentV3SubmitSkillName), submission("2", "", "--rich < /workspace/answer.md")}, boundedCronText(long)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newCronFixture(t)
			submittingRunner(t, tt.script...)
			useBotRuntime(t, map[string][]byte{"/workspace/answer.md": []byte(long)})
			task := f.runTask(t, f.create(t))
			require.Equal(t, cronjob.OutcomeSucceeded, task.LatestResult.Outcome)
			require.Equal(t, "plain", task.LatestResult.Format)
			require.Equal(t, tt.want, task.LatestResult.Text)
			require.True(t, utf8.ValidString(task.LatestResult.Text))
		})
	}
}

func TestCronAnswerWithFiles(t *testing.T) {
	const file = "--file /workspace/report.md --caption 明细"
	usage, late := skillVisibilityCall("0", agentV3SubmitSkillName), schema.AssistantMessage("明细发不出去。", nil)
	for _, tt := range []struct {
		name         string
		script       []*schema.Message
		refused      bool
		want, format string
	}{
		{"sent at once", []*schema.Message{submission("1", "日报写好了。", file)}, false, "日报写好了。", "plain"},
		{"refused, the rest is submitted", []*schema.Message{usage, submission("1", "**日报**", file, "--rich"), submission("2", "明细发不出去。")}, true, "**日报**\n\n明细发不出去。", cronRichFormatV2},
		{"refused, the rest is only written", []*schema.Message{usage, submission("1", "**日报**", file, "--rich"), late}, true, "**日报**\n\n明细发不出去。", cronRichFormatV2},
		{"refused, nothing follows", []*schema.Message{submission("1", "日报写好了。", file), {Role: schema.Assistant, ReasoningContent: "先数一数"}}, true, "日报写好了。", "plain"},
		{"an image in the text", []*schema.Message{usage, submission("1", "![](workspace://a.png)", "--rich"), submission("2", "日报写好了。", file)}, false, "日报写好了。", "plain"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newCronFixture(t)
			model := submittingRunner(t, tt.script...)
			requests := cronRichTelegram(t, f, func(int, cronRichRequest) bool { return tt.refused })
			task := f.runTask(t, f.create(t))
			require.Equal(t, cronjob.OutcomeSucceeded, task.LatestResult.Outcome)
			require.Equal(t, tt.want, task.LatestResult.Text)
			require.Equal(t, tt.format, task.LatestResult.Format)
			require.Len(t, model.capturedInputs(), len(tt.script))
			require.Len(t, *requests, 1)
			require.True(t, strings.HasSuffix((*requests)[0].method, "/sendDocument"))
			require.Equal(t, map[string]any{"chat_id": "-100", "message_thread_id": "77", "caption": "明细"}, (*requests)[0].payload)
		})
	}
}

func TestCronReportsTheReplyBeforeTheReminderInTime(t *testing.T) {
	f := newCronFixture(t)
	model := submittingRunner(t, schema.AssistantMessage("日报写好了。", nil))
	model.before = func(ctx context.Context, _ []*schema.Message) error {
		if len(model.capturedInputs()) > 0 {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	(*config.BotConfig.Agents)[1].Timeout = 1
	task := f.runTask(t, f.create(t))
	require.Equal(t, cronjob.OutcomeSucceeded, task.LatestResult.Outcome)
	require.Equal(t, "日报写好了。", task.LatestResult.Text)
}

func TestCronFailureIsNotReportedAsRichText(t *testing.T) {
	f := newCronFixture(t)
	f.s.run = func(context.Context, cronjob.Lease) agentCronRunResult {
		return agentCronRunResult{Text: "**one**", Format: cronRichFormatV2, Err: errCronSecretProviderUnderTest}
	}
	failed := f.runTask(t, f.create(t))
	require.Equal(t, cronjob.OutcomeFailed, failed.LatestResult.Outcome)
	require.Equal(t, "plain", failed.LatestResult.Format)
	require.NotContains(t, cronReportText(failed), "secret")
}

func TestCronReportOfAnotherVersionIsPlainText(t *testing.T) {
	for _, format := range []string{"", "plain", "telegram_rich_message_v1", "future_format"} {
		t.Run(format, func(t *testing.T) {
			f := newCronFixture(t)
			f.s.run = func(context.Context, cronjob.Lease) agentCronRunResult {
				return agentCronRunResult{Text: "**legacy**", Format: format}
			}
			requests := cronRichTelegram(t, f, nil)
			task := f.deliver(t, f.runTask(t, f.create(t)))
			require.Equal(t, cronjob.DeliveryDelivered, task.Report.State)
			require.Len(t, *requests, 1)
			require.True(t, strings.HasSuffix((*requests)[0].method, "/sendMessage"))
			require.Equal(t, cronReportText(task), (*requests)[0].payload["text"])
		})
	}
}

type cronRichOverlayStore struct {
	cronjob.Store
	task cronjob.Task
	err  error
}

func (s *cronRichOverlayStore) Get(_ context.Context, _ cronjob.GetRequest) (cronjob.Task, error) {
	if s.err != nil {
		return cronjob.Task{}, s.err
	}
	return s.task, nil
}

func TestCronRichRechecksPolicyAndLeaseBeforeBody(t *testing.T) {
	for _, name := range []string{"policy", "unavailable", "lease", "deleted"} {
		t.Run(name, func(t *testing.T) {
			f := newCronFixture(t)
			f.s.run = func(context.Context, cronjob.Lease) agentCronRunResult {
				return agentCronRunResult{Text: "**body**", Format: cronRichFormatV2}
			}
			task := f.runTask(t, f.create(t))
			overlay := &cronRichOverlayStore{Store: f.s.store, task: task}
			report := *task.Report
			overlay.task.Report = &report
			f.s.store = overlay
			requests := cronRichTelegram(t, f, func(index int, _ cronRichRequest) bool {
				if index == 1 {
					switch name {
					case "lease":
						overlay.task.Report.LeaseToken = "replaced"
					case "deleted":
						overlay.err = cronjob.ErrNotFound
					case "unavailable":
						f.s.policy = func(context.Context, int64, int64) (orm.AgentCronPolicyState, error) {
							return orm.AgentCronPolicyState{}, errCronRedisSecretUnderTest
						}
					default:
						f.redis.SAdd(config.BotConfig.RedisConfig.KeyPrefix+"black_list", "7")
					}
				}
				return false
			})
			receipt, err := f.s.sendReport(t.Context(), task)
			switch name {
			case "lease":
				require.ErrorIs(t, err, cronjob.ErrConflict)
			case "deleted":
				require.ErrorIs(t, err, cronjob.ErrNotFound)
			case "unavailable":
				require.ErrorIs(t, err, cronjob.ErrUnavailable)
			default:
				require.ErrorIs(t, err, cronjob.ErrForbidden)
			}
			require.Equal(t, []int{101}, receipt.MessageIDs)
			require.Len(t, *requests, 1)
		})
	}
}
