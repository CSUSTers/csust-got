package agentv3

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"csust-got/config"
	"csust-got/orm"

	"github.com/cloudwego/eino/schema"
	"go.uber.org/zap"
	tb "gopkg.in/telebot.v3"
)

const agentV3TokenUsageDays = 30

// tokenUsageSaves tracks the background writes of the daily counters. Init sets it, Close waits for them and clears it.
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

// recordTokenUsage counts one finished model call for the run and the chat of the turn in ctx.
// Redis is written in the background and without the cancellation of ctx: it must not delay the answer,
// and an aborted turn has used its tokens too.
func recordTokenUsage(ctx context.Context, model string, usage orm.AgentV3TokenUsage) {
	tc := GetTurnContext(ctx)
	if tc == nil {
		return
	}
	usage.Calls = 1
	if usage.Prompt == 0 && usage.Completion == 0 {
		usage.Unreported = 1
	}
	if tc.V3 != nil {
		tc.V3.Trace.RecordUsage(usage)
	}
	saves := tokenUsageSaves.Load()
	if saves == nil || !saves.begin() {
		return
	}
	scope := orm.AgentV3Scope{Bot: agentV3BotName(tc), Platform: agentV3Platform, ChatID: tc.ChatID}
	now, keepDays := beijingNow(), config.BotConfig.AgentV3.EffectiveTokenUsageRetentionDays()
	go func() {
		defer saves.end()
		saveCtx, cancelSave := agentV3TraceSaveContext(ctx)
		defer cancelSave()
		if err := orm.AgentV3AddTokenUsage(saveCtx, scope, now, model, usage, keepDays); err != nil {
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

// TokenUsageCommand shows the token usage of this chat per model.
func TokenUsageCommand(ctx tb.Context) error {
	if !canManageAgentV3Memory(ctx) {
		return ctx.Reply("只有管理员可以查看 token 用量。")
	}
	days := min(agentV3TokenUsageDays, config.BotConfig.AgentV3.EffectiveTokenUsageRetentionDays())
	usage, err := orm.AgentV3GetTokenUsage(context.Background(), agentV3ScopeFromContext(ctx), beijingNow(), days)
	if err != nil {
		return replyAgentV3CommandError(ctx, "token_usage", err)
	}
	text := formatTokenUsage(usage)
	sent, err := sendTelegramRichMessage(ctx.Bot(), ctx.Chat().ID, ctx.Message().ID, inputRichMessage{Markdown: text})
	if err != nil {
		zap.L().Warn("agentv3: failed to send token usage as a rich message, falling back to plain text", zap.Error(err))
		return ctx.Reply(truncateAgentV3Text(strings.NewReplacer("**", "", "`", "").Replace(text), 4000))
	}
	// Telegram leaves out the text of a rich message when somebody replies to it. Stored, an agent can read it.
	sent.Text = text
	return orm.StoreBotMessageLifecycle(sent, ctx.Bot().Me.ID, true)
}

// formatTokenUsage reports the sums of today, of 7 days and of all given days; days starts with today.
func formatTokenUsage(days []map[string]orm.AgentV3TokenUsage) string {
	var b strings.Builder
	b.WriteString("**本聊天的 token 用量**")
	total := map[string]orm.AgentV3TokenUsage{}
	for i, models := range days {
		for model, usage := range models {
			total[model] = total[model].Add(usage)
		}
		switch i + 1 {
		case 1:
			b.WriteString("\n\n" + tokenUsageTable("今天", total))
		case 7, len(days):
			b.WriteString("\n\n" + tokenUsageTable(fmt.Sprintf("近 %d 天", i+1), total))
		}
	}
	return b.String()
}

// tokenUsageTable renders the usage per model below their sum in the Markdown of Telegram rich messages.
func tokenUsageTable(title string, models map[string]orm.AgentV3TokenUsage) string {
	if len(models) == 0 {
		return fmt.Sprintf("**%s**：没有记录", title)
	}
	var sum int64
	var rows strings.Builder
	for _, model := range slices.Sorted(maps.Keys(models)) {
		usage := models[model]
		sum += usage.Prompt + usage.Completion
		calls := strconv.FormatInt(usage.Calls, 10)
		if usage.Unreported > 0 {
			calls += fmt.Sprintf("（%d 次无数据）", usage.Unreported)
		}
		if usage.Unreported == usage.Calls {
			fmt.Fprintf(&rows, "\n| `%s` | %s | — | — | — | — |", model, calls)
			continue
		}
		fmt.Fprintf(&rows, "\n| `%s` | %s | %s | %.0f%% | %s | %s |", model, calls,
			formatTokenCount(usage.Prompt), 100*float64(usage.Cached)/float64(max(usage.Prompt, 1)),
			formatTokenCount(usage.Completion), formatTokenCount(usage.Reasoning))
	}
	return fmt.Sprintf("**%s**：共 %s token\n\n| 模型 | 调用 | 输入 | 缓存 | 输出 | 推理 |\n|:--|--:|--:|--:|--:|--:|%s",
		title, formatTokenCount(sum), rows.String())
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
