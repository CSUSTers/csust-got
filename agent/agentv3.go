package agentv3

import (
	"context"
	"csust-got/config"
	"csust-got/util"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/cloudwego/eino/schema"
	"go.uber.org/zap"
	tb "gopkg.in/telebot.v4"
)

var errNoCompiledConfig = errors.New("no compiled config found")
var streamAgentV3 = (*CustomAgent).Stream

// compiledAgents stores pre-compiled agent configurations, keyed by agent name.
var (
	compiledAgents   sync.Map // map[string]*CompiledAgent
	agentResourcesMu sync.Mutex
)

// Init compiles all enabled agent configurations at startup.
// Must be called after config is loaded and before bot starts.
func Init(ctx context.Context) error {
	agentResourcesMu.Lock()
	defer agentResourcesMu.Unlock()
	closeAgentV3SessionService()
	initAgentV3TraceWriter()
	if config.BotConfig != nil && config.BotConfig.Agents != nil {
		for _, cfg := range *config.BotConfig.Agents {
			if cfg != nil {
				if err := cfg.Session.Validate(); err != nil {
					return fmt.Errorf("agentv3: agent session configuration: %w", err)
				}
			}
		}
	}
	if config.BotConfig != nil && config.BotConfig.AgentV3 != nil {
		if err := config.BotConfig.AgentV3.Session.Validate(); err != nil {
			return fmt.Errorf("agentv3: session configuration: %w", err)
		}
	}
	if err := validateCronStartup(); err != nil {
		return err
	}
	var startup *agentV3StartupSkillSnapshots
	if hasEnabledAgent() {
		if err := validateAgentV3StartupConfig(); err != nil {
			return err
		}
		var err error
		startup, err = loadAgentV3StartupSkillSnapshots(ctx, config.BotConfig.AgentV3, nil)
		if err != nil {
			return fmt.Errorf("agentv3: load agent v3 startup skills: %w", err)
		}
	}

	if config.BotConfig == nil || config.BotConfig.Agents == nil || len(*config.BotConfig.Agents) == 0 {
		return initAgentV3SessionService(ctx)
	}

	for _, agentConfig := range *config.BotConfig.Agents {
		if !agentConfig.IsAgentV3Enabled() {
			continue
		}

		compiled, err := CompileAgent(ctx, agentConfig, startup)
		if err != nil {
			return fmt.Errorf("agentv3: compile agent %q: %w", agentConfig.Name, err)
		}

		compiledAgents.Store(agentConfig.Name, compiled)
		zap.L().Info("agentv3: compiled agent config",
			zap.String("name", agentConfig.Name),
		)
	}

	tokenUsageSaves.Store(newInflightTurns())
	initCronService()
	return initAgentV3SessionService(ctx)
}

func validateAgentV3StartupConfig() error {
	if config.BotConfig == nil || config.BotConfig.AgentV3 == nil || config.BotConfig.Agents == nil {
		return nil
	}

	var runtimeChecked bool
	var needsSoul bool
	cronRunner := config.BotConfig.AgentV3.CronConfig().RunnerAgent
	for _, agentConfig := range *config.BotConfig.Agents {
		if !agentConfig.IsAgentV3Enabled() {
			continue
		}

		if !runtimeChecked {
			runtimeCfg := *config.BotConfig.AgentV3
			runtimeCfg.Skills.Root = ""
			if err := validateAgentV3RuntimeConfig(&runtimeCfg); err != nil {
				return fmt.Errorf("agentv3: agent %q cannot use runtime: %w", agentConfig.Name, err)
			}
			if config.BotConfig.AgentV3.Skills.BuiltinInjectionEnabled() {
				if err := config.BotConfig.AgentV3.ValidateSearXNG(); err != nil {
					return fmt.Errorf("agentv3: agent %q has invalid SearXNG config: %w", agentConfig.Name, err)
				}
			}
			runtimeChecked = true
		}
		if agentConfig.ShouldUseSoul(cronRunner != "" && agentConfig.Name == cronRunner) {
			needsSoul = true
		}
	}
	if needsSoul {
		if soulPath := strings.TrimSpace(config.BotConfig.AgentV3.SoulPath); soulPath != "" {
			if _, err := readAgentV3SoulFile(soulPath); err != nil {
				return fmt.Errorf("agentv3: %w", err)
			}
		}
	}

	return nil
}

