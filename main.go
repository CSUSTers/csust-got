package main

import (
	"context"
	agentv3 "csust-got/agent"
	"csust-got/inline"
	"csust-got/store"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"csust-got/base"
	"csust-got/config"
	"csust-got/entities"
	"csust-got/log"
	"csust-got/orm"
	"csust-got/restrict"
	"csust-got/util"

	"go.uber.org/zap"
	. "gopkg.in/telebot.v3"
)

func main() {
	config.InitConfig("config.yaml", "BOT")
	log.InitLogger()
	defer log.Close()
	config.LogDiagnostics()
	orm.InitRedis()

	if err := agentv3.Init(context.Background()); err != nil {
		log.Panic("agentv3: init failed", zap.Error(err))
	}
	log.Info("agentv3 initialized")
	defer agentv3.Close()
	orm.LoadWhiteList()
	orm.LoadBlockList()
	initAgentRegexHandlers(*config.BotConfig.Agents)

	err := base.InitGetVoice()
	if err != nil {
		log.Panic(err.Error())
	}

	bot, err := initBot()
	if err != nil {
		log.Panic(err.Error())
	}

	if config.BotConfig.DebugMode {
		registerDebugHandler(bot)
	}

	registerBaseHandler(bot)
	registerRestrictHandler(bot)
	registerEventHandler(bot)
	registerAgentConfigHandler(bot)

	// inline mode
	inline.RegisterInlineHandler(bot)

	base.Init()

	store.InitQueues(bot)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := agentv3.StartCron(ctx, bot); err != nil {
		log.Panic("agentv3: cron startup failed", zap.Error(err))
	}
	go func() {
		<-ctx.Done()
		agentv3.BeginShutdown()
		bot.Stop()
	}()
	bot.Start()
	drainInflightTurns()
}

func drainInflightTurns() {
	agentv3.BeginShutdown()
	grace := config.BotConfig.AgentV3.ShutdownGraceDuration()
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), grace)
	defer cancelDrain()
	if pending := agentv3.InflightTurns(); pending > 0 {
		log.Info("shutdown: waiting for in-flight agent turns", zap.Int64("inflight", pending), zap.Duration("grace", grace))
	}
	if err := agentv3.WaitInflight(drainCtx); err != nil {
		log.Warn("shutdown: in-flight agent turns did not finish within grace",
			zap.Int64("inflight", agentv3.InflightTurns()), zap.Duration("grace", grace), zap.Error(err))
	}
}

func initBot() (*Bot, error) {
	errorHandler := func(err error, c Context) {
		log.Error("bot has error", zap.Int("update_id", c.Update().ID), zap.String("error_type", fmt.Sprintf("%T", err)))
	}

	httpClient := http.DefaultClient

	if config.BotConfig.Proxy != "" {
		proxyURL, err := url.Parse(config.BotConfig.Proxy)
		if err != nil {
			log.Panic("proxy is wrong!", zap.Error(err))
		}
		httpClient = &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	}

	settings := Settings{
		Token:     config.BotConfig.Token,
		Updates:   512,
		ParseMode: ModeDefault,
		OnError:   errorHandler,
		Poller:    &LongPoller{Timeout: 10 * time.Second},
		Client:    httpClient,
		Verbose:   false,
	}

	if config.BotConfig.URL != "" {
		settings.URL = config.BotConfig.URL
	}

	bot, err := NewBot(settings)
	if err != nil {
		return nil, err
	}

	bot.Use(loggerMiddleware, skipMiddleware, blockMiddleware, fakeBanMiddleware,
		rateMiddleware, noStickerMiddleware, shutdownMiddleware,
		messageStoreMiddleware, byeWorldMiddleware,
		mcMiddleware)

	config.BotConfig.Bot = bot
	log.Info("Success Authorized", zap.String("botUserName", bot.Me.Username))
	return bot, nil
}

