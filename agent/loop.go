package agentv3

import (
	"context"
	"crypto/sha256"
	"csust-got/config"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	einoopenai "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/samber/lo"
	"go.uber.org/zap"
)

// CustomAgent runs a model and its tools within a per-invocation step budget.
type CustomAgent struct {
	name                   string
	model                  model.ToolCallingChatModel
	boundModel             model.ToolCallingChatModel
	finalModel             model.ToolCallingChatModel
	submits                bool
	invokables             map[string]tool.InvokableTool
	toolNames              []string
	maxSteps               int
	dupThreshold           int
	finalReserve           time.Duration
	sessionToolEstimate    sessionContextEstimate
	sessionToolEstimateErr error
	skillAdmission         *agentV3SkillAdmission
}

// CustomAgentConfig configures a CustomAgent.
type CustomAgentConfig struct {
	Name     string
	Model    model.ToolCallingChatModel
	Tools    []tool.BaseTool
	MaxSteps int
	// FinalReserve overrides the per-agent deadline reserve; zero reads it from the turn config.
	FinalReserve time.Duration
	// SkillAdmission must match the installed loader; nil disables automatic restoration.
	SkillAdmission *agentV3SkillAdmission
	// Submits tells that the agent hands in its answers with the command bot submit.
	Submits bool
}

const emptyModelResponseNotice = "（模型没有返回任何内容，请稍后重试。）"

const stepLimitNotice = "\n\n（已达到本轮工具调用上限，剩余请求未执行。可换种问法或拆分任务再试。）"

var errEmptyFinalResponse = errors.New("empty final response")

// NewCustomAgent builds a CustomAgent.
func NewCustomAgent(ctx context.Context, cfg *CustomAgentConfig) (*CustomAgent, error) {
	if cfg == nil {
		return nil, errAgentConfigNil
	}
	if cfg.Model == nil {
		return nil, errModelConfigNil
	}
	if cfg.MaxSteps <= 0 {
		return nil, fmt.Errorf("custom agent %q: %w", cfg.Name, errMaxStepsInvalid)
	}

	infos := make([]*schema.ToolInfo, 0, len(cfg.Tools))
	invokables := make(map[string]tool.InvokableTool, len(cfg.Tools))
	seenNames := make(map[string]struct{}, len(cfg.Tools))
	names := make([]string, 0, len(cfg.Tools))

	for _, t := range cfg.Tools {
		info, err := t.Info(ctx)
		if err != nil {
			zap.L().Warn("agentv3/loop: failed to fetch tool info, skipping",
				zap.String("agent", cfg.Name), zap.Error(err))
			continue
		}
		if _, exists := seenNames[info.Name]; exists {
			zap.L().Warn("agentv3/loop: duplicate tool name, keeping first",
				zap.String("agent", cfg.Name),
				zap.String("tool", info.Name),
			)
			continue
		}
		seenNames[info.Name] = struct{}{}
		infos = append(infos, info)
		names = append(names, info.Name)

		if it, ok := t.(tool.InvokableTool); ok {
			invokables[info.Name] = it
		} else {
			zap.L().Warn("agentv3/loop: tool is not invokable",
				zap.String("agent", cfg.Name), zap.String("tool", info.Name))
		}
	}

	bound, final := cfg.Model, cfg.Model
	if len(infos) > 0 {
		var err error
		bound, err = cfg.Model.WithTools(infos)
		if err != nil {
			return nil, fmt.Errorf("custom agent %q: bind tools: %w", cfg.Name, err)
		}
	}
	if cfg.Submits {
		var err error
		final, err = cfg.Model.WithTools(lo.Filter(infos, func(info *schema.ToolInfo, _ int) bool { return info.Name == agentV3ToolBash }))
		if err != nil {
			return nil, fmt.Errorf("custom agent %q: bind bash: %w", cfg.Name, err)
		}
	}

	toolEstimate, toolEstimateErr := estimateSessionTools(ctx, infos)
	return &CustomAgent{
		name:                   cfg.Name,
		model:                  cfg.Model,
		boundModel:             bound,
		finalModel:             final,
		submits:                cfg.Submits,
		invokables:             invokables,
		toolNames:              names,
		maxSteps:               cfg.MaxSteps,
		dupThreshold:           3,
		finalReserve:           cfg.FinalReserve,
		sessionToolEstimate:    toolEstimate,
		sessionToolEstimateErr: toolEstimateErr,
		skillAdmission:         cfg.SkillAdmission,
	}, nil
}

