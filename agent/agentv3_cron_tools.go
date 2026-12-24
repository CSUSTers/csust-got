package agentv3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"csust-got/cronjob"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

const (
	cronActionGet    = "get"
	cronActionDelete = "delete"
	cronActionRetry  = "retry"
	cronScheduleDesc = "Schedule in task timezone (24h HH:MM): 5-field numeric cron (m h dom mon dow; 0/7=Sun); @at <duration|RFC3339|YYYY-MM-DD HH:MM|HH:MM|tomorrow HH:MM> (once, strictly future); @daily HH:MM; @month/@monthly <1-31> HH:MM; @week/@weekly <0-7|Sun..Sat> HH:MM; @every <Sun..Sat> HH:MM; @every <duration> (fixed delay, Go duration in whole ms, no d/w)."
	cronUntilDesc    = "Optional inclusive cutoff (RFC3339 with offset or local YYYY-MM-DD HH:MM, strictly future). Omit on create for no cutoff or on update to keep; empty string clears on update; null is invalid. Tasks with until are auto-deleted after the final report completes."
	cronDelegateHelp = "Create a one-time or recurring scheduled task in the current chat/topic (no target override; unavailable in background turns). First run is at the next scheduled time, not immediately. Provide a self-contained prompt with nonempty sections in exact order: ## Context, ## Steps, ## Goal (do not reference prior chat history)."
	cronTasksHelp    = "Manage this chat's cron tasks: list, get, delete, update, retry (unavailable in background turns; only the creator may mutate). Fetch current task_id, version, and latest run_id first, and pass expected_version on mutations. Update accepts cron/prompt/until; prompt-only or until-only updates preserve the scheduled time, while completed one-time tasks need a new cron to reschedule. Retry ONLY when explicitly requested by the user and warn about possible prior side effects (a failed report on a succeeded run uses report_only without rerunning). Delete cannot undo effects already underway."
)

type cronTool struct {
	manage  bool
	service *agentCronService
}

func (t *cronTool) Info(context.Context) (*schema.ToolInfo, error) {
	params := map[string]*schema.ParameterInfo{
		agentV3FieldCron:  {Type: schema.String, Desc: cronScheduleDesc, Required: !t.manage},
		"prompt":          {Type: schema.String, Desc: "Self-contained ## Context, ## Steps, ## Goal sections", Required: !t.manage},
		agentV3FieldUntil: {Type: schema.String, Desc: cronUntilDesc},
	}
	name, desc := agentV3ToolDelegate, cronDelegateHelp
	if t.manage {
		name, desc = agentV3ToolCronTasks, cronTasksHelp
		params["action"] = &schema.ParameterInfo{Type: schema.String, Enum: []string{agentV3ActionList, cronActionGet, cronActionDelete, agentV3ActionUpdate, cronActionRetry}, Required: true}
		params["task_id"] = &schema.ParameterInfo{Type: schema.String, Desc: "Required for get/delete/update/retry"}
		params["expected_version"] = &schema.ParameterInfo{Type: schema.Integer, Desc: "Required for delete/update/retry"}
		params["run_id"] = &schema.ParameterInfo{Type: schema.String, Desc: "Required for retry"}
		params["cursor"] = &schema.ParameterInfo{Type: schema.String}
		params["limit"] = &schema.ParameterInfo{Type: schema.Integer, Desc: "Default 20; maximum 50"}
	}
	return &schema.ToolInfo{Name: name, Desc: desc, ParamsOneOf: schema.NewParamsOneOfByParams(params)}, nil
}

type cronToolArgs struct {
	Action          string          `json:"action"`
	TaskID          string          `json:"task_id"`
	ExpectedVersion int64           `json:"expected_version"`
	Cron            *string         `json:"cron"`
	Prompt          *string         `json:"prompt"`
	Until           json.RawMessage `json:"until"`
	RunID           string          `json:"run_id"`
	Cursor          string          `json:"cursor"`
	Limit           int             `json:"limit"`
}

func cronJSON(value any) (string, error) {
	b, err := json.Marshal(value)
	return string(b), err
}

