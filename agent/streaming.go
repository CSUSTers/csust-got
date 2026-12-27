package agentv3

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"csust-got/config"
	"csust-got/util"

	"github.com/cloudwego/eino/schema"
	"github.com/samber/lo"
	"go.uber.org/zap"
	tb "gopkg.in/telebot.v4"
)

type telegramResponseResult struct {
	response string
	rich     bool
	sent     *tb.Message
	// delivered is the last message proven to carry final content; deliveredAll lists every final message in order.
	delivered    *tb.Message
	deliveredAll []*tb.Message
	partial      *telegramPartialDelivery
}

// add appends a further text to an answer.
func (r *telegramResponseResult) add(text telegramResponseResult) {
	newVisible := text.response
	if text.partial != nil {
		newVisible = text.partial.visible
	}
	oldVisible := r.response
	if r.partial != nil {
		oldVisible = r.partial.visible
	}
	text.response = strings.TrimSpace(r.response + "\n\n" + text.response)
	text.deliveredAll = slices.Concat(r.deliveredAll, text.deliveredAll)
	text.rich = text.rich || r.rich
	if r.partial != nil || text.partial != nil {
		merged := telegramPartialDelivery{}
		if r.partial != nil {
			merged = *r.partial
		}
		if text.partial != nil {
			merged.sent += text.partial.sent
			merged.total += text.partial.total
		}
		merged.visible = strings.TrimSpace(oldVisible + "\n\n" + newVisible)
		text.partial = &merged
	}
	*r = text
}

// begun reports whether a part of the answer is out.
func (r *telegramResponseResult) begun() bool { return r.response != "" || r.sent != nil }

// telegramPartialDelivery records a final reply cut short after its first sent chunks;
// visible joins the raw text of those chunks.
type telegramPartialDelivery struct {
	sent    int
	total   int
	visible string
}

func newTelegramPartialDelivery(chunks []telegramChunk, sent int) *telegramPartialDelivery {
	if sent <= 0 || sent >= len(chunks) {
		return nil
	}
	visible := strings.Join(lo.Map(chunks[:sent], func(chunk telegramChunk, _ int) string { return chunk.raw }), "\n")
	return &telegramPartialDelivery{sent: sent, total: len(chunks), visible: visible}
}

func streamToTelegramWithDelivery(
	ctx context.Context,
	tbCtx tb.Context,
	reader *schema.StreamReader[*schema.Message],
	format *config.AgentOutputConfig,
	existingMsg *tb.Message,
) (telegramResponseResult, error) {
	tc := GetTurnContext(ctx) // may be nil outside agent handling
	sp := &streamProcessor{
		ctx:            ctx,
		tbCtx:          tbCtx,
		reader:         reader,
		format:         format,
		sentenceDelims: config.BotConfig.SentenceDelimiters,
		editInterval:   getEditInterval(format),
		done:           make(chan struct{}),
		tc:             tc,
	}

	response, _, sent, err := sp.process(existingMsg)
	return telegramResponseResult{response: response, sent: sent, delivered: sp.deliveredMsg, deliveredAll: sp.deliveredMsgs, partial: sp.partial}, err
}

// telegramTextSender is the subset of *tb.Bot used to deliver text; tests substitute fakes.
type telegramTextSender interface {
	Send(to tb.Recipient, what any, opts ...any) (*tb.Message, error)
	Edit(msg tb.Editable, what any, opts ...any) (*tb.Message, error)
}

// streamProcessor manages the streaming output lifecycle.
type streamProcessor struct {
	ctx            context.Context
	tbCtx          tb.Context
	reader         *schema.StreamReader[*schema.Message]
	format         *config.AgentOutputConfig
	sender         telegramTextSender
	now            func() time.Time
	sentenceDelims []string
	editInterval   time.Duration

	// State protected by mutex
	mu               sync.RWMutex
	fullResponse     strings.Builder
	reasoningContent strings.Builder
	placeholderMsg   *tb.Message
	deliveredMsg     *tb.Message
	deliveredMsgs    []*tb.Message
	partial          *telegramPartialDelivery
	tc               *TurnContext // For editMu locking and lifecycle flags
	deleteOnError    bool

	// Edit dedupe and flood backoff state, protected by editStateMu
	editStateMu       sync.Mutex
	lastSentFormatted string
	lastSentVersion   uint64
	lastEditAttempt   time.Time
	floodNotBefore    time.Time
	floodBackoff      time.Duration

	// Ticker control
	done chan struct{}
	wg   sync.WaitGroup
}