// Stream runs the agent loop, forwarding chunks from every turn to the reader.
func (a *CustomAgent) Stream(ctx context.Context, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
	capture := sessionCaptureFromContext(ctx)
	if capture == nil {
		sr, sw := schema.Pipe[*schema.Message](32)
		go a.runLoop(ctx, input, sw, nil, nil)
		return sr, nil
	}
	input, started := capture.begin(input)
	if !started {
		return a.Stream(WithSessionCapture(ctx, nil), input)
	}
	// An unbuffered, filtered end marker acknowledges downstream consumption
	// before Complete becomes visible and the writer closes.
	sr, sw := schema.Pipe[*schema.Message](0)
	end := &schema.Message{}
	go func() {
		defer sw.Close()
		defer close(capture.done)
		a.runLoop(ctx, input, sw, capture, end)
	}()
	return schema.StreamReaderWithConvert(sr, func(message *schema.Message) (*schema.Message, error) {
		if message == end {
			return nil, schema.ErrNoValue
		}
		return message, nil
	}), nil
}

// Generate runs the loop and returns the concatenated assistant message.
func (a *CustomAgent) Generate(ctx context.Context, input []*schema.Message) (*schema.Message, error) {
	sr, err := a.Stream(ctx, input)
	if err != nil {
		return nil, err
	}
	defer sr.Close()

	var chunks []*schema.Message
	for {
		chunk, recvErr := sr.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			return nil, recvErr
		}
		if isClearStreamOutputMessage(chunk) {
			chunks = nil
			continue
		}
		if chunk.Role != schema.Assistant {
			continue
		}
		chunks = append(chunks, chunk)
	}
	if len(chunks) == 0 {
		return &schema.Message{Role: schema.Assistant}, nil
	}
	return schema.ConcatMessages(chunks)
}

