package store

import (
	"context"
	"csust-got/log"
	"csust-got/orm"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"
	. "gopkg.in/telebot.v3"
)

const (
	deleteMsgBatchSize      = 100
	deleteMsgPollInterval   = time.Second
	deleteMsgMaxBackoff     = 30 * time.Second
	deleteMsgMaxRetries     = 3
	deleteMsgRetryBaseDelay = 5 * time.Second
)

type deleteMsgPayload struct {
	ChatID int64 `json:"chat_id"`
	MsgID  int   `json:"msg_id"`
	Retry  int   `json:"retry,omitempty"`
}

type deleteMsgItem struct {
	msg   *Message
	retry int
}

// DeleteMsgQueue is a queue to delete messages at a scheduled time.
type DeleteMsgQueue struct {
	bot       *Bot
	queueName string

	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
}

// Push adds a minimal message reference to the delete queue.
func (q *DeleteMsgQueue) Push(m *Message, delAt time.Time) error {
	if m == nil || m.Chat == nil || m.ID == 0 {
		return orm.ErrMessageIsNil
	}
	return orm.PushQueue(q.queueName, deleteMsgPayload{
		ChatID: m.Chat.ID,
		MsgID:  m.ID,
	}, delAt.Unix())
}

// Cancel removes a message reference from the delete queue.
func (q *DeleteMsgQueue) Cancel(m *Message) error {
	if m == nil || m.Chat == nil || m.ID == 0 {
		return nil
	}
	return orm.RemoveFromQueue(q.queueName, deleteMsgPayload{
		ChatID: m.Chat.ID,
		MsgID:  m.ID,
	})
}

func (q *DeleteMsgQueue) fetch(ctx context.Context) ([]deleteMsgItem, int, error) {
	popCtx, cancelPop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelPop()
	raws, err := orm.PopQueue(popCtx, q.queueName, 0, time.Now().Unix(), deleteMsgBatchSize)
	if err != nil {
		return nil, 0, err
	}
	items := make([]deleteMsgItem, 0, len(raws))
	for _, raw := range raws {
		item, ok := decodeDeleteMsgItem(raw)
		if !ok {
			log.Error("unmarshal delete queue item failed", zap.String("queue", q.queueName), zap.String("raw", raw))
			continue
		}
		items = append(items, item)
	}
	return items, len(raws), nil
}

func decodeDeleteMsgItem(raw string) (deleteMsgItem, bool) {
	var p deleteMsgPayload
	if err := json.Unmarshal([]byte(raw), &p); err == nil && p.ChatID != 0 && p.MsgID != 0 {
		return deleteMsgItem{
			msg: &Message{
				ID:   p.MsgID,
				Chat: &Chat{ID: p.ChatID},
			},
			retry: p.Retry,
		}, true
	}
	var m Message
	if err := json.Unmarshal([]byte(raw), &m); err == nil && m.Chat != nil && m.ID != 0 {
		return deleteMsgItem{msg: &m}, true
	}
	return deleteMsgItem{}, false
}

func (q *DeleteMsgQueue) process(m *Message) error {
	if m == nil || m.Chat == nil || q.bot == nil {
		return nil
	}
	log.Info("delete message by byeWorld", zap.Int64("chat_id", m.Chat.ID), zap.Int("message_id", m.ID))
	return q.bot.Delete(m)
}

func (q *DeleteMsgQueue) handleItem(item deleteMsgItem) {
	err := q.process(item.msg)
	if err == nil {
		return
	}
	log.Error("process delete msg queue error", zap.String("queue", q.queueName), zap.Error(err))

	retryable, retryAfter := isRetryableDeleteErr(err)
	if !retryable || item.retry >= deleteMsgMaxRetries || item.msg == nil || item.msg.Chat == nil {
		return
	}
	delay := max(retryAfter, deleteMsgRetryBaseDelay<<item.retry)
	reErr := orm.PushQueue(q.queueName, deleteMsgPayload{
		ChatID: item.msg.Chat.ID,
		MsgID:  item.msg.ID,
		Retry:  item.retry + 1,
	}, time.Now().Add(delay).Unix())
	if reErr != nil {
		log.Error("re-enqueue delete msg failed", zap.String("queue", q.queueName), zap.Error(reErr))
	}
}

func isRetryableDeleteErr(err error) (bool, time.Duration) {
	if err == nil {
		return false, 0
	}
	var floodErr FloodError
	if errors.As(err, &floodErr) {
		return true, time.Duration(max(floodErr.RetryAfter, 1)) * time.Second
	}
	var apiErr *Error
	if errors.As(err, &apiErr) {
		if apiErr.Code >= 400 && apiErr.Code < 500 && apiErr.Code != 429 {
			return false, 0
		}
		return true, 0
	}
	return true, 0
}

func (q *DeleteMsgQueue) loop(ctx context.Context) {
	defer q.wg.Done()
	backoff := deleteMsgPollInterval
	timer := time.NewTimer(deleteMsgPollInterval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		for {
			if ctx.Err() != nil {
				return
			}
			items, popped, err := q.fetch(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Error("fetch delete msg queue error", zap.String("queue", q.queueName), zap.Error(err))
				timer.Reset(backoff)
				backoff = min(backoff*2, deleteMsgMaxBackoff)
				break
			}
			backoff = deleteMsgPollInterval
			for _, item := range items {
				q.handleItem(item)
			}
			if popped < deleteMsgBatchSize {
				timer.Reset(deleteMsgPollInterval)
				break
			}
		}
	}
}

// Close stops the background queue worker and waits for it to exit.
func (q *DeleteMsgQueue) Close() {
	q.closeOnce.Do(func() {
		if q.cancel != nil {
			q.cancel()
		}
		q.wg.Wait()
	})
}

// NewDeleteMsgQueue creates and starts a delete message queue bound to ctx.
func NewDeleteMsgQueue(ctx context.Context, queueName string, bot *Bot) *DeleteMsgQueue {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	q := &DeleteMsgQueue{
		bot:       bot,
		queueName: queueName,
		cancel:    cancel,
	}
	q.wg.Add(1)
	go q.loop(runCtx)
	return q
}