func cronToolError(err error) (string, error) {
	code := cronjob.CodeUnavailable
	msg := string(code) + ": task operation was not completed"
	var domain *cronjob.Error
	if errors.As(err, &domain) {
		code = domain.Code
		if trimmed := strings.TrimSpace(domain.Message); trimmed != "" {
			msg = string(code) + ": " + trimmed
		} else {
			msg = string(code) + ": task operation was not completed"
		}
	}
	return cronJSON(map[string]any{"code": code, agentV3FieldMessage: msg})
}

func (t *cronTool) InvokableRun(ctx context.Context, input string, _ ...tool.Option) (string, error) {
	tc := GetTurnContext(ctx)
	if tc != nil && tc.Background {
		return cronJSON(map[string]string{"code": "background_forbidden", agentV3FieldMessage: "Background turns cannot delegate or manage cron tasks, including through subagents."})
	}
	s := t.service
	if s == nil {
		s = cronService.Load()
	}
	if s == nil {
		return cronToolError(cronjob.NewError(cronjob.CodeUnavailable, "cron service is unavailable"))
	}
	actor, err := s.actor(tc)
	if err != nil {
		return cronToolError(err)
	}
	if err := s.allowed(ctx, cronjob.Task{Scope: actor.Scope, CreatorID: actor.UserID, SourceAgent: tc.Config.Name}); err != nil {
		return cronToolError(err)
	}
	args, untilInput, err := decodeCronToolArgs(input)
	if err != nil {
		return cronToolError(err)
	}
	now := s.now()
	if !t.manage {
		return runCronDelegate(ctx, s, tc, actor, args, untilInput, now)
	}
	return runCronManage(ctx, s, actor, args, untilInput, now)
}

func decodeCronToolArgs(input string) (cronToolArgs, *string, error) {
	var args cronToolArgs
	if !utf8.ValidString(input) {
		return args, nil, cronjob.NewError(cronjob.CodeInvalidArgument, "tool input must be valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewBufferString(input))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		if strings.HasPrefix(err.Error(), "json: unknown field ") {
			return args, nil, cronjob.NewError(cronjob.CodeInvalidArgument, err.Error())
		}
		return args, nil, cronjob.NewError(cronjob.CodeInvalidArgument, "invalid JSON arguments")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return args, nil, cronjob.NewError(cronjob.CodeInvalidArgument, "unexpected trailing content after JSON object")
	}
	var untilInput *string
	if len(args.Until) != 0 {
		var value string
		if bytes.Equal(bytes.TrimSpace(args.Until), []byte("null")) || json.Unmarshal(args.Until, &value) != nil {
			return args, nil, cronjob.NewError(cronjob.CodeInvalidArgument, "until must be a string, not null or another type")
		}
		untilInput = &value
	}
	return args, untilInput, nil
}

func runCronDelegate(ctx context.Context, s *agentCronService, tc *TurnContext, actor cronjob.Actor, args cronToolArgs, untilInput *string, now time.Time) (string, error) {
	if args.Cron == nil || args.Prompt == nil {
		return cronToolError(cronjob.NewError(cronjob.CodeInvalidArgument, "delegate requires cron and prompt"))
	}
	if args.Action != "" || args.TaskID != "" || args.ExpectedVersion != 0 || args.RunID != "" || args.Cursor != "" || args.Limit != 0 {
		return cronToolError(cronjob.NewError(cronjob.CodeInvalidArgument, "delegate accepts only cron, prompt, and optional until"))
	}
	if err := cronjob.ValidatePrompt(*args.Prompt, s.cfg.MaxPromptBytes); err != nil {
		return cronToolError(err)
	}
	schedule, err := cronjob.Resolve(*args.Cron, s.cfg.Timezone, now)
	if err != nil {
		return cronToolError(err)
	}
	next, err := schedule.Next(now)
	if err != nil {
		return cronToolError(err)
	}
	var until time.Time
	if untilInput != nil {
		until, err = cronjob.ParseUntil(*untilInput, schedule.Timezone(), now)
		if err != nil {
			return cronToolError(err)
		}
	}
	result, err := s.store.Create(ctx, cronjob.CreateRequest{Actor: actor, SourceAgent: tc.Config.Name, ChatType: string(tc.Message.Chat.Type), ThreadID: int64(telegramTopicID(tc.Message)), SourceMessageID: tc.Message.ID, Cron: schedule.Expression(), Timezone: schedule.Timezone(), Prompt: strings.TrimSpace(*args.Prompt), NextRunAt: next, Until: until, Now: now, MaxTasksPerChat: s.cfg.MaxTasksPerChat})
	if err != nil {
		return cronToolError(err)
	}
	return cronJSON(map[string]any{"task_id": result.Task.ID, agentV3FieldVersion: result.Task.Version, agentV3FieldCron: result.Task.Cron, "timezone": result.Task.Timezone, "next_run_at": cronNextView(result.Task.NextRunAt), agentV3FieldUntil: cronNextView(result.Task.Until), "deduplicated": result.Deduplicated})
}

