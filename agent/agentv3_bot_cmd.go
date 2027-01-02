package agentv3

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"csust-got/base"
	"csust-got/config"
	"csust-got/entities"
	"csust-got/orm"
	"csust-got/util"

	"go.uber.org/zap"
	tb "gopkg.in/telebot.v4"
)

const (
	agentV3BotCmdSkillName     = "cmd"
	botCmdIWant                = "iwant"
	maxBotSlashCommandsPerTurn = 4
)

var errBotSlashCommandPanic = errors.New("bot command panicked")

var botSlashCommands = map[string]tb.HandlerFunc{
	"getvoice":  base.GetVoice,
	"hitokoto":  base.Hitokoto,
	"info":      base.Info,
	botCmdIWant: base.GetSticker,
	"run_after": base.RunTask,
	"setiwant":  base.SetStickerConfig,
}

func agentV3BotCmdSkill(cfg *config.AgentV3Config) agentV3SkillDescriptor {
	content := agentV3BotCmdSkillContract
	if cfg != nil && cfg.CronConfig().RunnerAgent != "" {
		content += "\n" + agentV3BotCmdCronGuidance
	}
	return agentV3SkillDescriptor{
		Name:        agentV3BotCmdSkillName,
		Description: "Run selected bot slash commands for the requester (run_after, hitokoto, getvoice, iwant, setiwant, info). Load it first for exact syntax, then run bot cmd <command> [args...] in bash.",
		Content:     content,
		run:         runBotSlashCommand,
	}
}

const agentV3BotCmdSkillContract = `# Bot slash commands

Run allowed bot commands on behalf of the requester via bash:

bot cmd <command> [args...]

Quote arguments that contain spaces or shell metacharacters (for example: ` + "`bot cmd run_after 10m '开会'`" + `).
Text output from the command is returned only to you and is not sent to the chat; relay what matters in your final answer via ` + "`bot submit`" + `. Files and voice clips are sent directly to the chat—do not send them again.

## Available commands

- ` + "`run_after <duration> <text>`" + `: Set a one-shot reminder that sends a fixed text message to the requester after ` + "`<duration>`" + ` (e.g. ` + "`10m`" + `, ` + "`1h30m`" + `).
- ` + "`hitokoto [types]`" + `: Fetch a random quote. Optional category letters can be combined: ` + "`a`" + ` 动画, ` + "`b`" + ` 漫画, ` + "`c`" + ` 游戏, ` + "`d`" + ` 文学, ` + "`e`" + ` 原创, ` + "`f`" + ` 网络, ` + "`g`" + ` 其他, ` + "`h`" + ` 影视, ` + "`i`" + ` 诗词, ` + "`j`" + ` 网易云, ` + "`k`" + ` 哲学, ` + "`l`" + ` 抖机灵.
- ` + "`getvoice [index] [ch=<character>] [text]`" + `: Search or fetch a random game voice line and send the voice clip to the chat. Use ` + "`ch=<角色>`" + ` to filter by character.
- ` + "`iwant [msg_id] [f=<format>] [vf=<format>] [sf=<format>]`" + `: Convert a sticker into a downloadable file and send it to the chat. Defaults to the sticker replied to by the requester; pass the message ID of a sticker in this chat as the first argument when needed. Static formats: ` + "`webp`" + `, ` + "`jpg`" + `, ` + "`png`" + `, ` + "`gif`" + `; video formats: ` + "`mp4`" + `, ` + "`gif`" + `, ` + "`webm`" + `, ` + "`webp`" + `, ` + "`png`" + `, ` + "`apng`" + `. Whole-pack downloads (` + "`pack`" + `/` + "`p`" + `) are not allowed here.
- ` + "`setiwant [f=<format>] [vf=<format>] [sf=<format>] [~show] [~clear]`" + `: View, update, or clear the requester's default ` + "`iwant`" + ` sticker formats (` + "`pack`" + `/` + "`p`" + ` is not allowed).
- ` + "`info`" + `: Show bot version, runtime info, and current chat status.
`

const agentV3BotCmdCronGuidance = `## Choosing between run_after and cron delegate

- Use ` + "`bot cmd run_after`" + ` when the user only wants a simple fixed-text reminder at a future time.
- Use ` + "`delegate`" + ` (` + "`@at`" + ` or a recurring schedule) when the bot needs to run the agent again at that time (for example, to fetch live data, summarize, or repeat on a schedule).
`

type botCommandContext struct {
	tb.Context
	text      []string
	sentMedia []*tb.Message
}

func (c *botCommandContext) CaptureText(text string) {
	c.text = append(c.text, text)
}

func (c *botCommandContext) sendOpts(opts []any) []any {
	if c.ThreadID() == 0 {
		return opts
	}
	for _, opt := range opts {
		if opt == tb.IgnoreThread {
			return opts
		}
	}
	out := make([]any, len(opts), len(opts)+1)
	copy(out, opts)
	return append(out, &tb.Topic{ThreadID: c.ThreadID()})
}

