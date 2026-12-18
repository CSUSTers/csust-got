package inline

import (
	"bytes"
	"csust-got/log"
	"csust-got/util"
	"csust-got/util/urlx"

	"go.uber.org/zap"
	tb "gopkg.in/telebot.v3"
)

// RegisterInlineHandler register inline mode handler
func RegisterInlineHandler(bot *tb.Bot) {
	bot.Handle(tb.OnQuery, handler())
}

func handler() func(ctx tb.Context) error {
	return func(ctx tb.Context) error {
		q := ctx.Query()
		text := q.Text

		exs := urlx.ExtractStr(text)
		log.Debug("extracted urls", zap.String("origin", text), zap.Any("urls", exs))

		buf := bytes.NewBufferString("")
		translatedBuf := bytes.NewBufferString("")
		translated, err := writeAll(buf, translatedBuf, exs)
		if err != nil {
			log.Error("write all error", zap.Error(err))
			return err
		}

		reText := buf.String()

		if reText == "" {
			return ctx.Answer(&tb.QueryResponse{})
		}

		log.Debug("replaced text", zap.String("origin", text), zap.String("replaced", reText))
		results := tb.Results{newArticleResult("发送", reText)}
		if translated {
			translatedText := translatedBuf.String()
			log.Debug("translated text", zap.String("origin", text), zap.String("translated", translatedText))
			results = append(results, newArticleResult("发送（中文翻译）", translatedText))
		}
		err = ctx.Answer(&tb.QueryResponse{Results: results})
		if err != nil {
			log.Error("inline mode answer error", zap.Error(err))
		}
		return nil
	}
}

func newArticleResult(title, text string) *tb.ArticleResult {
	return &tb.ArticleResult{
		ResultBase: tb.ResultBase{
			ParseMode: tb.ModeMarkdownV2,
		},
		Title:       title,
		Description: text,
		Text:        util.EscapeTgMDv2ReservedChars(text),
	}
}

func writeAll(buf, translatedBuf *bytes.Buffer, exs []*urlx.Extra) (bool, error) {
	translated := false
	for _, e := range exs {
		if e.Type != urlx.TypeUrl {
			buf.WriteString(e.Text)
			translatedBuf.WriteString(e.Text)
			continue
		}
		bufStart := buf.Len()
		translatedStart := translatedBuf.Len()
		ok, err := writeUrl(buf, translatedBuf, e)
		if err != nil {
			log.Warn("inline process url failed, keeping original", zap.String("url", e.Text), zap.Error(err))
			buf.Truncate(bufStart)
			translatedBuf.Truncate(translatedStart)
			buf.WriteString(e.Text)
			translatedBuf.WriteString(e.Text)
			continue
		}
		translated = translated || ok
	}
	return translated, nil
}

func writeUrl(buf, translatedBuf *bytes.Buffer, e *urlx.Extra) (bool, error) {
	u := e.Url

	for _, cfg := range urlProcessConfigs {
		if !cfg.needProcess(e) {
			continue
		}
		start := buf.Len()
		if err := cfg.writeUrl(buf, u); err != nil {
			return false, err
		}
		if t, ok := cfg.(translatedUrlProcessor); ok {
			if translatedUrl, translated := t.translatedUrl(u); translated {
				translatedBuf.WriteString(translatedUrl)
				return true, nil
			}
		}
		translatedBuf.Write(buf.Bytes()[start:])
		return false, nil
	}

	buf.WriteString(u.Text)
	translatedBuf.WriteString(u.Text)
	return false, nil
}
