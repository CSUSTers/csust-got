package store

import (
	"context"
	"sync"
	"time"

	. "gopkg.in/telebot.v3"
)

var (
	// ByeWorldQueue is a queue to delete message from `bye_world` command.
	ByeWorldQueue TaskQueue[*Message]

	queuesMu       sync.Mutex
	byeWorldCloser func()
)

// InitQueues initializes all background queues bound to ctx.
func InitQueues(ctx context.Context, bot *Bot) {
	queuesMu.Lock()
	defer queuesMu.Unlock()
	if byeWorldCloser != nil {
		byeWorldCloser()
		byeWorldCloser = nil
	}
	q := NewDeleteMsgQueue(ctx, "bye_world", bot)
	ByeWorldQueue = q
	byeWorldCloser = q.Close
}

// CloseQueues stops all initialized background queues and waits for them to exit.
func CloseQueues() {
	queuesMu.Lock()
	closer := byeWorldCloser
	byeWorldCloser = nil
	queuesMu.Unlock()
	if closer != nil {
		closer()
	}
}

// TaskQueue is a queue to process tasks.
type TaskQueue[T any] interface {
	// Push adds a task to the timer.
	Push(task T, runAt time.Time) error

	// Cancel removes a task from the timer.
	Cancel(task T) error
}