func (c *botCommandContext) Send(what any, opts ...any) error {
	switch text := what.(type) {
	case string:
		c.CaptureText(text)
		return nil
	case util.RawTgText:
		c.CaptureText(string(text))
		return nil
	}
	sent, err := c.Bot().Send(c.Recipient(), what, c.sendOpts(opts)...)
	if err != nil {
		return err
	}
	if sent != nil {
		c.sentMedia = append(c.sentMedia, sent)
	}
	return nil
}

func (c *botCommandContext) Reply(what any, opts ...any) error {
	switch text := what.(type) {
	case string:
		c.CaptureText(text)
		return nil
	case util.RawTgText:
		c.CaptureText(string(text))
		return nil
	}
	msg := c.Message()
	if msg == nil {
		return tb.ErrBadContext
	}
	sent, err := c.Bot().Reply(msg, what, c.sendOpts(opts)...)
	if err != nil {
		return err
	}
	if sent != nil {
		c.sentMedia = append(c.sentMedia, sent)
	}
	return nil
}

func hasDisallowedStickerPackArg(args []string) bool {
	for _, arg := range args {
		k, v := util.ParseKeyValueMapStr(arg)
		switch strings.ToLower(k) {
		case "pack", "p":
			if !strings.EqualFold(v, "false") {
				return true
			}
		case "pf", "packformat":
			if v != "" {
				return true
			}
		}
	}
	return false
}

func invokeBotSlashHandler(handler tb.HandlerFunc, c tb.Context) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			zap.L().Error("agentv3: panic in bot slash command", zap.Any("panic", recovered))
			err = errBotSlashCommandPanic
		}
	}()
	return handler(c)
}

func runBotSlashCommand(ctx context.Context, _ string, command botCommand) string {
	tc := GetTurnContext(ctx)
	if tc == nil || tc.Bot == nil || tc.Message == nil || tc.Message.Chat == nil || tc.Message.Sender == nil {
		return "bot cmd: unavailable in this context."
	}
	if tc.Background {
		return "bot cmd: not available in background scheduled tasks."
	}
	if len(command.args) == 0 {
		return "bot cmd: missing command name. Available: getvoice, hitokoto, info, iwant, run_after, setiwant."
	}
	name := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(command.args[0]), "/"))
	handler := botSlashCommands[name]
	if handler == nil {
		return fmt.Sprintf("bot cmd: unknown command %q. Available: getvoice, hitokoto, info, iwant, run_after, setiwant.", name)
	}

	message := *tc.Message
	message.Entities = nil
	message.CaptionEntities = nil
	args := slices.Clone(command.args[1:])

	if name == botCmdIWant || name == "setiwant" {
		rawText := "/" + name
		if len(args) > 0 {
			rawText += " " + strings.Join(args, " ")
		}
		parsed, _, err := entities.CommandFromText(rawText, -1)
		if err != nil {
			return fmt.Sprintf("bot cmd %s: invalid arguments.", name)
		}
		args = slices.Clone(parsed.Args())
		if hasDisallowedStickerPackArg(args) {
			return "bot cmd: whole-pack sticker downloads (pack/p/pf) are not allowed here."
		}
	}
	if name == botCmdIWant {
		if len(args) > 0 {
			if id, err := strconv.Atoi(args[0]); err == nil && id > 0 {
				replyMsg, err := orm.GetMessageContext(ctx, message.Chat.ID, id)
				if err != nil || replyMsg == nil || (replyMsg.Chat != nil && replyMsg.Chat.ID != message.Chat.ID) {
					return "bot cmd iwant: message not found in this chat."
				}
				message.ReplyTo = replyMsg
				args = args[1:]
			}
		}
		args = append(args, "!pack")
	}
	if tc.botCmdCalls.Add(1) > maxBotSlashCommandsPerTurn {
		return fmt.Sprintf("bot cmd: per-turn command limit reached (%d).", maxBotSlashCommandsPerTurn)
	}

	message.Text = "/" + name
	if len(args) > 0 {
		message.Text += " " + strings.Join(args, " ")
	}

	wrapped := &botCommandContext{Context: tc.Bot.NewContext(tb.Update{Message: &message})}
	err := invokeBotSlashHandler(handler, wrapped)
	tc.recordBotCmdMedia(wrapped.sentMedia...)
	sentMedia := len(wrapped.sentMedia) > 0

	zap.L().Info("agentv3: executed bot command",
		zap.String("command", name),
		zap.Int64("chat_id", message.Chat.ID),
		zap.Int64("user_id", message.Sender.ID),
		zap.Int("argc", len(args)),
		zap.Bool("sent_media", sentMedia),
		zap.Bool("ok", err == nil),
		zap.Error(err),
	)

	if len(wrapped.text) > 0 {
		text := strings.Join(wrapped.text, "\n")
		if sentMedia {
			return text + "\n(Media was sent directly to the chat.)"
		}
		return text
	}
	if err != nil {
		if errors.Is(err, errBotSlashCommandPanic) {
			return fmt.Sprintf("bot cmd %s failed: internal error", name)
		}
		return fmt.Sprintf("bot cmd %s failed: %s", name, safeAgentError(err))
	}
	if sentMedia {
		return "Done. Media was sent directly to the chat."
	}
	return "Done."
}