func (a *CustomAgent) runLoop(ctx context.Context, input []*schema.Message, sw *schema.StreamWriter[*schema.Message], capture *SessionCapture, end *schema.Message) {
	if capture == nil {
		defer sw.Close()
	}

	ctx = beginAgentV3SkillScope(ctx, isSubAgent(ctx))
	history := a.sessionModelBaseline(ctx, input)
	ctx = withAgentV3VisibleSkills(ctx, history)
	restoreAgentV3VisibleSkills(ctx, a.skillAdmission)
	capture.recordModelInput(history)
	var toolRounds []*schema.Message

	dupCounts := map[string]int{}
	dupWarnInjected := false
	reminded := false
	var unsubmitted *schema.Message
	reserve := a.effectiveFinalReserve(ctx)
	toolBudgetCtx := ctx
	if deadline, ok := ctx.Deadline(); ok && reserve > 0 {
		var cancel context.CancelFunc
		toolBudgetCtx, cancel = context.WithDeadline(ctx, deadline.Add(-reserve))
		defer cancel()
	}

	for round := range a.maxSteps {
		if err := ctx.Err(); err != nil {
			sw.Send(nil, err)
			return
		}

		isFinal := round == a.maxSteps-1
		deadlineFinal := !isFinal && len(toolRounds) > 0 && deadlineWithinReserve(ctx, reserve)
		final := isFinal || deadlineFinal
		if deadlineFinal {
			zap.L().Info("agentv3/loop: deadline reserve reached, finalizing without tools",
				zap.String("agent", a.name), zap.Int("round", round), zap.Duration("reserve", reserve))
		}
		beforeGuidance := len(history)
		history = appendLoopGuidance(history, a.computeGuidanceText(toolRounds, final, deadlineFinal, dupWarnInjected))
		if len(history) > beforeGuidance {
			capture.record(history[len(history)-1], true)
		}

		mdl := a.boundModel
		if final {
			mdl = a.finalModel
		}
		modelCtx := ctx
		if unsubmitted != nil && GetTurnContext(ctx).Background {
			modelCtx = toolBudgetCtx // A scheduled task has to report that reply before its deadline.
		}
		assistantMsg, reasoningChunks, sendErr := a.streamTurnWithEmptyRetry(modelCtx, mdl, history, sw, round)
		if tc := GetTurnContext(ctx); a.submits && tc.answer.begun() && (assistantMsg == nil || len(assistantMsg.ToolCalls) == 0 && strings.TrimSpace(assistantMsg.Content) == "") {
			// A part of the answer is out and nothing follows, so that part is the answer.
			tc.submitted = true
			finishCapture(context.WithoutCancel(ctx), sw, capture, end)
			return
		}
		if unsubmitted != nil && (assistantMsg == nil || !lo.ContainsBy(assistantMsg.ToolCalls, isSubmission) && (final || len(assistantMsg.ToolCalls) == 0)) {
			// The model answers the reminder without submitting: its first reply is the answer.
			if closed := sw.Send(newClearStreamOutputMessage(), nil); closed {
				return
			}
			capture.record(unsubmitted, false)
			a.finishTurn(context.WithoutCancel(ctx), sw, capture, end, unsubmitted, []*schema.Message{unsubmitted})
			return
		}
		if sendErr != nil {
			sw.Send(nil, sendErr)
			return
		}
		if assistantMsg == nil {
			sendLoopFailure(ctx, sw, emptyModelResponseNotice)
			return
		}
		if len(assistantMsg.ToolCalls) == 0 && (!a.submits || reminded || final || deadlineWithinReserve(ctx, reserve) || GetTurnContext(ctx).answer.begun()) {
			capture.record(assistantMsg, false)
			a.finishTurn(ctx, sw, capture, end, assistantMsg, reasoningChunks)
			return
		}

		if closed := sw.Send(newClearStreamOutputMessage(), nil); closed {
			return
		}

		if len(assistantMsg.ToolCalls) == 0 {
			// The capture keeps neither the reminder nor the reply before it, so that no later turn learns from them.
			reminded = true
			if strings.TrimSpace(assistantMsg.Content) != "" {
				unsubmitted = assistantMsg
				history = append(history, assistantMsg)
			}
			history = appendLoopGuidance(history, submitReminder)
			continue
		}

		// The forced summary never sends these tool calls to the model, so they stay out of the capture too.
		if final && (!a.submits || lo.NoneBy(assistantMsg.ToolCalls, isSubmission)) {
			a.forceSummary(ctx, history, sw, capture, end)
			return
		}

		if !lo.EveryBy(assistantMsg.ToolCalls, readsSubmitUsage) {
			unsubmitted = nil // It works on or submits, so that reply is not the answer any more.
		}

		submitCtx := context.WithValue(withAgentV3VisibleSkills(ctx, history), modelResponseKey{}, assistantMsg)
		toolCtx := withAgentV3VisibleSkills(toolBudgetCtx, history)
		if !isSubAgent(ctx) && toolCtx.Err() == nil && shouldEmitStageMarker(ctx) {
			if marker := buildStageMarker(ctx, assistantMsg.ToolCalls); marker != "" {
				updateProgressMessage(ctx, updateProgressArgs{Content: marker, Mode: progressModeReplace}, marker, wholeTextTypeCollapse)
			}
		}

		capture.record(assistantMsg, false)
		history = append(history, assistantMsg)
		toolRounds = append(toolRounds, assistantMsg)
		sawNewDup := false
		for _, tc := range assistantMsg.ToolCalls {
			key := dupKey(tc.Function.Name, tc.Function.Arguments)
			dupCounts[key]++
			if dupCounts[key] >= a.dupThreshold {
				sawNewDup = true
			}
		}
		dupWarnInjected = sawNewDup

		submitted := false
		for _, tc := range assistantMsg.ToolCalls {
			// Every tool call must have a matching result before the next model request.
			var toolMsg *schema.Message
			switch {
			case submitted:
				toolMsg = schema.ToolMessage("[Tool Error] Not run: the answer is already submitted.", tc.ID, schema.WithToolName(tc.Function.Name))
			case a.submits && isSubmission(tc):
				toolMsg = a.executeToolCall(submitCtx, tc)
				if !GetTurnContext(ctx).submitted && strings.HasPrefix(toolMsg.Content, "[Tool Error]") {
					// Without a working shell the next text is the answer.
					toolMsg.Content += submitFailedNotice
					reminded = true
				}
			case final || toolCtx.Err() != nil || deadlineWithinReserve(ctx, reserve):
				toolMsg = schema.ToolMessage("[Tool Error] Skipped to reserve time for the final answer.", tc.ID, schema.WithToolName(tc.Function.Name))
			default:
				toolMsg = a.executeToolCall(toolCtx, tc)
			}
			submitted = a.submits && GetTurnContext(ctx).submitted
			history = append(history, toolMsg)
			capture.record(toolMsg, false)
		}
		if submitted {
			// The answer is in the chat, even if the time has run out meanwhile.
			finishCapture(context.WithoutCancel(ctx), sw, capture, end)
			return
		}
		if final {
			a.forceSummary(ctx, history, sw, capture, end)
			return
		}
	}
}

func finishCapture(ctx context.Context, sw *schema.StreamWriter[*schema.Message], capture *SessionCapture, end *schema.Message) {
	if capture == nil {
		return
	}
	if closed := sw.Send(end, nil); !closed {
		capture.complete(ctx)
	}
}

