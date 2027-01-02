package util

import (
	"errors"
	"html"
	"math/rand"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"csust-got/config"
	"csust-got/log"

	"github.com/samber/lo"
	"go.uber.org/zap"
	tb "gopkg.in/telebot.v4"
)

// RawTgText marks a Telegram message string as already formatted and safe to send as-is.
type RawTgText string

// TelegramMessageLimit is the maximum text length of one Telegram message in UTF-16 code units.
const TelegramMessageLimit = 4096

// UTF16Len returns the length of s in UTF-16 code units, which is how Telegram measures text.
func UTF16Len(s string) int {
	n := 0
	for _, r := range s {
		if l := utf16.RuneLen(r); l > 0 {
			n += l
		} else {
			n++
		}
	}
	return n
}

// FloodRetryAfter reports whether err is a Telegram flood error and how long Telegram asked to wait.
func FloodRetryAfter(err error) (time.Duration, bool) {
	var flood tb.FloodError
	if !errors.As(err, &flood) {
		return 0, false
	}
	return time.Duration(max(flood.RetryAfter, 1)) * time.Second, true
}

// ParseNumberAndHandleError is used to get a number from string or reply a error msg when get error.
func ParseNumberAndHandleError(m *tb.Message, ns string, rng IRange[int]) (number int, ok bool) {
	// message id is an int-type number
	id, err := strconv.Atoi(ns)
	if err != nil {
		SendReply(m.Chat, "您这数字有点不太对劲啊。要不您回去再瞅瞅？", m)
		return 0, false
	}
	if rng.IsEmpty() || rng.Cover(id) {
		return id, true
	}
	SendReply(m.Chat, "太大或是太小，都不太行。适合的，才是坠吼的。", m)
	return id, false
}

// SendMessage will use the bot to send a message.
func SendMessage(to tb.Recipient, what any, ops ...any) *tb.Message {
	msg, _ := SendMessageWithError(to, what, ops...)
	return msg
}

// SendReply will use the bot to reply a message.
func SendReply(to tb.Recipient, what any, replyMsg *tb.Message, ops ...any) *tb.Message {
	msg, _ := SendReplyWithError(to, what, replyMsg, ops...)
	return msg
}

// SendMessageWithError is same as SendMessage but return error.
func SendMessageWithError(to tb.Recipient, what any, ops ...any) (*tb.Message, error) {
	msg, err := config.BotConfig.Bot.Send(to, normalizeTgMessage(what, ops...), ops...)
	if err != nil {
		log.Error("Can't send message", zap.Error(err))
	}
	return msg, err
}

// EditMessage edit bot's message.
func EditMessage(m *tb.Message, what any, ops ...any) *tb.Message {
	msg, _ := EditMessageWithError(m, what, ops...)
	return msg
}

// EditMessageWithError is same as EditMessage but return error.
func EditMessageWithError(m *tb.Message, what any, ops ...any) (*tb.Message, error) {
	msg, err := config.GetBot().Edit(m, normalizeTgMessage(what, ops...), ops...)
	if err != nil {
		log.Error("Can't edit message", zap.Error(err))
	}
	return msg, err
}

// SendReplyWithError is same as SendReply but return error.
func SendReplyWithError(to tb.Recipient, what any, replyMsg *tb.Message, ops ...any) (*tb.Message, error) {
	if replyMsg != nil && replyMsg.ID != 0 {
		ops = appendReplyOption(ops, replyMsg.ID)
	}
	return SendMessageWithError(to, what, ops...)
}

func appendReplyOption(ops []any, replyMsgID int) []any {
	var replyParams *tb.ReplyParams
	allowWithoutReply := false
	for _, op := range ops {
		switch v := op.(type) {
		case *tb.SendOptions:
			if v != nil {
				allowWithoutReply = v.AllowWithoutReply
				replyParams = v.ReplyParams
			}
		case *tb.ReplyParams:
			replyParams = v
		case tb.Option:
			if v == tb.AllowWithoutReply {
				allowWithoutReply = true
			}
		}
	}
	rp := tb.ReplyParams{MessageID: replyMsgID}
	if replyParams != nil {
		rp = *replyParams
		if rp.MessageID == 0 {
			rp.MessageID = replyMsgID
		}
	}
	if allowWithoutReply {
		rp.AllowWithoutReply = true
	}
	merged := make([]any, len(ops)+1)
	copy(merged, ops)
	merged[len(ops)] = &rp
	return merged
}

// TextCapturer can be implemented by a wrapped tb.Context to capture text replies instead of sending them.
type TextCapturer interface {
	CaptureText(text string)
}

func captureContextText(ctx tb.Context, what any) bool {
	capturer, ok := ctx.(TextCapturer)
	if !ok {
		return false
	}
	switch text := what.(type) {
	case string:
		capturer.CaptureText(text)
		return true
	case RawTgText:
		capturer.CaptureText(string(text))
		return true
	default:
		return false
	}
}

// SendWithError sends a message to the current context recipient.
func SendWithError(ctx tb.Context, what any, ops ...any) (*tb.Message, error) {
	if captureContextText(ctx, what) {
		return nil, nil
	}
	return SendMessageWithError(ctx.Recipient(), what, ops...)
}

// ReplyWithError replies to the current context message.
func ReplyWithError(ctx tb.Context, what any, ops ...any) (*tb.Message, error) {
	if captureContextText(ctx, what) {
		return nil, nil
	}
	return SendReplyWithError(ctx.Chat(), what, ctx.Message(), ops...)
}