func registerDebugHandler(bot *Bot) {
	opts := config.BotConfig.DebugOptConfig

	if opts.ShowThis {
		bot.Handle("/_show_this", func(ctx Context) error {
			obj, err := json.Marshal(ctx.Message())
			if err != nil {
				return err
			}
			_, err = util.SendReplyWithError(ctx.Chat(), util.RawTgText(fmt.Sprintf("```%s```", obj)), ctx.Message(), ModeMarkdownV2)
			return err
		})
	}
}

func registerBaseHandler(bot *Bot) {
	bot.Handle("/hello", base.Hello)
	bot.Handle("/say_hello", base.Hello)
	bot.Handle("/hello_to_all", base.HelloToAll)

	bot.Handle("/id", util.PrivateCommand(base.GetUserID))
	bot.Handle("/cid", base.GetChatID)
	bot.Handle("/info", base.Info)

	bot.Handle("/forward", util.GroupCommand(base.Forward))
	bot.Handle("/mc", util.GroupCommandCtx(base.MC))
	bot.Handle("/reburn", util.GroupCommandCtx(base.Reburn))

	bot.Handle("/sleep", base.Sleep)
	bot.Handle("/no_sleep", base.NoSleep)

	bot.Handle("/google", base.Google)
	bot.Handle("/bing", base.Bing)
	bot.Handle("/bilibili", base.Bilibili)
	bot.Handle("/github", base.Github)

	bot.Handle("/recorder", base.Repeat)

	bot.Handle("/hitokoto", base.Hitokoto)
	bot.Handle("/hitowuta", base.HitDawu)
	bot.Handle("/hitdawu", base.HitDawu)
	bot.Handle("/hito_netease", base.HitoNetease)

	bot.Handle("/hoocoder", base.HooEncoder)

	bot.Handle("/run_after", base.RunTask)

	bot.Handle("/getvoice", base.GetVoice)
	bot.Handle("/trace_last", agentv3.TraceLastCommand)
	bot.Handle("/context_cache", agentv3.ContextCacheCommand)
	bot.Handle("/runtime_status", agentv3.RuntimeStatusCommand)
	bot.Handle("/runtime_reset", agentv3.RuntimeResetCommand)

	// get sticker handler
	bot.Handle("/iwant", base.GetSticker)
	bot.Handle("/setiwant", base.SetStickerConfig)
	bot.Handle("/iwant_config", base.SetStickerConfig)

	bot.Handle("/bye_world", util.GroupCommand(base.ByeWorld))
	bot.Handle("/byeworld", util.GroupCommand(base.ByeWorld))
	bot.Handle("/hello_world", util.GroupCommand(base.HelloWorld))
	bot.Handle("/helloworld", util.GroupCommand(base.HelloWorld))

	// custom regexp handler
	bot.Handle(OnText, customHandler)

	// edited messages and channel posts only refresh the message cache through the middleware chain
	bot.Handle(OnEdited, base.DoNothing)
	bot.Handle(OnEditedChannelPost, base.DoNothing)

	// download sticker in private chat
	bot.Handle(OnSticker, stickerDlHandler)
}

func stickerDlHandler(ctx Context) error {
	if ctx.Chat().Type == ChatPrivate && ctx.Message() != nil && ctx.Message().Sticker != nil {
		return base.GetSticker(ctx)
	}
	return nil
}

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

var captionCommandRegex = regexp.MustCompile(`^/([0-9a-zA-Z_]+)(?:@([^\s@]+))?(?:\s+([\s\S]*))?$`)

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
		cmdText := cmd.Name()

		if base.DecodeCommandPatt.MatchString(cmdText) {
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

	// reply to bot
	if text != "" && ctx.Message().ReplyTo != nil {
		reply := ctx.Message().ReplyTo
		if reply.Sender != nil && ctx.Bot() != nil && ctx.Bot().Me != nil && reply.Sender.Username == ctx.Bot().Me.Username {
			for _, agentConfig := range *config.BotConfig.Agents {
				if trigger, ok := agentConfig.TriggerOnReply(); ok {
					return handleAgentConfig(ctx, agentConfig, agentInvocationTrigger(trigger, agentTriggerReply))
				}
			}
		}
	}

	// all text message will be handled by this handler,
	// but only command should be processed, so return nil for non-command message
	return nil
}

