package agentv3

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"csust-got/config"
	"csust-got/orm"
	"csust-got/util"

	"go.uber.org/zap"
	tb "gopkg.in/telebot.v3"
)

// TraceLastCommand shows the latest agent-v3 trace summary.
func TraceLastCommand(ctx tb.Context) error {
	if !canManageAgentV3Memory(ctx) {
		return ctx.Reply("只有管理员可以查看 agent-v3 trace。")
	}
	summary, err := orm.AgentV3GetTraceSummary(context.Background(), agentV3ScopeFromContext(ctx))
	if err != nil {
		return replyAgentV3CommandError(ctx, "trace_last", err)
	}
	if summary == nil {
		return ctx.Reply("还没有 agent v3 trace。")
	}
	data, _ := json.MarshalIndent(summary, "", "  ")
	return replyAgentV3Pre(ctx, string(data))
}

// ContextCacheCommand shows the latest agent-v3 context cache summary.
func ContextCacheCommand(ctx tb.Context) error {
	if !canManageAgentV3Memory(ctx) {
		return ctx.Reply("只有管理员可以查看 context cache。")
	}
	summary, err := orm.AgentV3GetTraceSummary(context.Background(), agentV3ScopeFromContext(ctx))
	if err != nil {
		return replyAgentV3CommandError(ctx, "context_cache", err)
	}
	if summary == nil {
		return ctx.Reply("还没有 context cache 记录。")
	}
	cacheHit := "unknown"
	if v, ok := agentV3TraceSpanAttr(summary, "context_cache", "cache_hit"); ok {
		cacheHit = fmt.Sprint(v)
	}
	msg := fmt.Sprintf(
		"prefix_version: %d\nprefix_hash: %s\nprompt_cache_key_hash: %s\ncontext_cache_hit: %s\nsummary_version: %d\nraw_turn_count: %d\nprompt_tokens: %d\ncached_tokens: %d",
		summary.PrefixVersion,
		shortHash(summary.PrefixHash),
		shortHash(summary.PromptCacheKeyHash),
		cacheHit,
		summary.SummaryVersion,
		summary.RawTurnCount,
		summary.PromptTokens,
		summary.CachedTokens,
	)
	return replyAgentV3Pre(ctx, msg)
}

func agentV3TraceSpanAttr(summary *orm.AgentV3TraceSummary, spanName, attrName string) (any, bool) {
	if summary == nil {
		return nil, false
	}
	for _, span := range summary.Spans {
		if span.Name != spanName || span.Attrs == nil {
			continue
		}
		v, ok := span.Attrs[attrName]
		return v, ok
	}
	return nil, false
}

// RuntimeStatusCommand shows agent-v3 remote runtime status.
func RuntimeStatusCommand(ctx tb.Context) error {
	if !canManageAgentV3Memory(ctx) {
		return ctx.Reply("只有管理员可以查看 runtime 状态。")
	}
	if config.BotConfig == nil || config.BotConfig.AgentV3 == nil {
		return ctx.Reply("agent_v3 未配置。")
	}
	client := NewRemoteRuntimeClient(
		&config.BotConfig.AgentV3.Runtime,
		config.BotConfig.AgentV3.RuntimeCommandTimeout(),
		config.BotConfig.AgentV3.RuntimeRequestTimeout(),
	)
	status, err := client.Status(context.Background())
	if err != nil {
		return replyAgentV3CommandError(ctx, "runtime_status", err)
	}
	data, _ := json.MarshalIndent(status, "", "  ")
	return replyAgentV3Pre(ctx, string(data))
}

// RuntimeResetCommand resets this chat's agent-v3 runtime workspace.
func RuntimeResetCommand(ctx tb.Context) error {
	if config.BotConfig == nil || config.BotConfig.AgentV3 == nil {
		return ctx.Reply("agent_v3 未配置。")
	}
	if !canManageAgentV3Memory(ctx) {
		return ctx.Reply("只有管理员可以重置本群 runtime workspace。")
	}
	payload := agentV3CommandPayload(ctx)
	if payload != "confirm" && payload != "确认" {
		return ctx.Reply("这会删除本聊天的 agent-v3 runtime workspace。确认请发送：/runtime_reset confirm")
	}
	client := NewRemoteRuntimeClient(
		&config.BotConfig.AgentV3.Runtime,
		config.BotConfig.AgentV3.RuntimeCommandTimeout(),
		config.BotConfig.AgentV3.RuntimeRequestTimeout(),
	)
	scope := agentV3ScopeFromContext(ctx)
	resp, err := client.Reset(context.Background(), runtimeResetRequest{
		runtimeCommonRequest: runtimeCommonRequest{
			Namespace: agentV3NamespaceFromScope(scope),
			RunID:     newAgentV3RunID(),
			Cwd:       "/workspace",
		},
	})
	if err != nil {
		return replyAgentV3CommandError(ctx, "runtime_reset", err)
	}
	data, _ := json.MarshalIndent(resp, "", "  ")
	return replyAgentV3Pre(ctx, string(data))
}

func canManageAgentV3Memory(ctx tb.Context) bool {
	if ctx.Chat() == nil || ctx.Chat().Type == tb.ChatPrivate {
		return true
	}
	if ctx.Sender() == nil {
		return false
	}
	return util.CanRestrictMembers(ctx.Chat(), ctx.Sender())
}

func agentV3CommandPayload(ctx tb.Context) string {
	if ctx == nil || ctx.Message() == nil {
		return ""
	}
	return strings.TrimSpace(ctx.Message().Payload)
}

func replyAgentV3CommandError(ctx tb.Context, operation string, err error) error {
	zap.L().Warn("agentv3: agent v3 command failed",
		zap.String("operation", operation),
		zap.Error(err),
	)
	return ctx.Reply(agentV3CommandErrorMessage(operation))
}

func agentV3CommandErrorMessage(operation string) string {
	switch operation {
	case "trace_last":
		return "读取 trace 失败，请稍后重试。"
	case "context_cache":
		return "读取 context cache 失败，请稍后重试。"
	case "token_usage":
		return "读取 token 用量失败，请稍后重试。"
	case "runtime_status":
		return "runtime 不可用，请稍后重试。"
	case "runtime_reset":
		return "runtime reset 失败，请稍后重试。"
	default:
		return "命令执行失败，请稍后重试。"
	}
}

func replyAgentV3Pre(ctx tb.Context, text string) error {
	text = truncateAgentV3Text(text, 3500)
	_, err := util.ReplyWithError(ctx, util.RawTgText("<pre>"+util.EscapeTgHTMLReservedChars(text)+"</pre>"), tb.ModeHTML)
	return err
}

func shortHash(s string) string {
	if len(s) <= 12 {
		return s
	}
	return s[:12]
}