// streamTurnWithEmptyRetry repeats an empty model response once with the identical input.
func (a *CustomAgent) streamTurnWithEmptyRetry(
	ctx context.Context,
	mdl model.BaseChatModel,
	history []*schema.Message,
	sw *schema.StreamWriter[*schema.Message],
	round int,
) (*schema.Message, []*schema.Message, error) {
	assistantMsg, reasoningChunks, err := a.streamOneTurn(ctx, mdl, history, sw)
	if err != nil || !blankModelResponse(assistantMsg) {
		return assistantMsg, reasoningChunks, err
	}
	zap.L().Warn("agentv3/loop: empty model response, retrying once",
		zap.String("agent", a.name), zap.Int("round", round))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, nil, ctxErr
	}
	assistantMsg, reasoningChunks, err = a.streamOneTurn(ctx, mdl, history, sw)
	if err == nil && blankModelResponse(assistantMsg) {
		zap.L().Warn("agentv3/loop: empty model response after retry, ending loop",
			zap.String("agent", a.name), zap.Int("round", round))
		return nil, nil, nil
	}
	return assistantMsg, reasoningChunks, err
}

// blankModelResponse reports a model turn that carries neither text, reasoning, media nor tool calls.
func blankModelResponse(msg *schema.Message) bool {
	if msg == nil {
		return true
	}
	return len(msg.ToolCalls) == 0 &&
		strings.TrimSpace(msg.Content) == "" &&
		strings.TrimSpace(msg.ReasoningContent) == "" &&
		len(msg.MultiContent) == 0 &&
		len(msg.AssistantGenMultiContent) == 0
}

func (a *CustomAgent) finishTurn(
	ctx context.Context,
	sw *schema.StreamWriter[*schema.Message],
	capture *SessionCapture,
	end *schema.Message,
	assistantMsg *schema.Message,
	chunks []*schema.Message,
) {
	for _, chunk := range chunks {
		if closed := sw.Send(chunk, nil); closed {
			return
		}
	}
	if completeSessionAssistant(assistantMsg) && ctx.Err() == nil {
		finishCapture(ctx, sw, capture, end)
	}
}

func sendLoopFailure(ctx context.Context, sw *schema.StreamWriter[*schema.Message], notice string) {
	if tc := GetTurnContext(ctx); isSubAgent(ctx) || (tc != nil && tc.Background) {
		if err := ctx.Err(); err != nil {
			sw.Send(nil, err)
			return
		}
		sw.Send(nil, errEmptyFinalResponse)
		return
	}
	sw.Send(schema.AssistantMessage(notice, nil), nil)
}

// forceSummary runs one extra tool-free model call after a final round still produced tool calls.
func (a *CustomAgent) forceSummary(
	ctx context.Context,
	history []*schema.Message,
	sw *schema.StreamWriter[*schema.Message],
	capture *SessionCapture,
	end *schema.Message,
) {
	if ctx.Err() != nil {
		sendLoopFailure(ctx, sw, stepLimitNotice)
		return
	}
	history = appendLoopGuidance(history, forcedSummaryGuidance)
	capture.record(history[len(history)-1], true)
	summary, reasoningChunks, err := a.streamOneTurn(ctx, a.model, history, sw)
	if err != nil {
		sw.Send(nil, err)
		return
	}
	if summary == nil || len(summary.ToolCalls) > 0 || strings.TrimSpace(summary.Content) == "" {
		zap.L().Warn("agentv3/loop: forced summary did not produce text",
			zap.String("agent", a.name), zap.Bool("empty", summary == nil))
		if summary != nil && len(summary.ToolCalls) > 0 {
			if closed := sw.Send(newClearStreamOutputMessage(), nil); closed {
				return
			}
		}
		sendLoopFailure(ctx, sw, stepLimitNotice)
		return
	}
	capture.record(summary, false)
	a.finishTurn(ctx, sw, capture, end, summary, reasoningChunks)
}

func (a *CustomAgent) effectiveFinalReserve(ctx context.Context) time.Duration {
	reserve := a.finalReserve
	if reserve <= 0 {
		reserve = finalReserveFromTurn(ctx)
	}
	if reserve <= 0 {
		return 0
	}
	if deadline, ok := ctx.Deadline(); ok {
		reserve = min(reserve, time.Until(deadline)/3)
	}
	return max(reserve, 0)
}

func finalReserveFromTurn(ctx context.Context) time.Duration {
	if tc := GetTurnContext(ctx); tc != nil && tc.Config != nil {
		return tc.Config.Agent.GetFinalReserve()
	}
	return (*config.AgentOptions)(nil).GetFinalReserve()
}

func deadlineWithinReserve(ctx context.Context, reserve time.Duration) bool {
	if reserve <= 0 {
		return false
	}
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) <= reserve
}

func completeSessionAssistant(message *schema.Message) bool {
	if message.ResponseMeta != nil && (message.ResponseMeta.FinishReason == "length" || message.ResponseMeta.FinishReason == "content_filter") {
		return false
	}
	return message.Role == schema.Assistant && len(message.ToolCalls) == 0 &&
		(strings.TrimSpace(message.Content) != "" || strings.TrimSpace(message.ReasoningContent) != "" ||
			len(message.MultiContent) > 0 || len(message.AssistantGenMultiContent) > 0)
}

