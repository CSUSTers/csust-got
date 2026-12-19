package store

import (
	"context"
	"csust-got/log"
	"csust-got/orm"
	"sync"
	"time"

	"go.uber.org/zap"
)

// TaskDeadTime is how long an overdue task stays eligible after startup before being pruned.
const TaskDeadTime = time.Hour * 6

const (
	timeTaskPollInterval = time.Second
	timeTaskClaimBatch   = 100
	timeTaskMaxBackoff   = 30 * time.Second
	timeTaskMaxWorkers   = 8
)

// Task is an alias of orm.Task.
type Task = orm.Task

// RawTask is an alias of orm.RawTask.
type RawTask = orm.RawTask

// TaskNonced is an alias of orm.TaskNonced.
type TaskNonced = orm.TaskNonced

// TimeTask polls due tasks durably from Redis and executes callbacks with bounded concurrency.
type TimeTask struct {
	fn           func(task *Task)
	pollInterval time.Duration
	wake         chan struct{}
	sem          chan struct{}

	mu      sync.Mutex
	started bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewTimeTask creates a new time task runner.
func NewTimeTask(fn func(task *Task)) *TimeTask {
	return &TimeTask{
		fn:           fn,
		pollInterval: timeTaskPollInterval,
		wake:         make(chan struct{}, 1),
		sem:          make(chan struct{}, timeTaskMaxWorkers),
	}
}

// AddTask persists a task to Redis before returning and nudges the poller when due soon.
func (t *TimeTask) AddTask(task *Task) error {
	if task == nil {
		return nil
	}
	if err := orm.AddTasks(orm.NewTaskNonced(task)); err != nil {
		return err
	}
	if task.ExecTime <= time.Now().UnixMilli() {
		select {
		case t.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// Start prunes tasks expired beyond TaskDeadTime synchronously and then starts the poller loop.
func (t *TimeTask) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}

	t.mu.Lock()
	if t.started {
		t.mu.Unlock()
		return
	}
	cutoff := time.Now().Add(-TaskDeadTime).UnixMilli()
	if pruned, err := orm.PruneExpiredTasks(ctx, cutoff); err != nil {
		log.Error("prune expired time tasks failed", zap.Error(err))
	} else if pruned > 0 {
		log.Info("pruned expired time tasks on startup", zap.Int64("count", pruned))
	}
	runCtx, cancel := context.WithCancel(ctx)
	t.cancel = cancel
	t.started = true
	t.wg.Add(1)
	t.mu.Unlock()

	go t.pollLoop(runCtx)
}

// Stop stops the poller and waits for all in-flight task callbacks to finish.
func (t *TimeTask) Stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	cancel := t.cancel
	t.cancel = nil
	t.started = false
	if cancel != nil {
		cancel()
	}
	t.wg.Wait()
}

func (t *TimeTask) pollLoop(ctx context.Context) {
	defer t.wg.Done()

	backoff := t.pollInterval
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-t.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}

		for {
			if ctx.Err() != nil {
				return
			}
			claimed, err := t.pollOnce(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Error("claim due time tasks failed", zap.Error(err))
				timer.Reset(backoff)
				backoff = min(backoff*2, timeTaskMaxBackoff)
				break
			}
			backoff = t.pollInterval
			if claimed < timeTaskClaimBatch {
				timer.Reset(t.pollInterval)
				break
			}
		}
	}
}

func (t *TimeTask) pollOnce(ctx context.Context) (claimed int, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("time task poll panicked", zap.Any("panic", r))
		}
	}()

	claimCtx, cancelClaim := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelClaim()
	tasks, claimed, err := orm.ClaimDueTasks(claimCtx, time.Now().UnixMilli(), timeTaskClaimBatch)
	if err != nil {
		return 0, err
	}
	for _, rawTask := range tasks {
		task := rawTask.Task
		t.dispatch(&task)
	}
	return claimed, nil
}

func (t *TimeTask) dispatch(task *Task) {
	t.sem <- struct{}{}
	t.wg.Add(1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error("time task callback panicked", zap.Any("panic", r), zap.Any("task", task))
			}
			<-t.sem
			t.wg.Done()
		}()
		if t.fn != nil {
			t.fn(task)
		}
	}()
}