func hasEnabledAgent() bool {
	if config.BotConfig == nil || config.BotConfig.Agents == nil {
		return false
	}
	for _, agentConfig := range *config.BotConfig.Agents {
		if agentConfig.IsAgentV3Enabled() {
			return true
		}
	}
	return false
}

// HasCompiledAgent reports whether a compiled agent config exists for the given name.
func HasCompiledAgent(name string) bool {
	_, ok := compiledAgents.Load(name)
	return ok
}

// Close shuts down all agent resources.
func Close() {
	agentResourcesMu.Lock()
	defer agentResourcesMu.Unlock()
	if s := cronService.Swap(nil); s != nil {
		s.stop()
	}
	closeAgentV3TraceWriter(context.Background())
	closeAgentV3SessionService()
	closeTokenUsageSaves()
	closeTelegramPhotoDownloaders()
	closeSharedBotHTTPTransport()
}

// Chat is the main handler function for agent v3.
func Chat(tbCtx tb.Context, agentConfig *config.AgentConfig, trigger *config.AgentTrigger) error {
	// Look up the pre-compiled agent.
	val, ok := compiledAgents.Load(agentConfig.Name)
	if !ok {
		return fmt.Errorf("agentv3: %w for %q", errNoCompiledConfig, agentConfig.Name)
	}
	compiled := val.(*CompiledAgent)
	if !BeginInflightTurn() {
		zap.L().Debug("agentv3: shutting down, dropping turn", zap.String("agent", agentConfig.Name))
		return nil
	}
	defer EndInflightTurn()

	msg := tbCtx.Message()
	if msg == nil {
		return nil
	}

	// Run filters
	if !ProcessFilters(tbCtx, agentConfig) {
		return nil
	}

	// Extract user input
	input := extractInput(msg)
	if input == "" {
		return nil
	}

	runLimiter := limiters.run()
	if !runLimiter.tryAcquire() {
		zap.L().Warn("agentv3: run limit reached, rejecting turn",
			zap.String("agent", agentConfig.Name),
			zap.Int64("chat_id", msg.Chat.ID),
			zap.Int64("runs_in_flight", runLimiter.current()),
		)
		return tbCtx.Reply(configuredConcurrency().GetBusyMessage())
	}
	defer runLimiter.release()

	// Create turn context
	ctx, cancel := context.WithTimeout(context.Background(), agentConfig.GetTimeout())
	defer cancel()

	bot, _ := tbCtx.Bot().(*tb.Bot)
	var botUser *tb.User
	if bot != nil {
		botUser = bot.Me
	}
	tc := &TurnContext{
		Bot:     bot,
		Message: msg,
		ChatID:  msg.Chat.ID,
		Config:  agentConfig,
		Trigger: trigger,
		BotUser: botUser,
	}
	ctx = WithTurnContext(ctx, tc)
	setupAgentV3SessionTurn(tc)
	defer closeAgentV3SessionTurn(tc)
	if tc.Session != nil && tc.Session.capture != nil {
		ctx = WithSessionCapture(ctx, tc.Session.capture)
	}

	messages, err := prepareAgentV3Turn(ctx, compiled, tc, nil)
	if err != nil {
		if tc.V3 != nil && tc.V3.Trace != nil {
			tc.V3.Trace.SetError(err)
			tc.V3.Trace.Finish(ctx, tc.V3.Scope)
		}
		zap.L().Error("agentv3: failed to build agent v3 messages", zap.Error(err))
		return sendAgentErrorMessage(tbCtx, tc, agentConfig, err)
	}
	defer tc.V3.Trace.Finish(ctx, tc.V3.Scope)
	zap.L().Info("agentv3: agent v3 turn started",
		zap.String("run_id", tc.RunID),
		zap.String("agent", agentConfig.Name),
		zap.Int64("chat_id", tc.ChatID),
	)

	// Send typing indicator
	if api := tbCtx.Bot(); api != nil {
		_ = api.Notify(tbCtx.Chat(), tb.Typing)
	}

	if ps := agentConfig.Format.ProgressSummary; ps != nil && ps.Enable {
		ph := agentConfig.PlaceHolder
		if ph == "" {
			ph = "..."
		}
		placeholderMsg, phErr := util.SendReplyWithError(tbCtx.Chat(), ph, msg)
		if phErr != nil {
			zap.L().Warn("agentv3: failed to send progress placeholder", zap.Error(phErr))
		} else {
			RecordProcessMessage(tc.Bot, placeholderMsg, msg)
			tc.SetProgressMsg(placeholderMsg)
		}
	}
	// Execute agent
	if agentConfig.Format.StreamOutput && !compiled.Agent.submits {
		return handleStreaming(ctx, tbCtx, compiled, messages, agentConfig)
	}
	return handleNonStreaming(ctx, tbCtx, compiled, messages, agentConfig)
}