func runCronManage(ctx context.Context, s *agentCronService, actor cronjob.Actor, args cronToolArgs, untilInput *string, now time.Time) (string, error) {
	switch args.Action {
	case agentV3ActionList, cronActionGet, cronActionDelete, agentV3ActionUpdate, cronActionRetry:
	default:
		return cronToolError(cronjob.NewError(cronjob.CodeInvalidArgument, "action must be one of list, get, delete, update, retry"))
	}
	if args.Action != agentV3ActionUpdate && (args.Cron != nil || args.Prompt != nil || untilInput != nil) {
		return cronToolError(cronjob.NewError(cronjob.CodeInvalidArgument, "cron, prompt, and until are only allowed for action=update"))
	}
	if args.Action == agentV3ActionList {
		if args.Limit == 0 {
			args.Limit = 20
		}
		if args.Limit < 1 || args.Limit > 50 {
			return cronToolError(cronjob.NewError(cronjob.CodeInvalidArgument, "limit must be between 1 and 50"))
		}
		page, err := s.store.List(ctx, cronjob.ListRequest{Scope: actor.Scope, Cursor: args.Cursor, Limit: args.Limit})
		if err != nil {
			return cronToolError(err)
		}
		tasks := make([]any, 0, len(page.Tasks))
		for _, task := range page.Tasks {
			tasks = append(tasks, cronTaskView(task, false))
		}
		return cronJSON(map[string]any{"tasks": tasks, "next_cursor": page.NextCursor})
	}
	if args.TaskID == "" {
		return cronToolError(cronjob.NewError(cronjob.CodeInvalidArgument, "task_id is required"))
	}
	if args.Action == cronActionGet {
		task, err := s.store.Get(ctx, cronjob.GetRequest{Scope: actor.Scope, TaskID: args.TaskID})
		if err != nil {
			return cronToolError(err)
		}
		return cronJSON(cronTaskView(task, true))
	}
	if args.ExpectedVersion <= 0 {
		return cronToolError(cronjob.NewError(cronjob.CodeInvalidArgument, "expected_version must be a positive integer"))
	}
	switch args.Action {
	case cronActionDelete:
		err := s.store.Delete(ctx, cronjob.DeleteRequest{Actor: actor, TaskID: args.TaskID, ExpectedVersion: args.ExpectedVersion, Now: now})
		if err != nil {
			return cronToolError(err)
		}
		return cronJSON(map[string]any{"deleted": true, agentV3FieldMessage: "Already-started external effects or messages cannot be undone."})
	case agentV3ActionUpdate:
		return runCronUpdate(ctx, s, actor, args, untilInput, now)
	case cronActionRetry:
		if args.RunID == "" {
			return cronToolError(cronjob.NewError(cronjob.CodeInvalidArgument, "retry requires run_id"))
		}
		result, err := s.store.Retry(ctx, cronjob.RetryRequest{Actor: actor, TaskID: args.TaskID, ExpectedVersion: args.ExpectedVersion, RunID: args.RunID, Now: now, MaxRetries: s.cfg.MaxManualRetries})
		if err != nil {
			return cronToolError(err)
		}
		return cronJSON(map[string]any{"task": cronTaskView(result.Task, true), "mode": result.Mode})
	default:
		return cronToolError(cronjob.NewError(cronjob.CodeInvalidArgument, "action must be one of list, get, delete, update, retry"))
	}
}

