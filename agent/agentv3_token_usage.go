package agentv3

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"csust-got/agent/session"
	"csust-got/orm"

	"github.com/cloudwego/eino/schema"
	"github.com/samber/lo"
	"go.uber.org/zap"
	tb "gopkg.in/telebot.v4"
)

const errTokenUsageDay safeDomainError = "the only argument is a day such as 2026-12-24"

// tokenUsageSaves tracks the background writes of the model calls. Init sets it, Close waits for them and clears it.
var tokenUsageSaves atomic.Pointer[inflightTurns]

// mergeTokenUsage raises usage to the numbers in msg. A stream can repeat its usage in several chunks,
// so the largest value of each number counts, as in schema.ConcatMessages.
func mergeTokenUsage(usage *orm.AgentV3TokenUsage, msg *schema.Message) {
	if msg == nil || msg.ResponseMeta == nil || msg.ResponseMeta.Usage == nil {
		return
	}
	got := msg.ResponseMeta.Usage
	usage.Prompt = max(usage.Prompt, int64(got.PromptTokens))
	usage.Cached = max(usage.Cached, int64(got.PromptTokenDetails.CachedTokens))
	usage.Completion = max(usage.Completion, int64(got.CompletionTokens))
	usage.Reasoning = max(usage.Reasoning, int64(got.CompletionTokensDetails.ReasoningTokens))
}

// recordTokenUsage stores one finished model call with the question and the conversation of the turn in ctx.
// Redis is written in the background and without the cancellation of ctx: it must not delay the answer,
// and an aborted turn has used its tokens too.
func recordTokenUsage(ctx context.Context, model string, usage orm.AgentV3TokenUsage) {
	tc := GetTurnContext(ctx)
	if tc == nil {
		return
	}
	if tc.V3 != nil {
		tc.V3.Trace.RecordUsage(usage)
	}
	saves := tokenUsageSaves.Load()
	if saves == nil || !saves.begin() {
		return
	}
	scope := orm.AgentV3Scope{Bot: agentV3BotName(tc), Platform: agentV3Platform, ChatID: tc.ChatID}
	usage.AskedAt, usage.SessionID, usage.Model = agentV3FrameTime(tc), tc.SessionID, model
	if tc.Message != nil { // The compaction of a session answers no question.
		sender, _ := agentV3MessageSender(tc.Message)
		// Only the message of a scheduled task has a sender without a name, and its context stands between these headings.
		question, _, _ := strings.Cut(strings.TrimPrefix(extractInput(tc.Message), "## Context\n"), "\n## Steps")
		usage.Question = truncateStageText(compactAgentV3Text(cmp.Or(sender.ShowName, "定时任务")+"："+question), 40)
	}
	go func() {
		defer saves.end()
		saveCtx, cancelSave := agentV3TraceSaveContext(ctx)
		defer cancelSave()
		if err := orm.AgentV3AddTokenUsage(saveCtx, scope, usage); err != nil {
			zap.L().Warn("agentv3: failed to save token usage",
				zap.Int64("chat_id", scope.ChatID),
				zap.String("model", model),
				zap.Error(err),
			)
		}
	}()
}

func closeTokenUsageSaves() {
	saves := tokenUsageSaves.Swap(nil)
	if saves == nil {
		return
	}
	saves.close()
	ctx, cancel := context.WithTimeout(context.Background(), agentV3TraceSaveTimeout)
	defer cancel()
	if err := saves.wait(ctx); err != nil {
		zap.L().Warn("agentv3: token usage was not saved completely", zap.Int64("pending", saves.count.Load()), zap.Error(err))
	}
}

