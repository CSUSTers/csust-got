package main

import (
	"context"
	agentv3 "csust-got/agent"
	"csust-got/base"
	"csust-got/config"
	"csust-got/inline"
	"csust-got/log"
	"csust-got/orm"
	"csust-got/restrict"
	"csust-got/store"
	"csust-got/util"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"
	. "gopkg.in/telebot.v4"
	"gopkg.in/telebot.v4/middleware"
)

const messageStoreDrainTimeout = 5 * time.Second

func main() {
	log.InitBootstrapLogger()
	config.InitConfig("config.yaml", "BOT")
	log.InitLogger()
	defer log.Close()
	config.LogDiagnostics()
	orm.InitRedis()
	defer func() {
		if closeErr := orm.Close(); closeErr != nil {
			log.Error("orm close failed", zap.Error(closeErr))
		}
	}()

	if err := agentv3.Init(context.Background()); err != nil {
		log.Panic("agentv3: init failed", zap.Error(err))
	}
	log.Info("agentv3 initialized")
	defer agentv3.Close()
	orm.LoadWhiteList()
	orm.LoadBlockList()
	if config.BotConfig.Agents != nil {
		initAgentRegexHandlers(*config.BotConfig.Agents)
	}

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

	inline.RegisterInlineHandler(bot)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	base.Init(ctx)
	defer base.Close()

	store.InitQueues(ctx, bot)
	defer store.CloseQueues()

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
	drainMessageStore(messageStoreDrainTimeout)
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
		updateID := 0
		if c != nil {
			updateID = c.Update().ID
		}
		log.Error("bot has error", zap.Int("update_id", updateID),
			zap.String("error_type", fmt.Sprintf("%T", err)), zap.Error(err))
	}

	httpClient := http.DefaultClient

	if config.BotConfig.Proxy != "" {
		proxyURL, err := url.Parse(config.BotConfig.Proxy)
		if err != nil {
			log.Panic("proxy is wrong!", zap.Error(err))
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = http.ProxyURL(proxyURL)
		httpClient = &http.Client{Transport: transport}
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

	bot.Use(middleware.Recover(), loggerMiddleware, skipMiddleware, blockMiddleware,
		normalizeThreadMiddleware, chatFlagsMiddleware, fakeBanMiddleware, rateMiddleware,
		noStickerMiddleware, shutdownMiddleware, messageStoreMiddleware, byeWorldMiddleware, mcMiddleware)

	config.BotConfig.Bot = bot
	log.Info("Success Authorized", zap.String("botUserName", bot.Me.Username))
	return bot, nil
}

func escapeCodeBlock(s string) string {
	return strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(s)
}

func registerDebugHandler(bot *Bot) {
	opts := config.BotConfig.DebugOptConfig

	if opts.ShowThis {
		bot.Handle("/_show_this", func(ctx Context) error {
			obj, err := json.Marshal(ctx.Message())
			if err != nil {
				return err
			}
			_, err = util.SendReplyWithError(ctx.Chat(), util.RawTgText(fmt.Sprintf("```%s```", escapeCodeBlock(string(obj)))), ctx.Message(), ModeMarkdownV2)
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
	bot.Handle("/token_usage", agentv3.TokenUsageCommand)
	bot.Handle("/context_cache", agentv3.ContextCacheCommand)
	bot.Handle("/runtime_status", agentv3.RuntimeStatusCommand)
	bot.Handle("/runtime_reset", agentv3.RuntimeResetCommand)

	bot.Handle("/iwant", base.GetSticker)
	bot.Handle("/setiwant", base.SetStickerConfig)
	bot.Handle("/iwant_config", base.SetStickerConfig)

	bot.Handle("/bye_world", util.GroupCommand(base.ByeWorld))
	bot.Handle("/byeworld", util.GroupCommand(base.ByeWorld))
	bot.Handle("/hello_world", util.GroupCommand(base.HelloWorld))
	bot.Handle("/helloworld", util.GroupCommand(base.HelloWorld))

	bot.Handle(OnText, customHandler)

	bot.Handle(OnEdited, base.DoNothing)
	bot.Handle(OnEditedChannelPost, base.DoNothing)

	bot.Handle(OnSticker, stickerDlHandler)
}

func stickerDlHandler(ctx Context) error {
	if ctx.Chat() != nil && ctx.Chat().Type == ChatPrivate && ctx.Message() != nil && ctx.Message().Sticker != nil {
		return base.GetSticker(ctx)
	}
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
	bot.Handle(OnAnimation, base.DoNothing)
	bot.Handle(OnMedia, base.DoNothing)
	bot.Handle(OnPhoto, customHandler)
	bot.Handle(OnAudio, customHandler)
	bot.Handle(OnVideo, customHandler)
	bot.Handle(OnVoice, customHandler)
	bot.Handle(OnVideoNote, customHandler)
	bot.Handle(OnDocument, customHandler)
}