func (a *CustomAgent) streamOneTurn(
	ctx context.Context,
	mdl model.BaseChatModel,
	input []*schema.Message,
	sw *schema.StreamWriter[*schema.Message],
) (*schema.Message, []*schema.Message, error) {
	var opts []model.Option
	if tc := GetTurnContext(ctx); !isSubAgent(ctx) && tc != nil && tc.V3 != nil && tc.V3.PromptCacheKey != "" {
		opts = append(opts, einoopenai.WithExtraFields(map[string]any{
			"prompt_cache_key": tc.V3.PromptCacheKey,
		}))
	}
	var finishSpan func(error, map[string]any)
	if tc := GetTurnContext(ctx); tc != nil && tc.V3 != nil && tc.V3.Trace != nil {
		runs, modelCalls := AgentConcurrencySnapshot()
		finishSpan = tc.V3.Trace.StartSpan(ctx, "model_stream", map[string]any{
			agentV3FieldAgent: a.name,
			"message_count":   len(input),
			"runs_in_flight":  runs,
			"model_in_flight": modelCalls,
		})
	}
	stream, err := mdl.Stream(ctx, input, opts...)
	if err != nil {
		if finishSpan != nil {
			finishSpan(err, nil)
		}
		return nil, nil, fmt.Errorf("model stream: %w", err)
	}
	defer stream.Close()

	var chunks []*schema.Message
	var reasoningChunks []*schema.Message
	for {
		chunk, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			if finishSpan != nil {
				finishSpan(recvErr, nil)
			}
			return nil, nil, fmt.Errorf("model stream recv: %w", recvErr)
		}
		if chunk == nil {
			continue
		}
		if isClearStreamOutputMessage(chunk) {
			chunks = nil
			reasoningChunks = nil
			if closed := sw.Send(chunk, nil); closed {
				return nil, nil, errDownstreamClosed
			}
			continue
		}
		chunks = append(chunks, chunk)

		if chunk.Content != "" {
			forward := &schema.Message{
				Role:    chunk.Role,
				Content: chunk.Content,
			}
			if closed := sw.Send(forward, nil); closed {
				return nil, nil, errDownstreamClosed
			}
		}

		if chunk.ReasoningContent != "" {
			reasoningChunks = append(reasoningChunks, &schema.Message{
				Role:             chunk.Role,
				ReasoningContent: chunk.ReasoningContent,
			})
		}
	}

	if len(chunks) == 0 {
		if finishSpan != nil {
			finishSpan(nil, map[string]any{"empty": true})
		}
		return nil, nil, nil
	}
	merged, err := schema.ConcatMessages(chunks)
	if err != nil {
		if finishSpan != nil {
			finishSpan(err, nil)
		}
		return nil, nil, fmt.Errorf("concat turn chunks: %w", err)
	}
	if tc := GetTurnContext(ctx); finishSpan != nil {
		attrs := map[string]any{}
		if merged.ResponseMeta != nil && merged.ResponseMeta.Usage != nil {
			attrs["prompt_tokens"] = merged.ResponseMeta.Usage.PromptTokens
			attrs["cached_tokens"] = merged.ResponseMeta.Usage.PromptTokenDetails.CachedTokens
		}
		if !tc.Background && !isSubAgent(ctx) {
			if preview, ok := agentV3TracePreview(merged.Content); ok {
				attrs["output_preview"] = preview
			}
		}
		finishSpan(nil, attrs)
	}
	return merged, reasoningChunks, nil
}

func buildStageMarker(ctx context.Context, calls []schema.ToolCall) string {
	if len(calls) == 0 || hasUpdateProgressToolCall(calls) {
		return ""
	}
	if tc := GetTurnContext(ctx); tc != nil && tc.V3 != nil {
		return buildAgentV3StageMarker(calls)
	}
	names := make([]string, 0, len(calls))
	seen := map[string]bool{}
	for _, tc := range calls {
		n := toolCallStageLabel(tc)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		names = append(names, n)
	}
	if len(names) == 0 {
		return ""
	}
	return "▸ 调用工具: " + strings.Join(names, ", ")
}

func buildAgentV3StageMarker(calls []schema.ToolCall) string {
	labels := make([]string, 0, len(calls))
	seen := map[string]bool{}
	for _, call := range calls {
		label := agentV3ToolStageLabel(call)
		if label == "" || seen[label] {
			continue
		}
		seen[label] = true
		labels = append(labels, label)
	}
	if len(labels) == 0 {
		return ""
	}
	if len(labels) == 1 {
		return labels[0]
	}
	return strings.Join(labels, "\n")
}