func registerRestrictHandler(bot *Bot) {
	bot.Handle("/fake_ban_myself", base.FakeBanMyself)
	bot.Handle("/fake_ban", util.GroupCommand(restrict.FakeBan))
	bot.Handle("/kill", util.GroupCommand(restrict.Kill))
	bot.Handle("/ban_myself", util.GroupCommand(restrict.BanMyself))
	bot.Handle("/ban", util.GroupCommand(restrict.BanCommand))
	bot.Handle("/ban_soft", util.GroupCommand(restrict.SoftBanCommand))
	bot.Handle("/no_sticker", util.GroupCommand(restrict.NoSticker))
	bot.Handle("/shutdown", util.GroupCommand(base.Shutdown))
	bot.Handle("/halt", util.GroupCommand(base.Shutdown))
	bot.Handle("/boot", util.GroupCommand(base.Boot))
}

func registerEventHandler(bot *Bot) {
	bot.Handle(OnUserJoined, base.WelcomeNewMember)
	// bot.Handle(OnUserLeft, base.LeftMember)
	// bot.Handle(OnText, base.DoNothing)
	// bot.Handle(OnSticker, base.DoNothing)
	bot.Handle(OnAnimation, base.DoNothing)
	bot.Handle(OnMedia, base.DoNothing)
	bot.Handle(OnPhoto, customHandler)
	bot.Handle(OnAudio, customHandler)
	bot.Handle(OnVideo, customHandler)
	bot.Handle(OnVoice, customHandler)
	bot.Handle(OnVideoNote, customHandler)
	bot.Handle(OnDocument, customHandler)
}

func registerAgentConfigHandler(bot *Bot) {
	for _, agentConfig := range *config.BotConfig.Agents {
		for _, trigger := range agentConfig.Trigger {
			if trigger.Command != "" {
				bot.Handle("/"+trigger.Command, func(ctx Context) error {
					return handleAgentConfig(ctx, agentConfig, agentInvocationTrigger(trigger, agentTriggerCommand))
				})
			}
		}
	}
}

var regexHandlers []struct {
	Regex *regexp.Regexp
	Func  func(Context) error
}

type agentTriggerKind uint8

const (
	agentTriggerCommand agentTriggerKind = iota
	agentTriggerRegex
	agentTriggerReply
)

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
		for _, trigger := range agentConfig.Trigger {
			if trigger.Regex != "" {
				regexHandlers = append(regexHandlers, struct {
					Regex *regexp.Regexp
					Func  func(Context) error
				}{Regex: regexp.MustCompile(trigger.Regex), Func: func(ctx Context) error {
					return handleAgentConfig(ctx, agentConfig, agentInvocationTrigger(trigger, agentTriggerRegex))
				}})
			}
		}
	}
}

func loggerMiddleware(next HandlerFunc) HandlerFunc {
	return func(ctx Context) error {
		log.Debug("bot receive update", zap.Int("update_id", ctx.Update().ID))
		return next(ctx)
	}
}

func skipMiddleware(next HandlerFunc) HandlerFunc {
	skipSec := config.BotConfig.SkipDuration
	return func(ctx Context) error {
		m := ctx.Message()
		q := ctx.Query()
		if m == nil && q == nil {
			log.Debug("bot skip non-message and non-query update", zap.Int("update_id", ctx.Update().ID))
		}

		if m != nil {
			d := time.Since(updateTime(ctx, m))
			if skipSec > 0 && int64(d.Seconds()) > skipSec {
				log.Debug("bot skip expired update", zap.Int("update_id", ctx.Update().ID))
				return nil
			}
		}

		return next(ctx)
	}
}