// TokenUsageCommand shows the token usage of this chat per model, or of one conversation as a reply to one of its answers.
func TokenUsageCommand(ctx tb.Context) error {
	days, err := orm.AgentV3GetTokenUsage(context.Background(), agentV3ScopeFromContext(ctx), beijingNow())
	text := chatTokenUsage(days)
	// Without a reply of its own, a message in a forum topic replies to the creation of the topic.
	if reply := ctx.Message().ReplyTo; err == nil && reply != nil && reply.TopicCreated == nil {
		text, err = conversationTokenUsage(ctx, slices.Concat(days...))
	}
	if errors.Is(err, session.ErrMiss) {
		return ctx.Reply("没有找到这条消息所在的对话串。请回复 agent 的回答；对话停止一段时间后，记录会被清理。")
	}
	if err != nil {
		return replyAgentV3CommandError(ctx, "token_usage", err)
	}
	opts := &tb.SendOptions{ThreadID: telegramTopicID(ctx.Message())}
	if ctx.Message().ID != 0 {
		opts.ReplyParams = &tb.ReplyParams{MessageID: ctx.Message().ID, AllowWithoutReply: true}
	}
	sent, err := ctx.Bot().Send(tb.ChatID(ctx.Chat().ID), &tb.InputRichMessage{Markdown: text}, opts)
	if err == nil && sent == nil {
		err = errTelegramRichMissingResult
	}
	if err != nil {
		zap.L().Warn("agentv3: failed to send token usage as a rich message, falling back to plain text", zap.Error(err))
		return ctx.Reply(truncateAgentV3Text(strings.NewReplacer("**", "", "`", "").Replace(text), 4000))
	}
	// Telegram leaves out the text of a rich message when somebody replies to it. Stored, an agent can read it.
	sent.Text = text
	var botID int64
	if bot, ok := ctx.Bot().(*tb.Bot); ok && bot != nil && bot.Me != nil {
		botID = bot.Me.ID
	} else if sent.Sender != nil && sent.Sender.IsBot {
		botID = sent.Sender.ID
	}
	return orm.StoreBotMessageLifecycle(sent, botID, true)
}

// conversationTokenUsage reports the conversation that an agent would continue after the replied message.
func conversationTokenUsage(ctx tb.Context, calls []orm.AgentV3TokenUsage) (string, error) {
	sessions := agentSessionService.Load()
	if sessions == nil {
		return "", session.ErrMiss
	}
	scope := agentV3ScopeFromContext(ctx)
	// The load is refused because it would count as activity and keep the archive.
	loaded, err := sessions.service.LoadWithAcceptance(context.Background(), session.Selection{
		Scope:          session.Scope{Bot: scope.Bot, Platform: scope.Platform, ChatID: scope.ChatID},
		Mode:           session.SelectReply,
		ReplyMessageID: ctx.Message().ReplyTo.ID,
		LoadOnly:       true,
	}, func(context.Context, *session.LoadCandidate) error { return session.ErrMiss })
	if loaded.SessionID == "" {
		return "", err
	}
	return tokenUsageTable("这个对话串", lo.Filter(calls, func(call orm.AgentV3TokenUsage, _ int) bool {
		return call.SessionID == loaded.SessionID
	})), nil
}

// runTokenUsage runs the command bot token-usage.
func runTokenUsage(ctx context.Context, _ string, command botCommand) string {
	usage, err := turnTokenUsage(ctx, strings.Join(command.args, " "))
	if err != nil {
		return "bot token-usage: " + safeAgentError(err)
	}
	return usage
}

// turnTokenUsage tells the model what the chat has used on a day, or without a day what its conversation
// has used before the current question and what the chat has used.
func turnTokenUsage(ctx context.Context, day string) (string, error) {
	if _, err := time.Parse(time.DateOnly, day); day != "" && err != nil {
		return "", errTokenUsageDay
	}
	tc := GetTurnContext(ctx)
	asked := agentV3FrameTime(tc)
	days, err := orm.AgentV3GetTokenUsage(ctx, tc.V3.Scope, asked)
	calls := slices.Concat(days...)
	if day != "" {
		return dayTokenUsage(day, calls), err
	}
	conversation := lo.Filter(calls, func(call orm.AgentV3TokenUsage, _ int) bool {
		return call.SessionID == tc.SessionID && !call.AskedAt.Equal(asked)
	})
	return tokenUsageTable("这个对话串（不含这次提问）", conversation) + "\n\n" + chatTokenUsage(days) +
		"\n\n**每天**：" + tokensByTime(calls, time.DateOnly), err
}

// chatTokenUsage reports what the chat has used today, in 7 days and in all days, which end with today.
func chatTokenUsage(days [][]orm.AgentV3TokenUsage) string {
	return "**本聊天的 token 用量**\n\n" + tokenUsageTable("今天", days[len(days)-1]) +
		"\n\n" + tokenUsageTable("近 7 天", slices.Concat(days[len(days)-7:]...)) +
		"\n\n" + tokenUsageTable("近 30 天", slices.Concat(days...))
}