// DeleteMessage delete a message.
func DeleteMessage(m *tb.Message) {
	err := config.BotConfig.Bot.Delete(m)
	if err != nil {
		log.Error("Can't delete message", zap.Error(err))
	}
}

// GetName can get user's name.
func GetName(user *tb.User) string {
	if user == nil {
		return ""
	}
	name := user.FirstName
	if user.LastName != "" {
		name += " " + user.LastName
	}
	return name
}

// CanRestrictMembers can check if someone can restrict members.
func CanRestrictMembers(chat *tb.Chat, user *tb.User) bool {
	member, err := config.BotConfig.Bot.ChatMemberOf(chat, user)
	if err != nil {
		log.Error("can get CanRestrictMembers", zap.Int64("chatID", chat.ID),
			zap.Int64("userID", user.ID), zap.Error(err))
		return false
	}
	// Telegram does not list the rights of the owner, who has all of them.
	return member.Role == tb.Creator || member.CanRestrictMembers
}

// RandomChoice - rand one from slice.
func RandomChoice[T any](s []T) T {
	var ret T
	if len(s) == 0 {
		return ret
	}
	idx := rand.Intn(len(s))
	return s[idx]
}

// StringsToInts parse []string to []int64.
func StringsToInts(s []string) []int64 {
	res := make([]int64, 0, len(s))
	for _, v := range s {
		i, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			log.Error("parse str to int failed", zap.String("value", v))
			continue
		}
		res = append(res, i)
	}
	return res
}

// PrivateCommand warp command to private call only.
func PrivateCommand(fn tb.HandlerFunc) tb.HandlerFunc {
	return func(ctx tb.Context) error {
		if ctx.Chat().Type != tb.ChatPrivate {
			return ctx.Reply("这个命令只能私聊使用哦")
		}
		return fn(ctx)
	}
}

// GroupCommand warp command to group call only.
func GroupCommand(fn func(m *tb.Message)) tb.HandlerFunc {
	return func(ctx tb.Context) error {
		if ctx.Chat().Type == tb.ChatPrivate {
			return ctx.Reply("这个命令不支持私聊使用哦")
		}
		fn(ctx.Message())
		return nil
	}
}

// GroupCommandCtx warp command to group call only.
func GroupCommandCtx(fn tb.HandlerFunc) tb.HandlerFunc {
	return func(ctx tb.Context) error {
		if ctx.Chat().Type == tb.ChatPrivate {
			return ctx.Reply("这个命令不支持私聊使用哦")
		}
		return fn(ctx)
	}
}

var reservedChars = []string{"\\", "_", "*", "[", "]", "(", ")", "~", "`", ">", "#", "+", "-", "=", "|", "{", "}", ".", "!"}
var reservedCharsPairs = lo.FlatMap(reservedChars, func(char string, _ int) []string { return []string{char, "\\" + char} })
var escapeReplacer = strings.NewReplacer(reservedCharsPairs...)

// EscapeTgMDv2ReservedChars escape telegram reserved chars
func EscapeTgMDv2ReservedChars(s string) string {
	s = escapeReplacer.Replace(s)
	return s
}

// EscapeTgTextByParseMode escapes Telegram-reserved characters according to the parse mode.
func EscapeTgTextByParseMode(s string, parseMode tb.ParseMode) string {
	switch parseMode {
	case tb.ModeMarkdownV2:
		return EscapeTgMDv2ReservedChars(s)
	case tb.ModeHTML:
		return EscapeTgHTMLReservedChars(s)
	default:
		return s
	}
}

var htmlReservedChars = []string{"<", ">", "&"}
var htmlReservedCharsPairs = lo.FlatMap(htmlReservedChars, func(char string, _ int) []string { return []string{char, html.EscapeString(char)} })
var htmlEscapeReplacer = strings.NewReplacer(htmlReservedCharsPairs...)

// EscapeTgHTMLReservedChars escape telegram reserved chars
func EscapeTgHTMLReservedChars(s string) string {
	s = htmlEscapeReplacer.Replace(s)
	return s
}

func normalizeTgMessage(what any, ops ...any) any {
	switch v := what.(type) {
	case RawTgText:
		return string(v)
	case string:
		return EscapeTgTextByParseMode(v, extractParseMode(ops...))
	default:
		return what
	}
}

func extractParseMode(ops ...any) tb.ParseMode {
	var parseMode tb.ParseMode
	for _, op := range ops {
		switch v := op.(type) {
		case tb.ParseMode:
			if v != "" {
				parseMode = v
			}
		case *tb.SendOptions:
			if v != nil && v.ParseMode != "" {
				parseMode = v.ParseMode
			}
		case tb.SendOptions:
			if v.ParseMode != "" {
				parseMode = v.ParseMode
			}
		}
	}
	return parseMode
}

// ParseKeyValueMapStr parse string format like `key=value` or `key`
func ParseKeyValueMapStr(s string) (key, value string) {
	before, after, ok := strings.Cut(s, "=")
	if ok {
		key = before
		value = after
		return key, value
	}
	return s, ""
}

// AnySlice convert `[]E` to `[]any`(`[]interface{}`).
func AnySlice[E any](s []E) []any {
	ret := make([]any, 0, len(s))
	for _, v := range s {
		ret = append(ret, v)
	}
	return ret
}