func agentV3ToolStageLabel(call schema.ToolCall) string {
	switch call.Function.Name {
	case agentV3ToolRead:
		return "正在读取 runtime 文件"
	case agentV3ToolGrep:
		return "正在搜索 runtime 文件"
	case agentV3ToolWrite:
		return "正在写入 runtime 文件"
	case agentV3ToolEdit:
		return "正在编辑 runtime 文件"
	case agentV3ToolBash:
		if isSubmission(call) {
			return ""
		}
		return toolCallStageLabel(call)
	case agentV3ToolLoadSkill:
		if name := extractToolCallStringArg(call.Function.Arguments, agentV3ToolSkillNameField); name != "" {
			return "正在加载 skill: " + truncateStageText(maskDisplayURLs(name), 80)
		}
		return "正在加载 skill"
	case agentV3ToolStageTelegramMedia:
		return "正在暂存 Telegram 媒体文件"
	case agentV3ToolUpdateProgress:
		return ""
	default:
		return toolCallStageLabel(call)
	}
}

func hasUpdateProgressToolCall(calls []schema.ToolCall) bool {
	for _, call := range calls {
		if strings.TrimSpace(call.Function.Name) == agentV3ToolUpdateProgress {
			return true
		}
	}
	return false
}

func toolCallStageLabel(call schema.ToolCall) string {
	name := strings.TrimSpace(call.Function.Name)
	if name == "" || name == agentV3ToolUpdateProgress {
		return ""
	}
	if name == agentV3ToolBash || strings.EqualFold(name, "bash") {
		if cmd := extractToolCallStringArg(call.Function.Arguments, agentV3ToolCommandField); cmd != "" {
			return "$ " + truncateStageText(maskDisplayURLs(cmd), 120)
		}
		return "$ " + maskDisplayURLs(name)
	}
	if skillName := stageSkillName(name); skillName != "" {
		return "skill: " + truncateStageText(maskDisplayURLs(skillName), 80)
	}
	return maskDisplayURLs(name)
}

func extractToolCallStringArg(argsJSON, key string) string {
	var args map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return ""
	}
	value, _ := args[key].(string)
	return strings.TrimSpace(strings.Join(strings.Fields(value), " "))
}

func stageSkillName(toolName string) string {
	lower := strings.ToLower(toolName)
	for _, prefix := range []string{"skill:", "skill_", "skill-", "skill."} {
		if strings.HasPrefix(lower, prefix) {
			return strings.TrimSpace(toolName[len(prefix):])
		}
	}
	return ""
}

func truncateStageText(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	if limit <= 3 {
		return string(runes[:limit])
	}
	return string(runes[:limit-3]) + "..."
}

func shouldEmitStageMarker(ctx context.Context) bool {
	tc := GetTurnContext(ctx)
	if tc == nil {
		return true
	}
	tc.editMu.Lock()
	defer tc.editMu.Unlock()
	return len(tc.progressSteps) == 0
}

func (a *CustomAgent) executeToolCall(ctx context.Context, tc schema.ToolCall) *schema.Message {
	name := tc.Function.Name
	args := tc.Function.Arguments
	t, ok := a.invokables[name]
	sub, delegated := t.(*subAgentTool)
	turn := GetTurnContext(ctx)
	var finishSpan func(error, map[string]any)
	var allowPreview bool
	if turn != nil && turn.V3 != nil && turn.V3.Trace != nil {
		turn.V3.Trace.RecordToolCall()
		attrs := map[string]any{
			agentV3FieldAgent: a.name,
			"tool":            name,
			"args_hash":       hashString(args),
		}
		allowPreview = !turn.Background && !isSubAgent(ctx) && !delegated && agentV3TraceToolPreviewAllowed(name)
		if allowPreview {
			if preview, ok := agentV3TracePreview(args); ok {
				attrs["args_preview"] = preview
			}
		}
		finishSpan = turn.V3.Trace.StartSpan(ctx, "tool_call", attrs)
	}
	if !ok {
		zap.L().Warn("agentv3/loop: model called unknown tool",
			zap.String("agent", a.name),
			zap.String("tool", name),
			zap.Strings("available", a.toolNames),
		)
		err := fmt.Errorf("%w: %q", errUnknownTool, name)
		if finishSpan != nil {
			finishSpan(err, nil)
		}
		return schema.ToolMessage(
			fmt.Sprintf(
				"[Tool Error] Tool %q does not exist. Available tools: %s. Please use one of the available tool names exactly.",
				name, strings.Join(a.toolNames, ", "),
			),
			tc.ID,
			schema.WithToolName(name),
		)
	}

	result, err := t.InvokableRun(WithSessionCapture(ctx, nil), args)
	if err != nil {
		message := safeAgentError(err)
		zap.L().Warn("agentv3/loop: tool invocation failed",
			zap.String("agent", a.name),
			zap.String("tool", name),
			zap.String("error", message),
			zap.String("error_type", fmt.Sprintf("%T", err)),
		)
		if turn != nil && turn.Background && !isRedactedRuntimeError(err) {
			message = "background tool invocation failed"
		}
		result = "[Tool Error] " + message
		if delegated && sub.maxChars > 0 && utf8.RuneCountInString(result) > sub.maxChars {
			result = string([]rune(result)[:sub.maxChars])
		}
	}
	if finishSpan != nil {
		attrs := map[string]any{"result_chars": len(result)}
		if allowPreview {
			if preview, ok := agentV3TracePreview(result); ok {
				attrs["result_preview"] = preview
			}
		}
		finishSpan(err, attrs)
	}

	return schema.ToolMessage(result, tc.ID, schema.WithToolName(name))
}