const (
	defaultEditInterval         = 3 * time.Second
	streamingEditBackoffCap     = 10 * time.Second
	telegramFloodRetryCap       = 60 * time.Second
	streamControlClearOutputKey = "csust-got:clear-stream-output"
)

var errTelegramDeliveryNoChat = errors.New("agentv3: no target chat for delivery")

var telegramFloodSleep = func(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func newClearStreamOutputMessage() *schema.Message {
	return &schema.Message{Extra: map[string]any{streamControlClearOutputKey: true}}
}

func isClearStreamOutputMessage(msg *schema.Message) bool {
	if msg == nil || msg.Extra == nil {
		return false
	}
	shouldClear, _ := msg.Extra[streamControlClearOutputKey].(bool)
	return shouldClear
}

func getEditInterval(format *config.AgentOutputConfig) time.Duration {
	d := format.GetEditInterval()
	if d <= 0 {
		d = defaultEditInterval
	}
	return d
}

// process is the main streaming loop.
func (sp *streamProcessor) process(existingMsg *tb.Message) (string, string, *tb.Message, error) {
	if existingMsg != nil {
		// Reuse existing progress placeholder message
		sp.placeholderMsg = existingMsg
	} else {
		// Send new placeholder message
		parseMode := GetParseMode(sp.format)
		sent, err := util.SendReplyWithError(
			sp.tbCtx.Chat(),
			"...",
			sp.tbCtx.Message(),
			&tb.SendOptions{ParseMode: parseMode},
		)
		if err != nil {
			return "", "", nil, err
		}
		sp.placeholderMsg = sent
		if sp.tc != nil {
			sp.tc.SetProgressMsg(sent)
		}
		bot, _ := sp.tbCtx.Bot().(*tb.Bot)
		RecordProcessMessage(bot, sent, sp.tbCtx.Message())
	}
	// Start periodic update ticker
	ticker := time.NewTicker(sp.editInterval)
	defer ticker.Stop()
	sp.wg.Add(1)
	go sp.tickerLoop(ticker)
	for {
		msg, recvErr := sp.reader.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			close(sp.done)
			sp.wg.Wait()
			if sp.shouldDeletePlaceholderOnStreamError() {
				sp.deletePlaceholderAfterClearedStreamError()
			}
			return sp.getResponse(), sp.getReasoning(), sp.placeholderMsg, recvErr
		}
		sp.processChunk(msg)
	}
	// Signal ticker to stop
	close(sp.done)
	sp.wg.Wait()
	// Finalize
	return sp.finalize()
}

// tickerLoop periodically updates the Telegram message.
func (sp *streamProcessor) tickerLoop(ticker *time.Ticker) {
	defer sp.wg.Done()
	for {
		select {
		case <-sp.done:
			return
		case <-sp.ctx.Done():
			return
		case <-ticker.C:
			sp.updateMessage()
		}
	}
}

// processChunk handles a single streamed message chunk.
func (sp *streamProcessor) processChunk(msg *schema.Message) {
	if msg == nil {
		return
	}

	sp.mu.Lock()
	defer sp.mu.Unlock()

	if isClearStreamOutputMessage(msg) {
		sp.fullResponse.Reset()
		sp.reasoningContent.Reset()
		sp.deleteOnError = sp.placeholderMsg != nil
		return
	}

	if msg.Content != "" {
		sp.fullResponse.WriteString(msg.Content)
	}
	if msg.ReasoningContent != "" {
		sp.reasoningContent.WriteString(unquoteJSONString(msg.ReasoningContent))
	}
}