func blockMiddleware(next HandlerFunc) HandlerFunc {
	return func(ctx Context) error {
		if ctx.Chat() != nil && config.BotConfig.BlockListConfig.Check(ctx.Chat().ID) {
			log.Info("chat ignore by block list", zap.String("chat", ctx.Chat().Title))
			return nil
		}
		if ctx.Sender() != nil && config.BotConfig.BlockListConfig.Check(ctx.Sender().ID) {
			log.Info("sender ignore by block list", zap.String("user", ctx.Sender().Username))
			return nil
		}
		return next(ctx)
	}
}

func fakeBanMiddleware(next HandlerFunc) HandlerFunc {
	return func(ctx Context) error {
		if !isChatMessageHasSender(ctx) || isEditedUpdate(ctx) {
			return next(ctx)
		}

		m := ctx.Message()
		// continue with inline query
		if m == nil && ctx.Query() != nil {
			return next(ctx)
		}

		if orm.IsBanned(ctx.Chat().ID, ctx.Sender().ID) {
			util.DeleteMessage(m)
			log.Info("message deleted by fake ban", zap.String("chat", ctx.Chat().Title),
				zap.String("user", ctx.Sender().Username))
			return nil
		}
		return next(ctx)
	}
}

func rateMiddleware(next HandlerFunc) HandlerFunc {
	return func(ctx Context) error {
		if !isChatMessageHasSender(ctx) || ctx.Chat().Type == ChatPrivate || isEditedUpdate(ctx) {
			return next(ctx)
		}

		// inline mode unlimited
		if ctx.Query() != nil && ctx.Message() == nil {
			return next(ctx)
		}

		if !restrict.CheckLimit(ctx.Message()) {
			log.Info("message deleted by rate limit", zap.String("chat", ctx.Chat().Title),
				zap.String("user", ctx.Sender().Username))
			return nil
		}
		return next(ctx)
	}
}

func noStickerMiddleware(next HandlerFunc) HandlerFunc {
	return func(ctx Context) error {
		m := ctx.Message()
		if !isChatMessageHasSender(ctx) || m.Sticker == nil || isEditedUpdate(ctx) {
			return next(ctx)
		}

		if !orm.IsShutdown(ctx.Chat().ID) && orm.IsNoStickerMode(ctx.Chat().ID) {
			util.DeleteMessage(m)
			log.Info("message deleted by no sticker", zap.String("chat", ctx.Chat().Title),
				zap.String("user", ctx.Sender().Username))
			return nil
		}
		return next(ctx)
	}
}

func shutdownMiddleware(next HandlerFunc) HandlerFunc {
	return func(ctx Context) error {
		if !isChatMessageHasSender(ctx) || isEditedUpdate(ctx) {
			return next(ctx)
		}
		if isAllowedMessageCommand(ctx.Message(), "boot", "info") {
			return next(ctx)
		}
		if orm.IsShutdown(ctx.Chat().ID) {
			log.Info("message ignore by shutdown", zap.String("chat", ctx.Chat().Title),
				zap.String("user", ctx.Sender().Username))
			return nil
		}
		return next(ctx)
	}
}

// byeWorldMiddleware auto delete message.
func byeWorldMiddleware(next HandlerFunc) HandlerFunc {
	return func(ctx Context) error {
		if !isChatMessageHasSender(ctx) || isEditedUpdate(ctx) {
			return next(ctx)
		}

		m := ctx.Message()
		if m.Text != "" {
			cmd := entities.FromMessage(ctx.Message())
			if cmd != nil && cmd.Name() == "hello_world" {
				return next(ctx)
			}
		}

		deleteAfter, isBye, _ := orm.IsByeWorld(ctx.Chat().ID, ctx.Sender().ID)
		if isBye {
			deletedAt := m.Time().Add(deleteAfter)
			err := store.ByeWorldQueue.Push(m, deletedAt)
			if err != nil {
				log.Error("bye world queue push failed", zap.String("chat", ctx.Chat().Title),
					zap.String("user", ctx.Sender().Username), zap.String("error_type", fmt.Sprintf("%T", err)))
				return next(ctx)
			}
			log.Debug("message push to bye world queue", zap.String("chat", ctx.Chat().Title),
				zap.String("user", ctx.Sender().Username))
			orm.KeepByeWorldDuration(ctx.Chat().ID, ctx.Sender().ID)
		}

		return next(ctx)
	}
}