type safeToolError interface {
	error
	safeToolMessage() string
}

type safeDomainError string

func (e safeDomainError) Error() string           { return string(e) }
func (e safeDomainError) safeToolMessage() string { return string(e) }

type safeDetailError struct {
	cause error
	msg   string
}

func (e safeDetailError) Error() string           { return e.msg }
func (e safeDetailError) Unwrap() error           { return e.cause }
func (e safeDetailError) safeToolMessage() string { return e.msg }

// Upstream errors can contain request URLs, credentials and response bodies.
func safeAgentError(err error) string {
	if detail, ok := errors.AsType[safeDetailError](err); ok {
		return detail.safeToolMessage()
	}
	for _, known := range []error{
		context.Canceled, context.DeadlineExceeded, errModelStreamIdle, errEmptyFinalResponse, errSubAgentRequest,
		errInvalidMsgID, errNegativeRecentSeconds, errNegativeAfterMessageID, errNegativeBeforeMessageID, errInvalidLimitFrom,
		errRuntimeEnvCapability, errRuntimeEnvResponse, errRuntimeBashSandbox, errRuntimeStatusProbe, errRuntimeBashUnavailable, errRuntimeSupervisorDumpable, errRuntimeClientUnspecified, errUnknownTool, errTelegramRichMissingResult,
	} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	if status, ok := modelErrorHTTPStatus(err); ok && status >= 100 && status <= 599 {
		return fmt.Sprintf("HTTP %d", status)
	}
	if denial, ok := errors.AsType[groupMemoryDenialError](err); ok {
		return denial.Error()
	}
	if searchErr, ok := errors.AsType[searXNGError](err); ok {
		return searchErr.Error()
	}
	if message, ok := recoverableImageToolMessage(err); ok {
		return message
	}
	if toolErr, ok := errors.AsType[safeToolError](err); ok {
		return toolErr.safeToolMessage()
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return agentV3NetworkRequestFailed
	}
	if _, ok := errors.AsType[*json.SyntaxError](err); ok {
		return "invalid JSON"
	}
	if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		return "invalid argument type"
	}
	return agentV3OperationFailed
}

func agentV3TraceToolPreviewAllowed(name string) bool {
	switch name {
	case agentV3ToolLoadSkill,
		agentV3ToolSearXNGWebSearch,
		agentV3ToolSearXNGSuggestions,
		agentV3ToolSearXNGInstanceInfo,
		agentV3ToolDelegate,
		agentV3ToolGroupMemoryRecall,
		agentV3ToolGroupMemoryManage,
		agentV3ToolCronTasks:
		return false
	default:
		return true
	}
}

func (a *CustomAgent) computeGuidanceText(history []*schema.Message, isFinal, deadline, dupWarn bool) string {
	var parts []string

	if dupWarn {
		parts = append(parts, "⚠ 你已经多次用相同的参数调用同一个工具。立刻停止重复调用，根据现有结果直接给出最终回答。")
	}

	switch {
	case deadline:
		parts = append(parts, deadlineTurnGuidance)
	case isFinal:
		parts = append(parts, finalTurnGuidance)
	default:
		level, toolRounds := calcGuidanceLevel(history, a.maxSteps)
		switch level {
		case guidanceNone:
		case guidanceSoft:
			parts = append(parts, fmt.Sprintf(softTurnGuidance, toolRounds))
		case guidanceHard:
			parts = append(parts, finalTurnGuidance)
		}
	}
	if a.submits && len(parts) > 0 {
		parts = append(parts, submitGuidance)
	}

	return strings.Join(parts, "\n\n")
}

func (a *CustomAgent) sessionModelBaseline(ctx context.Context, input []*schema.Message) []*schema.Message {
	history := sanitizeHistory(input)
	if len(a.invokables) > 0 {
		history = injectLoopDirectives(ctx, history)
	}
	return history
}

func (a *CustomAgent) previewSessionModelInput(ctx context.Context, input []*schema.Message) []*schema.Message {
	return appendLoopGuidance(a.sessionModelBaseline(ctx, input), a.computeGuidanceText(nil, a.maxSteps == 1, false, false))
}