func (sp *streamProcessor) shouldDeletePlaceholderOnStreamError() bool {
	sp.mu.RLock()
	defer sp.mu.RUnlock()
	return sp.deleteOnError
}

func (sp *streamProcessor) deletePlaceholderAfterClearedStreamError() {
	sp.mu.Lock()
	sp.fullResponse.Reset()
	sp.reasoningContent.Reset()
	sp.deleteOnError = false
	sp.mu.Unlock()
	if sp.placeholderMsg == nil || sp.placeholderMsg.Chat == nil {
		sp.placeholderMsg = nil
		if sp.tc != nil {
			sp.tc.SetProgressMsg(nil)
		}
		return
	}
	if bot := sp.tbCtx.Bot(); bot != nil {
		if err := bot.Delete(sp.placeholderMsg); err != nil {
			zap.L().Debug("agentv3: failed to delete cleared streaming placeholder", zap.Error(err))
		}
	}
	sp.placeholderMsg = nil
	if sp.tc != nil {
		sp.tc.SetProgressMsg(nil)
	}
}

// unquoteJSONString attempts to decode a JSON-encoded string value.
// The eino library's populateRCFromExtra converts json.RawMessage to string
// via string(), which preserves JSON string delimiters (quotes) and escape
// sequences. This function reverses that by JSON-unmarshalling if the value
// looks like a JSON string.
func unquoteJSONString(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var unquoted string
		if err := json.Unmarshal([]byte(s), &unquoted); err == nil {
			return unquoted
		}
	}
	return s
}

// updateMessage edits the placeholder message with current content.
func (sp *streamProcessor) updateMessage() {
	sp.mu.RLock()
	text := sp.fullResponse.String()
	reason := sp.reasoningContent.String()
	sp.mu.RUnlock()

	if len(text) == 0 && len(reason) == 0 {
		return
	}

	// Find a sentence boundary for clean display
	displayText := text
	if len(sp.sentenceDelims) > 0 {
		if idx := findLastSentenceDelimiter(text, sp.sentenceDelims); idx > 0 {
			displayText = text[:idx]
		}
	}

	preview := tailTelegramPreview(displayText, reason, sp.format, telegramMessageLimit)
	if preview.formatted == "" {
		return
	}

	_, _ = sp.editPlaceholder(preview, false)
}

// finalize sends the final complete message and sets the finalized lifecycle flag.
func (sp *streamProcessor) finalize() (string, string, *tb.Message, error) {
	sp.deliveredMsg = nil
	sp.deliveredMsgs = nil
	sp.partial = nil
	text := sp.getResponse()
	reason := sp.getReasoning()
	if text == "" && reason == "" {
		if sp.tc != nil {
			sp.tc.finalized.Store(true)
		}
		return "", "", sp.placeholderMsg, nil
	}
	if err := sp.deliverPlainFinal(text, reason); err != nil {
		if sp.shouldDeletePlaceholderOnStreamError() {
			sp.deletePlaceholderAfterClearedStreamError()
			return "", "", nil, err
		}
		return text, reason, sp.placeholderMsg, err
	}
	if sp.tc != nil {
		sp.tc.finalized.Store(true)
	}
	return text, reason, sp.finalSent(), nil
}

// deliverPlainFinal edits the placeholder with the first chunk of the final text and sends any further chunks as replies.
func (sp *streamProcessor) deliverPlainFinal(text, reason string) error {
	chunks := formatTelegramChunks(splitOutputWithReason(text, reason, sp.format), sp.format, telegramMessageLimit)
	if len(chunks) == 0 || sp.placeholderMsg == nil {
		return nil
	}
	delivered, sent, err := sp.deliverer().deliverChunks(chunks, sp.placeholderMsg, func(chunk telegramChunk) (*tb.Message, error) {
		return sp.editPlaceholder(chunk, true)
	})
	if err != nil {
		return err
	}
	sp.deliveredMsgs = delivered
	sp.partial = newTelegramPartialDelivery(chunks, sent)
	if len(delivered) > 0 {
		sp.deliveredMsg = delivered[len(delivered)-1]
	}
	return nil
}

