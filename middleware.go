package main

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"csust-got/config"
	"csust-got/entities"
	"csust-got/log"
	"csust-got/orm"
	"csust-got/restrict"
	"csust-got/store"
	"csust-got/util"

	"go.uber.org/zap"
	. "gopkg.in/telebot.v4"
)

var chatFlagsCache sync.Map

func getCachedChatFlags(m *Message) (orm.ChatMiddlewareFlags, bool) {
	if m == nil {
		return orm.ChatMiddlewareFlags{}, false
	}
	v, ok := chatFlagsCache.Load(m)
	if !ok {
		return orm.ChatMiddlewareFlags{}, false
	}
	return v.(orm.ChatMiddlewareFlags), true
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
			return nil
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
		if !config.BotConfig.BlockListConfig.Enabled {
			return next(ctx)
		}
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

func normalizeThreadMiddleware(next HandlerFunc) HandlerFunc {
	return func(ctx Context) error {
		if m := ctx.Message(); m != nil && !m.TopicMessage && m.ThreadID != 0 {
			chat := ctx.Chat()
			if chat == nil {
				chat = m.Chat
			}
			if chat != nil && (chat.Type == ChatGroup || chat.Type == ChatSuperGroup) {
				m.ThreadID = 0
			}
		}
		return next(ctx)
	}
}

func chatFlagsMiddleware(next HandlerFunc) HandlerFunc {
	return func(ctx Context) error {
		chat := ctx.Chat()
		m := ctx.Message()
		if chat == nil || m == nil || isEditedUpdate(ctx) {
			return next(ctx)
		}
		var userID int64
		if sender := ctx.Sender(); sender != nil {
			userID = sender.ID
		}
		flags, err := orm.GetChatMiddlewareFlags(context.Background(), chat.ID, userID)
		if err != nil {
			log.Error("get chat middleware flags failed", zap.Int64("chat_id", chat.ID),
				zap.Int64("user_id", userID), zap.Error(err))
		}
		chatFlagsCache.Store(m, flags)
		defer chatFlagsCache.Delete(m)
		return next(ctx)
	}
}

func fakeBanMiddleware(next HandlerFunc) HandlerFunc {
	return func(ctx Context) error {
		if !isChatMessageHasSender(ctx) || isEditedUpdate(ctx) {
			return next(ctx)
		}

		m := ctx.Message()
		var banned bool
		if flags, ok := getCachedChatFlags(m); ok {
			banned = flags.Banned
		} else {
			banned = orm.IsBanned(ctx.Chat().ID, ctx.Sender().ID)
		}
		if banned {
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

		var isShutdown, isNoSticker bool
		if flags, ok := getCachedChatFlags(m); ok {
			isShutdown, isNoSticker = flags.Shutdown, flags.NoSticker
		} else {
			isShutdown = orm.IsShutdown(ctx.Chat().ID)
			isNoSticker = !isShutdown && orm.IsNoStickerMode(ctx.Chat().ID)
		}
		if !isShutdown && isNoSticker {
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
		var isShutdown bool
		if flags, ok := getCachedChatFlags(ctx.Message()); ok {
			isShutdown = flags.Shutdown
		} else {
			isShutdown = orm.IsShutdown(ctx.Chat().ID)
		}
		if isShutdown {
			log.Info("message ignore by shutdown", zap.String("chat", ctx.Chat().Title),
				zap.String("user", ctx.Sender().Username))
			return nil
		}
		return next(ctx)
	}
}

func byeWorldMiddleware(next HandlerFunc) HandlerFunc {
	return func(ctx Context) error {
		if !isChatMessageHasSender(ctx) || isEditedUpdate(ctx) {
			return next(ctx)
		}

		m := ctx.Message()
		if isAllowedMessageCommand(m, "hello_world", "helloworld") {
			return next(ctx)
		}

		var deleteAfter time.Duration
		var isBye bool
		if flags, ok := getCachedChatFlags(m); ok {
			deleteAfter, isBye = flags.ByeWorldDuration, flags.ByeWorld
		} else {
			deleteAfter, isBye, _ = orm.IsByeWorld(ctx.Chat().ID, ctx.Sender().ID)
		}
		if isBye {
			deletedAt := m.Time().Add(deleteAfter)
			err := store.ByeWorldQueue.Push(m, deletedAt)
			if err != nil {
				log.Error("bye world queue push failed", zap.String("chat", ctx.Chat().Title),
					zap.String("user", ctx.Sender().Username), zap.String("error_type", fmt.Sprintf("%T", err)), zap.Error(err))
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

		var isDead, isShutdown bool
		if flags, ok := getCachedChatFlags(m); ok {
			isDead, isShutdown = flags.McDead, flags.Shutdown
		} else {
			ok, err := orm.IsMcDead(chat.ID)
			if err != nil || !ok {
				return next(ctx)
			}
			isDead = true
			isShutdown = orm.IsShutdown(chat.ID)
		}
		if !isDead {
			return next(ctx)
		}

		cmd := entities.FromMessage(m)
		if cmd == nil || !isAllowedMcDeadCommand(cmd.Name(), isShutdown) {
			return nil
		}
		return next(ctx)
	}
}

func isAllowedMcDeadCommand(commandName string, isShutdown bool) bool {
	return commandName == "reburn" || commandName == "info" || (commandName == "boot" && isShutdown)
}

func isAllowedMessageCommand(m *Message, allowed ...string) bool {
	if m == nil || m.Text == "" {
		return false
	}
	cmd := entities.FromMessage(m)
	return cmd != nil && slices.Contains(allowed, cmd.Name())
}

var messageStoreSeq = newMessageStoreSeq()

// newMessageStoreSeq starts at the wall clock in microseconds so receive order also survives restarts and stays exact in Lua numbers.
func newMessageStoreSeq() *atomic.Uint64 {
	seq := &atomic.Uint64{}
	seq.Store(uint64(time.Now().UnixMicro()))
	return seq
}

const maxMessageStoreConcurrency = 64

var (
	messageStoreMu     sync.RWMutex
	messageStoreClosed bool
	messageStoreWG     sync.WaitGroup
	messageStoreSem    = make(chan struct{}, maxMessageStoreConcurrency)
	messageStoreAsync  *sync.WaitGroup
)

func drainMessageStore(timeout time.Duration) {
	messageStoreMu.Lock()
	messageStoreClosed = true
	messageStoreMu.Unlock()

	done := make(chan struct{})
	go func() {
		messageStoreWG.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		log.Warn("shutdown: in-flight message store tasks did not finish within grace", zap.Duration("timeout", timeout))
	}
}

func messageStoreMiddleware(next HandlerFunc) HandlerFunc {
	return func(ctx Context) error {
		m := ctx.Message()
		if shouldStoreMessage(m) {
			seq := uint64(max(ctx.Update().ID, 0))
			if seq == 0 {
				seq = messageStoreSeq.Add(1)
			}
			messageStoreMu.RLock()
			if messageStoreClosed {
				messageStoreMu.RUnlock()
				return next(ctx)
			}
			select {
			case messageStoreSem <- struct{}{}:
			default:
				messageStoreMu.RUnlock()
				log.Warn("message store concurrency limit reached, dropping message", zap.Int("msg_id", m.ID))
				return next(ctx)
			}
			pending := messageStoreAsync
			messageStoreWG.Add(1)
			if pending != nil {
				pending.Add(1)
			}
			messageStoreMu.RUnlock()
			go func() {
				defer func() {
					<-messageStoreSem
					messageStoreWG.Done()
					if pending != nil {
						pending.Done()
					}
				}()
				if err := orm.PushMessageToStreamWithSeq(m, seq); err != nil {
					log.Error("Store message to Redis stream failed", zap.Error(err))
				}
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

func isEditedUpdate(ctx Context) bool {
	update := ctx.Update()
	return update.EditedMessage != nil || update.EditedChannelPost != nil
}

func updateTime(ctx Context, m *Message) time.Time {
	if m.LastEdit != 0 && isEditedUpdate(ctx) {
		return time.Unix(m.LastEdit, 0)
	}
	return m.Time()
}
