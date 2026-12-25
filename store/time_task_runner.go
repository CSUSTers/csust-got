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
	timeTaskMaxBackoff   = 30 * time.Second
	timeTaskMaxWorkers   = 8
)

// Task is an alias of orm.Task.
type Task = orm.Task

// RawTask is an alias of orm.RawTask.
type RawTask = orm.RawTask

// TaskNonced is an alias of orm.TaskNonced.
type TaskNonced = orm.TaskNonced

// TimeTask polls due tasks durably from Redis and deletes each task only after execution finishes.
type TimeTask struct {
	fn           func(task *Task)
	pollInterval time.Duration
	wake         chan struct{}

	mu       sync.Mutex
	inFlight map[string]struct{}
	started  bool
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

// NewTimeTask creates a new time task runner.
func NewTimeTask(fn func(task *Task)) *TimeTask {
	return &TimeTask{
		fn:           fn,
		pollInterval: timeTaskPollInterval,
		wake:         make(chan struct{}, 1),
		inFlight:     make(map[string]struct{}, timeTaskMaxWorkers),
	}
}

func (t *TimeTask) nudge() {
	select {
	case t.wake <- struct{}{}:
	default:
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
		t.nudge()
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
	cancel := t.cancel
	t.cancel = nil
	t.started = false
	t.mu.Unlock()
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
			more, err := t.pollOnce(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Error("fetch due time tasks failed", zap.Error(err))
				timer.Reset(backoff)
				backoff = min(backoff*2, timeTaskMaxBackoff)
				break
			}
			backoff = t.pollInterval
			if !more {
				timer.Reset(t.pollInterval)
				break
			}
		}
	}
}

func (t *TimeTask) pollOnce(ctx context.Context) (more bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("time task poll panicked", zap.Any("panic", r))
		}
	}()

	t.mu.Lock()
	if len(t.inFlight) >= timeTaskMaxWorkers {
		t.mu.Unlock()
		return false, nil
	}
	skip := make(map[string]struct{}, len(t.inFlight))
	for raw := range t.inFlight {
		skip[raw] = struct{}{}
	}
	t.mu.Unlock()

	fetchCtx, cancelFetch := context.WithTimeout(ctx, 5*time.Second)
	defer cancelFetch()
	tasks, fetched, err := orm.FetchDueTasks(fetchCtx, time.Now().UnixMilli(), timeTaskMaxWorkers)
	if err != nil {
		return false, err
	}

	for _, rawTask := range tasks {
		if ctx.Err() != nil {
			return false, nil
		}
		if _, exists := skip[rawTask.Raw]; exists {
			continue
		}
		t.mu.Lock()
		if len(t.inFlight) >= timeTaskMaxWorkers {
			t.mu.Unlock()
			return false, nil
		}
		t.inFlight[rawTask.Raw] = struct{}{}
		t.mu.Unlock()

		t.dispatch(rawTask)
	}

	t.mu.Lock()
	hasFree := len(t.inFlight) < timeTaskMaxWorkers
	t.mu.Unlock()
	return hasFree && fetched >= timeTaskMaxWorkers, nil
}

func (t *TimeTask) dispatch(rawTask *RawTask) {
	t.wg.Add(1)
	go func() {
		deleted := false
		defer func() {
			t.mu.Lock()
			delete(t.inFlight, rawTask.Raw)
			t.mu.Unlock()
			if deleted {
				t.nudge()
			}
			t.wg.Done()
		}()

		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Error("time task callback panicked", zap.Any("panic", r), zap.Any("task", &rawTask.Task))
				}
			}()
			if t.fn != nil {
				task := rawTask.Task
				t.fn(&task)
			}
		}()

		deleteCtx, cancelDelete := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelDelete()
		if err := orm.DeleteTask(deleteCtx, rawTask.Raw); err != nil {
			log.Error("delete completed time task failed", zap.Error(err), zap.Any("task", &rawTask.Task))
			return
		}
		deleted = true
	}()
}