func (sp *streamProcessor) finalSent() *tb.Message {
	if len(sp.deliveredMsgs) > 1 {
		return sp.deliveredMsgs[len(sp.deliveredMsgs)-1]
	}
	return sp.placeholderMsg
}

func (sp *streamProcessor) textSender() telegramTextSender {
	if sp.sender != nil {
		return sp.sender
	}
	return sp.tbCtx.Bot()
}

func (sp *streamProcessor) clock() time.Time {
	if sp.now != nil {
		return sp.now()
	}
	return time.Now()
}

func (sp *streamProcessor) deliverer() telegramDeliverer {
	return telegramDeliverer{ctx: sp.ctx, sender: sp.textSender(), format: sp.format, chat: sp.targetChat(), topic: telegramTopicID(sp.tbCtx.Message())}
}

func (sp *streamProcessor) targetChat() *tb.Chat {
	if sp.placeholderMsg != nil && sp.placeholderMsg.Chat != nil && sp.placeholderMsg.Chat.ID != 0 {
		return sp.placeholderMsg.Chat
	}
	return sp.tbCtx.Chat()
}

// editPlaceholder edits the placeholder message with new content and returns the delivery proof.
// Periodic ticks skip text the stream itself already sent unless another writer (update_progress)
// has overwritten the placeholder since; a final (force) edit is always issued so the proof comes
// from Telegram ("message is not modified" counts as delivered), and it waits out one flood window
// before giving up. Flood errors pause periodic edits and widen the edit interval.
// If a TurnContext is available, uses editMu to prevent races with update_progress.
func (sp *streamProcessor) editPlaceholder(chunk telegramChunk, force bool) (*tb.Message, error) {
	if sp.placeholderMsg == nil || chunk.formatted == "" {
		return nil, nil
	}

	if sp.tc != nil {
		sp.tc.editMu.Lock()
		defer sp.tc.editMu.Unlock()
	}
	sp.editStateMu.Lock()
	defer sp.editStateMu.Unlock()

	version := sp.tc.placeholderContentVersion()
	if !force && chunk.formatted == sp.lastSentFormatted && version == sp.lastSentVersion {
		return sp.placeholderMsg, nil
	}
	now := sp.clock()
	if !force && !sp.editGateOpen(now) {
		return nil, nil
	}
	sp.lastEditAttempt = now
	if sp.tc != nil {
		sp.tc.MarkEdited()
	}

	proof, err := sp.deliverer().editChunk(sp.placeholderMsg, chunk, force)
	if err != nil {
		if wait, flooded := util.FloodRetryAfter(err); flooded {
			sp.recordFlood(now, wait)
			zap.L().Warn("agentv3: telegram flood limit hit while editing streaming message",
				zap.Duration("retry_after", wait),
				zap.Duration("edit_backoff", sp.floodBackoff),
			)
		} else {
			zap.L().Debug("agentv3: failed to edit streaming message", zap.Error(err))
		}
		return nil, err
	}
	sp.lastSentFormatted = chunk.formatted
	sp.lastSentVersion = version
	sp.floodNotBefore = time.Time{}
	sp.floodBackoff = 0
	sp.mu.Lock()
	sp.deleteOnError = false
	sp.mu.Unlock()
	return proof, nil
}

func (sp *streamProcessor) editGateOpen(now time.Time) bool {
	if now.Before(sp.floodNotBefore) {
		return false
	}
	interval := sp.editInterval
	if sp.floodBackoff > interval {
		interval = sp.floodBackoff
	}
	if sp.tc != nil {
		return sp.tc.ShouldAllowEdit(interval)
	}
	if sp.floodBackoff <= 0 || sp.lastEditAttempt.IsZero() {
		return true
	}
	return now.Sub(sp.lastEditAttempt) >= interval
}

func (sp *streamProcessor) recordFlood(now time.Time, wait time.Duration) {
	sp.floodNotBefore = now.Add(wait)
	base := max(sp.floodBackoff, sp.editInterval, time.Second)
	sp.floodBackoff = min(base*2, streamingEditBackoffCap)
}