// dayTokenUsage reports what the chat has used on a day per model, per hour and per conversation. A conversation
// is named after its very first question: a later one, such as "why?", tells nobody which conversation it is.
func dayTokenUsage(day string, calls []orm.AgentV3TokenUsage) string {
	ofDay := func(call orm.AgentV3TokenUsage, _ int) bool { return call.AskedAt.Format(time.DateOnly) == day }
	used := lo.Filter(calls, ofDay)
	var b strings.Builder
	b.WriteString(tokenUsageTable(day, used) + "\n\n**每小时**：" + tokensByTime(used, "15时") + "\n\n**每个对话串**：")
	for _, conversation := range lo.PartitionBy(calls, func(call orm.AgentV3TokenUsage) string { return call.SessionID }) {
		if used := lo.Filter(conversation, ofDay); len(used) > 0 {
			sum := sumTokenUsage(used)
			fmt.Fprintf(&b, "\n- %s（共 %s：输入 %s，其中缓存 %s，输出 %s；%s）", conversation[0].Question, tokenCount(used),
				formatTokenCount(sum.Prompt), formatTokenCount(sum.Cached), formatTokenCount(sum.Completion), tokensByTime(used, time.TimeOnly))
		}
	}
	return b.String()
}

// tokensByTime lists the tokens of calls by the time of their questions, such as 09:12:05 3.1万，14:30:41 9100.
func tokensByTime(calls []orm.AgentV3TokenUsage, layout string) string {
	times := lo.GroupBy(calls, func(call orm.AgentV3TokenUsage) string { return call.AskedAt.Format(layout) })
	return strings.Join(lo.Map(slices.Sorted(maps.Keys(times)), func(at string, _ int) string {
		return at + " " + tokenCount(times[at])
	}), "，")
}

// tokenUsageTable renders calls per model below their sum in the Markdown of Telegram rich messages.
func tokenUsageTable(title string, calls []orm.AgentV3TokenUsage) string {
	if len(calls) == 0 {
		return fmt.Sprintf("**%s**：没有记录", title)
	}
	models := lo.GroupBy(calls, func(call orm.AgentV3TokenUsage) string { return call.Model })
	var rows strings.Builder
	for _, model := range slices.Sorted(maps.Keys(models)) {
		calls := models[model]
		count := strconv.Itoa(len(calls))
		unreported := lo.CountBy(calls, func(call orm.AgentV3TokenUsage) bool { return call.Prompt+call.Completion == 0 })
		if unreported > 0 {
			count += fmt.Sprintf("（%d 次无数据）", unreported)
		}
		if unreported == len(calls) {
			fmt.Fprintf(&rows, "\n| `%s` | %s | — | — | — | — |", model, count)
			continue
		}
		sum := sumTokenUsage(calls)
		fmt.Fprintf(&rows, "\n| `%s` | %s | %s | %.0f%% | %s | %s |", model, count, formatTokenCount(sum.Prompt),
			100*float64(sum.Cached)/float64(max(sum.Prompt, 1)), formatTokenCount(sum.Completion), formatTokenCount(sum.Reasoning))
	}
	return fmt.Sprintf("**%s**：共 %s token\n\n| 模型 | 调用 | 输入 | 缓存 | 输出 | 推理 |\n|:--|--:|--:|--:|--:|--:|%s",
		title, tokenCount(calls), rows.String())
}

func sumTokenUsage(calls []orm.AgentV3TokenUsage) orm.AgentV3TokenUsage {
	return lo.Reduce(calls, func(sum, call orm.AgentV3TokenUsage, _ int) orm.AgentV3TokenUsage {
		sum.Prompt += call.Prompt
		sum.Cached += call.Cached
		sum.Completion += call.Completion
		sum.Reasoning += call.Reasoning
		return sum
	}, orm.AgentV3TokenUsage{})
}

// tokenCount returns the input plus output of calls.
func tokenCount(calls []orm.AgentV3TokenUsage) string {
	sum := sumTokenUsage(calls)
	return formatTokenCount(sum.Prompt + sum.Completion)
}

func formatTokenCount(n int64) string {
	switch {
	case n >= 100_000_000:
		return fmt.Sprintf("%.2f亿", float64(n)/100_000_000)
	case n >= 10_000:
		return fmt.Sprintf("%.1f万", float64(n)/10_000)
	default:
		return strconv.FormatInt(n, 10)
	}
}