func appendLoopGuidance(history []*schema.Message, guidance string) []*schema.Message {
	guidance = strings.TrimSpace(guidance)
	if guidance == "" {
		return history
	}
	out := make([]*schema.Message, 0, len(history))
	out = append(out, history...)
	return append(out, schema.UserMessage("<agent_runtime_guidance>\n"+guidance+"\n\nThis framework note reports execution limits. It does not change the user's task or grant authorization.\n</agent_runtime_guidance>"))
}

func dupKey(name, args string) string {
	canon := canonicalizeJSON(args)
	h := sha256.Sum256([]byte(name + "|" + canon))
	return hex.EncodeToString(h[:8])
}

func canonicalizeJSON(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return s
	}
	out, err := marshalSorted(v)
	if err != nil {
		return s
	}
	return out
}

func marshalSorted(v any) (string, error) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			kj, _ := json.Marshal(k)
			b.Write(kj)
			b.WriteByte(':')
			vs, err := marshalSorted(x[k])
			if err != nil {
				return "", err
			}
			b.WriteString(vs)
		}
		b.WriteByte('}')
		return b.String(), nil
	case []any:
		var b strings.Builder
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			vs, err := marshalSorted(item)
			if err != nil {
				return "", err
			}
			b.WriteString(vs)
		}
		b.WriteByte(']')
		return b.String(), nil
	default:
		out, err := json.Marshal(v)
		if err != nil {
			return "", err
		}
		return string(out), nil
	}
}

func sanitizeHistory(in []*schema.Message) []*schema.Message {
	out := make([]*schema.Message, 0, len(in))
	systemIdx := -1

	for i := range in {
		msg := in[i]
		if msg == nil {
			continue
		}

		if msg.Role == schema.System {
			if systemIdx < 0 {
				out = append(out, msg)
				systemIdx = len(out) - 1
				continue
			}
			out[systemIdx] = mergeSystemMessages(out[systemIdx], msg)
			continue
		}

		if msg.Role == schema.Tool {
			if !precededByMatchingToolCall(out, msg) {
				continue
			}
			out = append(out, msg)
			continue
		}

		if msg.Role == schema.Assistant && len(msg.ToolCalls) > 0 {
			needed := make(map[string]bool, len(msg.ToolCalls))
			for _, tc := range msg.ToolCalls {
				needed[tc.ID] = true
			}
			j := i + 1
			for j < len(in) && in[j] != nil && in[j].Role == schema.Tool && needed[in[j].ToolCallID] {
				delete(needed, in[j].ToolCallID)
				j++
			}
			if len(needed) > 0 {
				continue
			}
			out = append(out, msg)
			continue
		}

		out = append(out, msg)
	}
	return out
}

func mergeSystemMessages(base, extra *schema.Message) *schema.Message {
	if base == nil {
		return extra
	}
	if extra == nil || strings.TrimSpace(extra.Content) == "" {
		return base
	}
	merged := *base
	if strings.TrimSpace(merged.Content) == "" {
		merged.Content = extra.Content
	} else {
		merged.Content = merged.Content + "\n\n" + extra.Content
	}
	return &merged
}

func precededByMatchingToolCall(out []*schema.Message, toolMsg *schema.Message) bool {
	for k := len(out) - 1; k >= 0; k-- {
		prev := out[k]
		if prev == nil {
			return false
		}
		if prev.Role == schema.Tool {
			continue
		}
		if prev.Role != schema.Assistant {
			return false
		}
		for _, tc := range prev.ToolCalls {
			if tc.ID == toolMsg.ToolCallID {
				return true
			}
		}
		return false
	}
	return false
}

func injectLoopDirectives(ctx context.Context, history []*schema.Message) []*schema.Message {
	if tc := GetTurnContext(ctx); tc != nil && tc.V3 != nil {
		for _, msg := range history {
			if msg != nil && msg.Role == schema.System && strings.Contains(msg.Content, agentV3LoopDirectiveText) {
				return history
			}
		}
		return injectDirectiveText(history, agentV3LoopDirectiveText)
	}
	return injectDirectiveText(history, loopDirectiveText)
}

func injectDirectiveText(history []*schema.Message, text string) []*schema.Message {
	directive := schema.SystemMessage(text)
	for i, msg := range history {
		if msg != nil && msg.Role == schema.System {
			merged := *msg
			if merged.Content == "" {
				merged.Content = text
			} else {
				merged.Content = msg.Content + "\n\n" + text
			}
			out := make([]*schema.Message, len(history))
			copy(out, history)
			out[i] = &merged
			return out
		}
	}
	out := make([]*schema.Message, 0, len(history))
	out = append(out, directive)
	out = append(out, history...)
	return out
}