// getResponse returns the accumulated response text.
func (sp *streamProcessor) getResponse() string {
	sp.mu.RLock()
	defer sp.mu.RUnlock()
	return sp.fullResponse.String()
}

// getReasoning returns the accumulated reasoning content.
func (sp *streamProcessor) getReasoning() string {
	sp.mu.RLock()
	defer sp.mu.RUnlock()
	return sp.reasoningContent.String()
}

// telegramDeliverer sends final text with flood retry, raw-text fallback and chunking.
type telegramDeliverer struct {
	ctx    context.Context
	sender telegramTextSender
	format *config.AgentOutputConfig
	chat   *tb.Chat
	topic  int
}

func (d telegramDeliverer) context() context.Context {
	if d.ctx != nil {
		return d.ctx
	}
	return context.Background()
}

// withFloodRetry runs op and, when Telegram answers with a flood error and waitOnFlood is set,
// waits out the requested window (capped) once before retrying.
func (d telegramDeliverer) withFloodRetry(waitOnFlood bool, op func() (*tb.Message, error)) (*tb.Message, error) {
	sent, err := op()
	wait, flooded := util.FloodRetryAfter(err)
	if !flooded || !waitOnFlood {
		return sent, err
	}
	zap.L().Warn("agentv3: telegram flood limit hit during final delivery, waiting before retry", zap.Duration("retry_after", wait))
	if sleepErr := telegramFloodSleep(d.context(), min(wait, telegramFloodRetryCap)); sleepErr != nil {
		return nil, errors.Join(err, sleepErr)
	}
	return op()
}

// editChunk edits target with the formatted chunk, falling back to the raw text when formatting is rejected.
func (d telegramDeliverer) editChunk(target *tb.Message, chunk telegramChunk, waitOnFlood bool) (*tb.Message, error) {
	edited, err := d.withFloodRetry(waitOnFlood, func() (*tb.Message, error) {
		return d.sender.Edit(target, chunk.formatted, &tb.SendOptions{ParseMode: GetParseMode(d.format)})
	})
	proof, err := telegramDeliveryProof(edited, target, err)
	if err == nil {
		return proof, nil
	}
	if _, flooded := util.FloodRetryAfter(err); flooded || chunk.raw == "" {
		return nil, err
	}
	zap.L().Debug("agentv3: formatted edit rejected, retrying with raw text", zap.Error(err))
	edited, err = d.withFloodRetry(waitOnFlood, func() (*tb.Message, error) {
		return d.sender.Edit(target, chunk.raw, &tb.SendOptions{ParseMode: tb.ModeDefault})
	})
	return telegramDeliveryProof(edited, target, err)
}

// sendChunk sends the formatted chunk as a reply, falling back to the raw text when formatting is rejected.
func (d telegramDeliverer) sendChunk(replyTo *tb.Message, chunk telegramChunk, waitOnFlood bool) (*tb.Message, error) {
	if d.chat == nil {
		return nil, errTelegramDeliveryNoChat
	}
	opts := func(mode tb.ParseMode) *tb.SendOptions {
		o := &tb.SendOptions{ParseMode: mode, ThreadID: d.topic}
		if replyTo != nil && replyTo.ID != 0 {
			o.ReplyParams = &tb.ReplyParams{MessageID: replyTo.ID, AllowWithoutReply: true}
		}
		return o
	}
	sent, err := d.withFloodRetry(waitOnFlood, func() (*tb.Message, error) {
		return d.sender.Send(d.chat, chunk.formatted, opts(GetParseMode(d.format)))
	})
	if err == nil {
		return telegramDeliveryProof(sent, nil, nil)
	}
	if _, flooded := util.FloodRetryAfter(err); flooded || chunk.raw == "" {
		return nil, err
	}
	zap.L().Debug("agentv3: formatted send rejected, retrying with raw text", zap.Error(err))
	sent, err = d.withFloodRetry(waitOnFlood, func() (*tb.Message, error) {
		return d.sender.Send(d.chat, chunk.raw, opts(tb.ModeDefault))
	})
	return telegramDeliveryProof(sent, nil, err)
}