func runCronUpdate(ctx context.Context, s *agentCronService, actor cronjob.Actor, args cronToolArgs, untilInput *string, now time.Time) (string, error) {
	if args.Cron == nil && args.Prompt == nil && untilInput == nil {
		return cronToolError(cronjob.NewError(cronjob.CodeInvalidArgument, "update requires at least one of cron, prompt, or until"))
	}
	if args.Prompt != nil {
		if err := cronjob.ValidatePrompt(*args.Prompt, s.cfg.MaxPromptBytes); err != nil {
			return cronToolError(err)
		}
		trimmed := strings.TrimSpace(*args.Prompt)
		args.Prompt = &trimmed
	}
	task, err := s.store.Get(ctx, cronjob.GetRequest{Scope: actor.Scope, TaskID: args.TaskID})
	if err != nil {
		return cronToolError(err)
	}
	next := task.NextRunAt
	if args.Cron != nil {
		schedule, err := cronjob.Resolve(*args.Cron, task.Timezone, now)
		if err != nil {
			return cronToolError(err)
		}
		next, err = schedule.Next(now)
		if err != nil {
			return cronToolError(err)
		}
		normalized := schedule.Expression()
		args.Cron = &normalized
	}
	var until *time.Time
	if untilInput != nil {
		until = new(time.Time)
		if *untilInput != "" {
			*until, err = cronjob.ParseUntil(*untilInput, task.Timezone, now)
			if err != nil {
				return cronToolError(err)
			}
		}
	}
	updated, err := s.store.Update(ctx, cronjob.UpdateRequest{Actor: actor, TaskID: args.TaskID, ExpectedVersion: args.ExpectedVersion, Cron: args.Cron, Prompt: args.Prompt, Until: until, NextRunAt: next, Now: now})
	if err != nil {
		return cronToolError(err)
	}
	return cronJSON(cronTaskView(updated, true))
}

func cronTaskView(task cronjob.Task, full bool) map[string]any {
	view := map[string]any{"task_id": task.ID, agentV3FieldVersion: task.Version, "creator_id": task.CreatorID, "source_agent": task.SourceAgent, agentV3FieldCron: task.Cron, "timezone": task.Timezone, "next_run_at": cronNextView(task.NextRunAt), agentV3FieldUntil: cronNextView(task.Until), "running": task.ActiveRun != nil}
	if full {
		view["prompt"] = task.Prompt
	}
	if task.ActiveRun != nil {
		view["active_run_id"] = task.ActiveRun.RunID
	}
	if r := task.LatestResult; r != nil {
		result := map[string]any{"run_id": r.RunID, "outcome": r.Outcome, "retry_status": r.RetryStatus, "retry_count": r.RetryCount, "finished_at": r.FinishedAt, "error_code": r.ErrorCode, "side_effects_possible": r.SideEffectsPossible}
		if full {
			result["text"] = r.Text
			result["error_message"] = r.ErrorMessage
		}
		view["latest_result"] = result
	}
	if r := task.Report; r != nil {
		var nextAttempt any = r.NextAttemptAt
		if !task.Until.IsZero() {
			nextAttempt = cronNextView(r.NextAttemptAt)
		}
		view["report"] = map[string]any{"run_id": r.RunID, "state": r.State, "attempt": r.Attempt, "next_attempt_at": nextAttempt}
	}
	return view
}

func cronNextView(next time.Time) any {
	if next.IsZero() {
		return nil
	}
	return next.UTC().Format(time.RFC3339Nano)
}

func cronNext(task cronjob.Task, now time.Time) (time.Time, error) {
	schedule, err := cronjob.Parse(task.Cron, task.Timezone)
	if err != nil {
		return time.Time{}, err
	}
	next, _, err := schedule.AfterRunUntil(now, task.Until)
	return next, err
}
