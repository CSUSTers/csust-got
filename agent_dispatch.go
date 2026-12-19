package main

import (
	agentv3 "csust-got/agent"
	"csust-got/base"
	"csust-got/config"
	"csust-got/entities"
	"csust-got/log"
	"regexp"
	"strings"

	"go.uber.org/zap"
	. "gopkg.in/telebot.v3"
)

var (
	captionCommandRegex = regexp.MustCompile(`^/([0-9a-zA-Z_]+)(?:@([^\s@]+))?(?:\s+([\s\S]*))?$`)
	regexHandlers       []struct {
		Regex *regexp.Regexp
		Func  func(Context) error
	}
)

type agentTriggerKind uint8

const (
	agentTriggerCommand agentTriggerKind = iota
	agentTriggerRegex
	agentTriggerReply
)

func handleAgentConfig(ctx Context, agentConfig *config.AgentConfig, trigger *config.AgentTrigger) error {
	if !agentConfig.IsAgentV3Enabled() {
		return nil
	}
	if config.BotConfig.WhiteListConfig.Enabled &&
		!config.BotConfig.WhiteListConfig.Check(ctx.Chat().ID) {
		zap.L().Info("agent ignore by white list",
			zap.Int64("chat_id", ctx.Chat().ID),
			zap.String("agent", agentConfig.Name),
		)
		return nil
	}
	if !agentv3.HasCompiledAgent(agentConfig.Name) {
		return nil
	}
	return agentv3.Chat(ctx, agentConfig, trigger)
}

func dispatchCaptionCommand(ctx Context) (bool, error) {
	msg := ctx.Message()
	if msg == nil || msg.Text != "" || msg.Caption == "" {
		return false, nil
	}
	match := captionCommandRegex.FindStringSubmatch(strings.TrimSpace(msg.Caption))
	if len(match) == 0 {
		return false, nil
	}
	cmdName, botName, payload := match[1], match[2], strings.TrimSpace(match[3])
	if botName != "" && (ctx.Bot() == nil || ctx.Bot().Me == nil || !strings.EqualFold(ctx.Bot().Me.Username, botName)) {
		return true, nil
	}
	if config.BotConfig == nil || config.BotConfig.Agents == nil {
		return true, nil
	}
	for _, agentConfig := range *config.BotConfig.Agents {
		if agentConfig == nil {
			continue
		}
		for _, trigger := range agentConfig.Trigger {
			if trigger != nil && trigger.Command == cmdName {
				msg.Payload = payload
				return true, handleAgentConfig(ctx, agentConfig, agentInvocationTrigger(trigger, agentTriggerCommand))
			}
		}
	}
	return true, nil
}

func customHandler(ctx Context) error {
	if ctx.Message() == nil {
		return nil
	}

	cmd := entities.FromMessage(ctx.Message())
	if cmd != nil {
		if base.DecodeCommandPatt.MatchString(cmd.Name()) {
			return base.Decode(ctx)
		}
		return nil
	}

	if handled, err := dispatchCaptionCommand(ctx); handled {
		return err
	}

	text := ctx.Message().Text
	if text == "" {
		text = ctx.Message().Caption
	}
	if text != "" {
		for _, v := range regexHandlers {
			if v.Regex.MatchString(text) {
				return v.Func(ctx)
			}
		}
	}

	if text != "" && ctx.Message().ReplyTo != nil && config.BotConfig != nil && config.BotConfig.Agents != nil {
		reply := ctx.Message().ReplyTo
		if reply.Sender != nil && ctx.Bot() != nil && ctx.Bot().Me != nil && reply.Sender.Username == ctx.Bot().Me.Username {
			for _, agentConfig := range *config.BotConfig.Agents {
				if agentConfig == nil {
					continue
				}
				if trigger, ok := agentConfig.TriggerOnReply(); ok {
					return handleAgentConfig(ctx, agentConfig, agentInvocationTrigger(trigger, agentTriggerReply))
				}
			}
		}
	}

	return nil
}

func registerAgentConfigHandler(bot *Bot) {
	if config.BotConfig == nil || config.BotConfig.Agents == nil {
		return
	}
	for _, agentConfig := range *config.BotConfig.Agents {
		if agentConfig == nil {
			continue
		}
		for _, trigger := range agentConfig.Trigger {
			if trigger == nil || trigger.Command == "" {
				continue
			}
			bot.Handle("/"+trigger.Command, func(ctx Context) error {
				return handleAgentConfig(ctx, agentConfig, agentInvocationTrigger(trigger, agentTriggerCommand))
			})
		}
	}
}

func agentInvocationTrigger(trigger *config.AgentTrigger, kind agentTriggerKind) *config.AgentTrigger {
	switch kind {
	case agentTriggerCommand:
		return &config.AgentTrigger{Command: trigger.Command, Hint: trigger.Hint}
	case agentTriggerRegex:
		return &config.AgentTrigger{Regex: trigger.Regex, Hint: trigger.Hint}
	case agentTriggerReply:
		return &config.AgentTrigger{Reply: true, Hint: trigger.Hint}
	default:
		return &config.AgentTrigger{}
	}
}

func initAgentRegexHandlers(agents config.AgentV3Configs) {
	for _, agentConfig := range agents {
		if agentConfig == nil {
			continue
		}
		for _, trigger := range agentConfig.Trigger {
			if trigger == nil || trigger.Regex == "" {
				continue
			}
			re, err := regexp.Compile(trigger.Regex)
			if err != nil {
				log.Error("invalid agent trigger regex", zap.String("agent", agentConfig.Name),
					zap.String("regex", trigger.Regex), zap.Error(err))
				continue
			}
			regexHandlers = append(regexHandlers, struct {
				Regex *regexp.Regexp
				Func  func(Context) error
			}{Regex: re, Func: func(ctx Context) error {
				return handleAgentConfig(ctx, agentConfig, agentInvocationTrigger(trigger, agentTriggerRegex))
			}})
		}
	}
}