// deliverChunks delivers the first chunk through first and every later chunk as a reply to the previous one.
// It stops at the first chunk that still fails after its retries. When nothing was proven delivered the error
// is returned; otherwise the chunks the user already sees are the delivery proof and no error is returned, so
// the turn stays continuable (deleting them would destroy content already read) and a short notice is sent.
// An accepted call that yields no usable message is not an error, it simply contributes no proof.
// sent counts the leading chunks Telegram accepted.
func (d telegramDeliverer) deliverChunks(chunks []telegramChunk, replyTo *tb.Message, first func(telegramChunk) (*tb.Message, error)) ([]*tb.Message, int, error) {
	delivered := make([]*tb.Message, 0, len(chunks))
	for i, chunk := range chunks {
		var msg *tb.Message
		var err error
		if i == 0 {
			msg, err = first(chunk)
		} else {
			msg, err = d.sendChunk(replyTo, chunk, true)
		}
		if err != nil {
			if len(delivered) == 0 {
				return nil, 0, err
			}
			d.notifyPartialDelivery(delivered[len(delivered)-1], i, len(chunks), err)
			return delivered, i, nil
		}
		if msg != nil {
			delivered = append(delivered, msg)
			replyTo = msg
		}
	}
	return delivered, len(chunks), nil
}

const telegramPartialDeliveryNotice = "后续内容发送失败，可回复上一条继续"

// notifyPartialDelivery logs a final reply cut short at chunk failed and best-effort tells the user,
// replying to the last delivered chunk because that message is what continues the session.
func (d telegramDeliverer) notifyPartialDelivery(last *tb.Message, failed, total int, cause error) {
	zap.L().Warn("agentv3: final reply only partially delivered",
		zap.Int("failed_chunk", failed), zap.Int("chunks", total), zap.Int("last_delivered_id", last.ID), zap.Error(cause))
	if d.chat == nil {
		return
	}
	opts := &tb.SendOptions{ThreadID: d.topic}
	if last != nil && last.ID != 0 {
		opts.ReplyParams = &tb.ReplyParams{MessageID: last.ID, AllowWithoutReply: true}
	}
	if _, err := d.sender.Send(d.chat, telegramPartialDeliveryNotice, opts); err != nil {
		zap.L().Debug("agentv3: failed to send partial delivery notice", zap.Error(err))
	}
}

// sendTelegramAnswer sends an answer in reply to the question, in several messages if it is too long for one.
func sendTelegramAnswer(ctx context.Context, sender telegramTextSender, question *tb.Message, parts outputParts, format *config.AgentOutputConfig) (telegramResponseResult, error) {
	chunks := formatTelegramChunks(parts, format, telegramMessageLimit)
	if len(chunks) == 0 {
		return telegramResponseResult{}, errEmptyFinalResponse
	}
	d := telegramDeliverer{ctx: ctx, sender: sender, format: format, chat: question.Chat, topic: telegramTopicID(question)}
	delivered, sent, err := d.deliverChunks(chunks, question, func(chunk telegramChunk) (*tb.Message, error) {
		return d.sendChunk(question, chunk, true)
	})
	if err != nil {
		return telegramResponseResult{}, err
	}
	result := telegramResponseResult{response: parts.payload, deliveredAll: delivered, partial: newTelegramPartialDelivery(chunks, sent)}
	if len(delivered) > 0 {
		result.sent = delivered[len(delivered)-1]
	}
	if len(delivered) == 1 {
		result.sent.Text = parts.payload
	}
	return result, nil
}

func telegramDeliveryProof(sent, editTarget *tb.Message, err error) (*tb.Message, error) {
	if editTarget != nil && (errors.Is(err, tb.ErrMessageNotModified) || errors.Is(err, tb.ErrSameMessageContent)) {
		// Telegram confirms the requested final content is already on this message.
		sent, err = editTarget, nil
	}
	if err != nil || sent == nil || sent.ID <= 0 {
		return nil, err
	}
	return sent, nil
}