func mcMiddleware(next HandlerFunc) HandlerFunc {
	if config.BotConfig.McConfig.Mc2Dead <= 0 {
		return next
	}

	return func(ctx Context) error {
		chat := ctx.Chat()
		if chat == nil || (chat.Type != ChatGroup && chat.Type != ChatSuperGroup) {
			return next(ctx)
		}

		m := ctx.Message()
		if m == nil || isEditedUpdate(ctx) {
			return next(ctx)
		}

		if ok, err := orm.IsMcDead(chat.ID); err != nil || !ok {
			return next(ctx)
		}

		cmd, _, err := entities.CommandTakeArgs(m, 0)
		if err != nil {
			log.Error("parse command failed", zap.String("error_type", fmt.Sprintf("%T", err)))
			return next(ctx)
		}

		if !isAllowedMcDeadCommand(cmd.Name(), orm.IsShutdown(chat.ID)) {
			return nil
		}
		return next(ctx)
	}
}

func isAllowedMcDeadCommand(commandName string, isShutdown bool) bool {
	if isAllowedCommandName(commandName, "reburn", "info") {
		return true
	}
	return commandName == "boot" && isShutdown
}

func isAllowedMessageCommand(m *Message, allowed ...string) bool {
	if m == nil || m.Text == "" {
		return false
	}
	cmd := entities.FromMessage(m)
	if cmd == nil {
		return false
	}
	return isAllowedCommandName(cmd.Name(), allowed...)
}

func isAllowedCommandName(commandName string, allowed ...string) bool {
	for _, name := range allowed {
		if commandName == name {
			return true
		}
	}
	return false
}

var messageStoreSeq = newMessageStoreSeq()

// newMessageStoreSeq starts at the wall clock in microseconds so receive order also survives restarts and stays exact in Lua numbers.
func newMessageStoreSeq() *atomic.Uint64 {
	seq := &atomic.Uint64{}
	seq.Store(uint64(time.Now().UnixMicro()))
	return seq
}

var messageStoreAsync *sync.WaitGroup

func messageStoreMiddleware(next HandlerFunc) HandlerFunc {
	return func(ctx Context) error {
		m := ctx.Message()
		if shouldStoreMessage(m) {
			seq := uint64(max(ctx.Update().ID, 0))
			if seq == 0 {
				seq = messageStoreSeq.Add(1)
			}
			pending := messageStoreAsync
			if pending != nil {
				pending.Add(1)
			}
			// 异步存储完整消息结构体到Redis
			go func() {
				if pending != nil {
					defer pending.Done()
				}
				// Store to stream
				if err := orm.PushMessageToStreamWithSeq(m, seq); err != nil {
					log.Error("Store message to Redis stream failed", zap.Error(err))
				}
				// Also store as a retrievable message
				if err := orm.SetMessageWithSeq(m, seq); err != nil {
					log.Error("Store message to Redis failed", zap.Error(err))
				}
			}()
		}
		return next(ctx)
	}
}

func shouldStoreMessage(m *Message) bool {
	return m != nil && (m.Text != "" || m.Caption != "" || m.Photo != nil || m.Sticker != nil || m.Document != nil ||
		m.Voice != nil || m.Audio != nil || m.Video != nil || m.VideoNote != nil)
}

func isChatMessageHasSender(ctx Context) bool {
	return ctx.Chat() != nil && ctx.Message() != nil && ctx.Sender() != nil
}

// isEditedUpdate reports an edited message or channel post; edits only refresh the message cache.
func isEditedUpdate(ctx Context) bool {
	update := ctx.Update()
	return update.EditedMessage != nil || update.EditedChannelPost != nil
}

// updateTime is the edit time for edited updates so late edits of old messages still refresh the cache.
func updateTime(ctx Context, m *Message) time.Time {
	if m.LastEdit != 0 && isEditedUpdate(ctx) {
		return time.Unix(m.LastEdit, 0)
	}
	return m.Time()
}
