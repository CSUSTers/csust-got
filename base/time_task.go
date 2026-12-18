package base

import (
	"context"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"csust-got/config"
	"csust-got/entities"
	"csust-got/log"
	"csust-got/store"
	"csust-got/util"

	"go.uber.org/zap"
	. "gopkg.in/telebot.v3"
)

var (
	timerTaskRunner *store.TimeTask
)

func initTimeTaskRunner(ctx context.Context) {
	timerTaskRunner = store.NewTimeTask(runTimerTask)
	timerTaskRunner.Start(ctx)
}

func stopTimeTaskRunner() {
	if timerTaskRunner != nil {
		timerTaskRunner.Stop()
	}
}

func runTimerTask(task *store.Task) {
	log.Debug("running task", zap.Any("task", task))
	bot := config.BotConfig.Bot
	chat, err := bot.ChatByID(task.ChatId)
	if err != nil {
		log.Error("run timer task, get chat by id error", zap.Int64("chat_id", task.ChatId), zap.Error(err))
		return
	}

	hint := fmt.Sprintf("我来了, 你要我提醒你…… <code>%s</code> ,大概没错吧。", html.EscapeString(task.Info))
	if chat.Type != ChatPrivate {
		user, userErr := bot.ChatByID(task.UserId)
		if userErr != nil {
			log.Error("run timer task, get user by id error", zap.Int64("user_id", task.UserId), zap.Error(userErr))
		}
		hint = fmt.Sprintf("%s, %s", formatTimeTaskMention(user, task.UserId, task.User), hint)
	}

	_, err = util.SendMessageWithError(chat, util.RawTgText(hint), ModeHTML)
	if err != nil {
		log.Error("Run Task send msg failed", zap.Any("task", task), zap.Error(err))
	}
}

func formatTimeTaskMention(user *Chat, userID int64, fallbackUsername string) string {
	if user != nil && user.Username != "" {
		return "@" + html.EscapeString(user.Username)
	}
	name := ""
	if user != nil {
		name = strings.TrimSpace(user.FirstName + " " + user.LastName)
	}
	if name == "" && fallbackUsername != "" {
		return "@" + html.EscapeString(fallbackUsername)
	}
	if name == "" {
		name = strconv.FormatInt(userID, 10)
	}
	return fmt.Sprintf(`<a href="tg://user?id=%d">%s</a>`, userID, html.EscapeString(name))
}

// RunTask can run a task.
func RunTask(ctx Context) error {
	now := time.Now()
	text := "你嗦啥，我听不太懂欸……"

	msg := ctx.Message()
	cmd, rest, err := entities.CommandTakeArgs(msg, 1)
	if err != nil {
		return ctx.Reply(text)
	}
	delay, err := util.EvalDuration(cmd.Arg(0))
	if err != nil || delay < time.Second {
		return ctx.Reply(text)
	}
	info := strings.TrimSpace(rest)
	if timerTaskRunner == nil {
		return ctx.Reply("定时任务服务未初始化。")
	}

	if err := timerTaskRunner.AddTask(&store.Task{
		User:     ctx.Sender().Username,
		UserId:   ctx.Sender().ID,
		ChatId:   ctx.Chat().ID,
		Info:     info,
		ExecTime: now.Add(delay).UnixMilli(),
		SetTime:  now.UnixMilli(),
	}); err != nil {
		log.Error("add time task failed", zap.Int64("chat_id", ctx.Chat().ID), zap.Int64("user_id", ctx.Sender().ID), zap.Error(err))
		return ctx.Reply("定时任务保存失败，请稍后再试。")
	}

	text = fmt.Sprintf("好的, 在 %v 后我会来叫你…… <code>%s</code> , 嗯, 不愧是我。", delay, html.EscapeString(info))
	_, err = util.ReplyWithError(ctx, util.RawTgText(text), ModeHTML)
	return err
}