func loadAgentHistory(tc *TurnContext) (*RichHistory, error) {
	if tc == nil || tc.Config == nil {
		return &RichHistory{}, nil
	}
	if tc.Config.UsesReplyChain() {
		return &RichHistory{}, nil
	}
	return LoadHistory(agentV3RenderContext(tc), tc.Message, tc.Config.MessageContext)
}

// handleStreaming processes the agent response with streaming output.
func handleStreaming(
	ctx context.Context,
	tbCtx tb.Context,
	compiled *CompiledAgent,
	messages []*schema.Message,
	chatCfg *config.AgentConfig,
) error {
	tc := GetTurnContext(ctx)
	reader, err := streamAgentV3(compiled.Agent, ctx, messages)
	if err != nil {
		if rejectAgentV3SessionContext(tc, err) {
			zap.L().Warn("agentv3: provider context limit exceeded")
			return sendAgentErrorMessage(tbCtx, tc, chatCfg, err)
		}
		if tc != nil && tc.V3 != nil && tc.V3.Trace != nil {
			tc.V3.Trace.SetError(err)
		}
		zap.L().Error("agentv3: agent stream failed", zap.Error(err))
		return sendAgentErrorMessage(tbCtx, tc, chatCfg, err)
	}
	defer reader.Close()

	delivery, streamErr := streamToTelegramWithDelivery(ctx, tbCtx, reader, &chatCfg.Format, tc.GetProgressMsg())
	response, sentMsg := delivery.response, delivery.sent
	if streamErr != nil {
		if rejectAgentV3SessionContext(tc, streamErr) {
			zap.L().Warn("agentv3: provider context limit exceeded")
			if response == "" {
				return sendAgentErrorMessage(tbCtx, tc, chatCfg, streamErr)
			}
			return agentV3ContextLimitError{cause: streamErr}
		}
		if tc != nil && tc.V3 != nil && tc.V3.Trace != nil {
			tc.V3.Trace.SetError(streamErr)
		}
		zap.L().Error("agentv3: streaming failed", zap.Error(streamErr))
		if response == "" {
			return sendAgentErrorMessage(tbCtx, tc, chatCfg, streamErr)
		}
		return streamErr
	}
	visible := commitAgentV3Delivery(tc, delivery, response)
	if response != "" && sentMsg != nil {
		saveAgentV3Delivery(ctx, tbCtx, tc, delivery.deliveredAll, sentMsg, visible)
	}

	return streamErr
}

// handleNonStreaming processes the agent response without streaming.
func handleNonStreaming(
	ctx context.Context,
	tbCtx tb.Context,
	compiled *CompiledAgent,
	messages []*schema.Message,
	chatCfg *config.AgentConfig,
) error {
	tc := GetTurnContext(ctx)
	result, err := compiled.Agent.Generate(ctx, messages)
	if err != nil {
		if rejectAgentV3SessionContext(tc, err) {
			zap.L().Warn("agentv3: provider context limit exceeded")
			return sendAgentErrorMessage(tbCtx, tc, chatCfg, err)
		}
		if tc != nil && tc.V3 != nil && tc.V3.Trace != nil {
			tc.V3.Trace.SetError(err)
		}
		zap.L().Error("agentv3: agent generate failed", zap.Error(err))
		return sendAgentErrorMessage(tbCtx, tc, chatCfg, err)
	}
	if !tc.submitted {
		parts := splitOutputWithReason(result.Content, result.ReasoningContent, &chatCfg.Format)
		sent, sendErr := sendTelegramAnswer(ctx, tbCtx.Bot(), tbCtx.Message(), parts, &chatCfg.Format)
		if sendErr != nil {
			if tc.V3 != nil && tc.V3.Trace != nil {
				tc.V3.Trace.SetError(sendErr)
			}
			zap.L().Error("agentv3: failed to send response", zap.Error(sendErr))
			return sendAgentErrorMessage(tbCtx, tc, chatCfg, sendErr)
		}
		tc.answer.add(sent)
	}

	visible := commitAgentV3Delivery(tc, tc.answer, tc.answer.response)
	if tc.answer.sent != nil {
		saveAgentV3Delivery(ctx, tbCtx, tc, tc.answer.deliveredAll, tc.answer.sent, visible)
	}
	if status := tc.GetProgressMsg(); status != nil {
		util.DeleteMessage(status)
	}
	return nil
}

// commitAgentV3Delivery publishes the session turn and returns the text the user actually saw.
// A partially delivered reply keeps its archive append-only: a note after the final answer
// tells later turns which chunks were visible.
func commitAgentV3Delivery(tc *TurnContext, delivery telegramResponseResult, response string) string {
	if partial := delivery.partial; partial != nil {
		response = partial.visible
		if tc != nil && tc.Session != nil {
			tc.Session.capture.AppendNote(schema.AssistantMessage(agentV3PartialDeliveryNote(partial), nil))
		}
	}
	delivered := agentV3DeliveredMessages(delivery.deliveredAll, delivery.delivered)
	if len(delivered) > 0 {
		delivered = append(slices.Clone(delivered), tc.botCmdDeliveredMedia()...)
	}
	commitAgentV3Session(tc, delivered)
	return response
}

func agentV3PartialDeliveryNote(partial *telegramPartialDelivery) string {
	return fmt.Sprintf("<delivery_note>回答共 %d 段，仅前 %d 段成功发送；用户只看到了前 %d 段。</delivery_note>", partial.total, partial.sent, partial.sent)
}

// saveAgentV3Delivery stores the delivered reply after Telegram accepted it. The turn context
// may already be expired by then, so persistence runs on its own deadline. Multi-chunk replies
// cache every chunk with the text Telegram returned for it.
func saveAgentV3Delivery(ctx context.Context, tbCtx tb.Context, tc *TurnContext, delivered []*tb.Message, sent *tb.Message, response string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentV3SessionCommitTimeout)
	defer cancel()
	if len(delivered) > 1 {
		for _, msg := range delivered {
			_ = SaveResponse(msg, tbCtx.Message())
		}
	} else {
		sent.Text = response
		_ = SaveResponse(sent, tbCtx.Message())
	}
	for _, msg := range tc.botCmdDeliveredMedia() {
		_ = SaveResponse(msg, tbCtx.Message())
	}
	if err := saveAgentV3TurnPair(ctx, tc, extractInput(tbCtx.Message()), response, sent.ID); err != nil {
		if tc != nil && tc.V3 != nil && tc.V3.Trace != nil {
			tc.V3.Trace.SetError(err)
		}
		zap.L().Warn("agentv3: failed to save agent v3 turn", zap.Error(err))
	}
}

func sendAgentErrorMessage(tbCtx tb.Context, tc *TurnContext, chatCfg *config.AgentConfig, err error) error {
	msg := friendlyAgentErrorMessage(err)
	if msg == "" && chatCfg != nil {
		msg = chatCfg.GetErrorMessage()
	}
	if msg == "" {
		msg = "抱歉，处理请求时发生错误。"
	}
	if tc != nil {
		tc.finalized.Store(true)
		tc.editMu.Lock()
		placeholder := tc.progressMsg
		tc.progressMsg = nil
		tc.editMu.Unlock()
		if placeholder != nil && placeholder.Chat != nil {
			if bot := tbCtx.Bot(); bot != nil {
				if _, editErr := bot.Edit(placeholder, msg, &tb.SendOptions{ParseMode: tb.ModeDefault}); editErr == nil {
					return nil
				}
				if delErr := bot.Delete(placeholder); delErr != nil {
					zap.L().Debug("agentv3: failed to delete progress placeholder on error", zap.Error(delErr))
				}
			}
		}
	}
	return tbCtx.Reply(msg)
}

func friendlyAgentErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	if msg, ok := recoverableImageToolMessage(err); ok {
		return msg
	}
	return ""
}
