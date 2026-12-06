package orm

import (
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"csust-got/cronjob"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dueCandidateForTask(t *testing.T, store cronjob.Store, task cronjob.Task, now time.Time) cronjob.Candidate {
	t.Helper()
	candidates, err := store.Due(t.Context(), cronjob.DueRequest{Coordinator: task.Scope.Coordinator(), Now: now, Limit: 50})
	require.NoError(t, err)
	for _, candidate := range candidates {
		if candidate.TaskID == task.ID {
			return candidate
		}
	}
	require.FailNow(t, "task was not due", task.ID)
	return cronjob.Candidate{}
}

func claimAgentCronTask(t *testing.T, store cronjob.Store, candidate cronjob.Candidate, runID string, now time.Time, maxConcurrency int, cooldown time.Duration) cronjob.Lease {
	t.Helper()
	lease, err := store.Claim(t.Context(), cronjob.ClaimRequest{
		Candidate: candidate, RunID: runID, Now: now, RunTimeout: time.Minute,
		GracePeriod: 10 * time.Second, MaxConcurrency: maxConcurrency, ChatCooldown: cooldown,
	})
	require.NoError(t, err)
	return lease
}

func finishAgentCronTask(t *testing.T, store cronjob.Store, lease cronjob.Lease, now time.Time, outcome cronjob.Outcome, reportState cronjob.DeliveryState) cronjob.Task {
	t.Helper()
	task, err := store.Finish(t.Context(), cronjob.FinishRequest{
		Lease: lease, Result: cronjob.ExecutionResult{Outcome: outcome, Text: "result"},
		Report: cronjob.Report{State: reportState}, NextRunAt: now.Add(time.Hour), Now: now,
	})
	require.NoError(t, err)
	return task
}

func TestAgentCronConcurrentClaimAndExactCandidateFencing(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	createdAt := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	task := createAgentCronTask(t, store, agentCronTestScope(-1300), 41, createdAt, "claim")
	dueAt := task.NextRunAt
	candidate := dueCandidateForTask(t, store, task, dueAt)

	stale := candidate
	stale.ScheduledAt = stale.ScheduledAt.Add(time.Minute)
	_, err := store.Claim(t.Context(), cronjob.ClaimRequest{Candidate: stale, RunID: "stale", Now: dueAt, RunTimeout: time.Minute, GracePeriod: time.Second, MaxConcurrency: 2})
	assert.ErrorIs(t, err, cronjob.ErrConflict)

	start := make(chan struct{})
	type claimResult struct {
		lease cronjob.Lease
		err   error
	}
	results := make(chan claimResult, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			lease, claimErr := NewAgentCronStore().Claim(t.Context(), cronjob.ClaimRequest{
				Candidate: candidate, RunID: "run-" + string(rune('a'+i)), Now: dueAt,
				RunTimeout: time.Minute, GracePeriod: time.Second, MaxConcurrency: 2,
			})
			results <- claimResult{lease: lease, err: claimErr}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	successes := 0
	conflicts := 0
	var won cronjob.Lease
	for result := range results {
		switch {
		case result.err == nil:
			successes++
			won = result.lease
		case errors.Is(result.err, cronjob.ErrConflict):
			conflicts++
		default:
			assert.ErrorIs(t, result.err, cronjob.ErrConflict)
		}
	}
	assert.Equal(t, 1, successes)
	assert.Equal(t, 1, conflicts)
	require.NotEmpty(t, won.Token)

	finishAgentCronTask(t, store, won, dueAt.Add(10*time.Second), cronjob.OutcomeSucceeded, cronjob.DeliverySuppressed)
	_, err = store.Claim(t.Context(), cronjob.ClaimRequest{Candidate: candidate, RunID: "late", Now: dueAt.Add(20 * time.Second), RunTimeout: time.Minute, MaxConcurrency: 2})
	assert.ErrorIs(t, err, cronjob.ErrConflict)
}

func TestAgentCronDueKeepsChatFairnessAndSkipsBlockedChatBeforeLimit(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	createdAt := time.Date(2026, 9, 19, 10, 45, 0, 0, time.UTC)
	blockedScope := agentCronTestScope(-1360)
	blocked := make([]cronjob.Task, 0, 140)
	for i := range 140 {
		request := agentCronTestCreate(blockedScope, 47, createdAt, "blocked-"+strconv.Itoa(i))
		request.MaxTasksPerChat = 200
		created, err := store.Create(t.Context(), request)
		require.NoError(t, err)
		blocked = append(blocked, created.Task)
	}
	eligibleRequest := agentCronTestCreate(agentCronTestScope(-1361), 48, createdAt, "eligible")
	eligibleRequest.NextRunAt = blocked[0].NextRunAt.Add(time.Millisecond)
	eligibleRequest.Cron = "@at " + eligibleRequest.NextRunAt.Format(time.RFC3339Nano)
	eligibleResult, err := store.Create(t.Context(), eligibleRequest)
	require.NoError(t, err)
	eligible := eligibleResult.Task
	dueAt := eligible.NextRunAt
	candidates, err := store.Due(t.Context(), cronjob.DueRequest{Coordinator: blockedScope.Coordinator(), Now: dueAt, Limit: 2})
	require.NoError(t, err)
	require.Len(t, candidates, 2)
	assert.Equal(t, blockedScope.ChatID, candidates[0].Scope.ChatID)
	assert.Equal(t, eligible.ID, candidates[1].TaskID)

	blockedCandidates, err := store.Due(t.Context(), cronjob.DueRequest{Coordinator: blockedScope.Coordinator(), Now: blocked[0].NextRunAt, Limit: 10})
	require.NoError(t, err)
	require.NotEmpty(t, blockedCandidates)
	lease := claimAgentCronTask(t, store, blockedCandidates[0], "sets-chat-cooldown", blocked[0].NextRunAt, 10, time.Hour)

	candidates, err = store.Due(t.Context(), cronjob.DueRequest{Coordinator: blockedScope.Coordinator(), Now: dueAt, Limit: 2})
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, eligible.ID, candidates[0].TaskID)

	finishAgentCronTask(t, store, lease, dueAt.Add(100*time.Microsecond), cronjob.OutcomeSucceeded, cronjob.DeliverySuppressed)
	candidates, err = store.Due(t.Context(), cronjob.DueRequest{Coordinator: blockedScope.Coordinator(), Now: dueAt.Add(200 * time.Microsecond), Limit: 2})
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, eligible.ID, candidates[0].TaskID)
}

func TestAgentCronDueReturnsOneCandidatePerChatAcrossScheduledAndRetry(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	createdAt := time.Date(2026, 9, 19, 10, 48, 0, 0, time.UTC)
	scope := agentCronTestScope(-1365)
	retryTask := createAgentCronTask(t, store, scope, 48, createdAt, "retry")
	dueAt := retryTask.NextRunAt
	lease := claimAgentCronTask(t, store, dueCandidateForTask(t, store, retryTask, dueAt), "failed-for-retry", dueAt, 10, 0)
	retryTask = finishAgentCronTask(t, store, lease, dueAt.Add(time.Second), cronjob.OutcomeFailed, cronjob.DeliverySuppressed)
	retried, err := store.Retry(t.Context(), cronjob.RetryRequest{
		Actor:           cronjob.Actor{Scope: scope, UserID: retryTask.CreatorID},
		TaskID:          retryTask.ID,
		ExpectedVersion: retryTask.Version,
		RunID:           retryTask.LatestResult.RunID,
		Now:             dueAt.Add(2 * time.Second),
		MaxRetries:      2,
	})
	require.NoError(t, err)
	require.Equal(t, cronjob.RetryQueued, retried.Task.LatestResult.RetryStatus)

	scheduledRequest := agentCronTestCreate(scope, 48, dueAt.Add(time.Second), "scheduled")
	scheduledRequest.NextRunAt = dueAt.Add(2 * time.Second)
	scheduledRequest.Cron = "@at " + scheduledRequest.NextRunAt.Format(time.RFC3339Nano)
	scheduled, err := store.Create(t.Context(), scheduledRequest)
	require.NoError(t, err)
	candidates, err := store.Due(t.Context(), cronjob.DueRequest{Coordinator: scope.Coordinator(), Now: dueAt.Add(2 * time.Second), Limit: 10})
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, scheduled.Task.ID, candidates[0].TaskID)
	assert.Equal(t, cronjob.RunScheduled, candidates[0].Kind)
}

func TestAgentCronGlobalCapacityChatCooldownAndDeletedLeaseCleanup(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	createdAt := time.Date(2026, 9, 19, 11, 0, 0, 0, time.UTC)
	taskA := createAgentCronTask(t, store, agentCronTestScope(-1401), 51, createdAt, "a")
	taskB := createAgentCronTask(t, store, agentCronTestScope(-1402), 52, createdAt, "b")
	dueAt := taskA.NextRunAt
	leaseA := claimAgentCronTask(t, store, dueCandidateForTask(t, store, taskA, dueAt), "run-a", dueAt, 1, time.Hour)
	taskSameChat := createAgentCronTask(t, store, taskA.Scope, 51, createdAt, "same-chat")

	_, err := store.Claim(t.Context(), cronjob.ClaimRequest{
		Candidate: dueCandidateForTask(t, store, taskB, dueAt), RunID: "run-b", Now: dueAt,
		RunTimeout: time.Minute, MaxConcurrency: 1,
	})
	assert.ErrorIs(t, err, cronjob.ErrRateLimited)

	err = store.Delete(t.Context(), cronjob.DeleteRequest{
		Actor: cronjob.Actor{Scope: taskA.Scope, UserID: taskA.CreatorID}, TaskID: taskA.ID, ExpectedVersion: taskA.Version,
	})
	require.NoError(t, err)
	_, err = store.Finish(t.Context(), cronjob.FinishRequest{
		Lease: leaseA, Result: cronjob.ExecutionResult{Outcome: cronjob.OutcomeSucceeded},
		Report: cronjob.Report{State: cronjob.DeliverySuppressed}, Now: dueAt.Add(time.Second), NextRunAt: dueAt.Add(time.Hour),
	})
	assert.ErrorIs(t, err, cronjob.ErrNotFound)

	leaseB := claimAgentCronTask(t, store, dueCandidateForTask(t, store, taskB, dueAt.Add(2*time.Second)), "run-b", dueAt.Add(2*time.Second), 1, 0)
	finishAgentCronTask(t, store, leaseB, dueAt.Add(3*time.Second), cronjob.OutcomeSucceeded, cronjob.DeliverySuppressed)

	_, err = store.Claim(t.Context(), cronjob.ClaimRequest{
		Candidate: cronjob.Candidate{
			Scope: taskSameChat.Scope, TaskID: taskSameChat.ID, TaskVersion: taskSameChat.Version,
			Kind: cronjob.RunScheduled, ScheduledAt: taskSameChat.NextRunAt,
		}, RunID: "same-chat", Now: dueAt.Add(4 * time.Second),
		RunTimeout: time.Minute, MaxConcurrency: 2,
	})
	assert.ErrorIs(t, err, cronjob.ErrRateLimited)
}

func TestAgentCronRecoverExpiredRunDoesNotReplayOccurrence(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	createdAt := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
	task := createAgentCronTask(t, store, agentCronTestScope(-1500), 61, createdAt, "recover")
	dueAt := task.NextRunAt
	lease := claimAgentCronTask(t, store, dueCandidateForTask(t, store, task, dueAt), "run-recover", dueAt, 1, 0)
	recoverAt := lease.ExpiresAt.Add(time.Second)

	_, err := store.Finish(t.Context(), cronjob.FinishRequest{
		Lease: lease, Result: cronjob.ExecutionResult{Outcome: cronjob.OutcomeSucceeded},
		Report: cronjob.Report{}, Now: recoverAt, NextRunAt: recoverAt.Add(time.Hour),
	})
	assert.ErrorIs(t, err, cronjob.ErrConflict)

	recovered, err := store.Recover(t.Context(), cronjob.RecoverRequest{Coordinator: task.Scope.Coordinator(), Now: recoverAt, Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 1, recovered.Recovered)
	got, err := store.Get(t.Context(), cronjob.GetRequest{Scope: task.Scope, TaskID: task.ID})
	require.NoError(t, err)
	require.NotNil(t, got.LatestResult)
	assert.Equal(t, cronjob.OutcomeFailed, got.LatestResult.Outcome)
	assert.Equal(t, "interrupted", got.LatestResult.ErrorCode)
	assert.True(t, got.LatestResult.SideEffectsPossible)
	assert.True(t, got.NextRunAt.After(recoverAt))
	assert.Nil(t, got.ActiveRun)

	recovered, err = store.Recover(t.Context(), cronjob.RecoverRequest{Coordinator: task.Scope.Coordinator(), Now: recoverAt.Add(time.Second), Limit: 10})
	require.NoError(t, err)
	assert.Zero(t, recovered.Recovered)
}

func TestAgentCronOnceFinishOutcomesAndNanoDue(t *testing.T) {
	for _, outcome := range []cronjob.Outcome{cronjob.OutcomeSucceeded, cronjob.OutcomeFailed} {
		t.Run(string(outcome), func(t *testing.T) {
			setupAgentV3Redis(t)
			store := NewAgentCronStore()
			now := time.Date(2026, 9, 23, 10, 0, 0, 987654321, time.UTC)
			scope := agentCronTestScope(-3200)
			created, err := store.Create(t.Context(), agentCronScheduledRequest(t, scope, now, "@at 90s", string(outcome)))
			require.NoError(t, err)
			task := created.Task
			justBefore := task.NextRunAt.Add(-time.Nanosecond)
			candidates, err := store.Due(t.Context(), cronjob.DueRequest{Coordinator: scope.Coordinator(), Now: justBefore})
			require.NoError(t, err)
			assert.Empty(t, candidates)
			candidate := dueCandidateForTask(t, store, task, task.NextRunAt)
			_, err = store.Claim(t.Context(), cronjob.ClaimRequest{Candidate: candidate, RunID: "early", Now: justBefore, RunTimeout: time.Minute, MaxConcurrency: 2})
			assert.ErrorIs(t, err, cronjob.ErrConflict)
			lease := claimAgentCronTask(t, store, candidate, "once-run", task.NextRunAt, 2, 0)
			finishAt := task.NextRunAt.Add(time.Second)
			_, err = store.Finish(t.Context(), cronjob.FinishRequest{Lease: lease, Now: finishAt, NextRunAt: finishAt.Add(time.Hour), Result: cronjob.ExecutionResult{Outcome: outcome}})
			assert.ErrorIs(t, err, cronjob.ErrInvalidArgument)
			task, err = store.Finish(t.Context(), cronjob.FinishRequest{Lease: lease, Now: finishAt, Result: cronjob.ExecutionResult{Outcome: outcome}, Report: cronjob.Report{State: cronjob.DeliveryPending}})
			require.NoError(t, err)
			assert.True(t, task.NextRunAt.IsZero())
			require.NotNil(t, task.LatestResult)
			assert.Equal(t, outcome, task.LatestResult.Outcome)
			candidates, err = store.Due(t.Context(), cronjob.DueRequest{Coordinator: scope.Coordinator(), Now: finishAt.Add(2 * time.Hour)})
			require.NoError(t, err)
			assert.Empty(t, candidates)
			_, err = store.Claim(t.Context(), cronjob.ClaimRequest{Candidate: candidate, RunID: "duplicate", Now: finishAt, RunTimeout: time.Minute, MaxConcurrency: 2})
			assert.ErrorIs(t, err, cronjob.ErrConflict)
		})
	}
}

func TestAgentCronEveryFixedDelayFinishRecoverAndRetry(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	now := time.Date(2026, 9, 23, 10, 0, 0, 987654321, time.UTC)
	scope := agentCronTestScope(-3500)
	created, err := store.Create(t.Context(), agentCronScheduledRequest(t, scope, now, "@every 90s", "interval"))
	require.NoError(t, err)
	task := created.Task
	assert.Equal(t, now.Add(90*time.Second), task.NextRunAt)
	lease := claimAgentCronTask(t, store, dueCandidateForTask(t, store, task, task.NextRunAt), "interval-run", task.NextRunAt, 2, 0)
	finishAt := task.NextRunAt.Add(12 * time.Second)
	_, err = store.Finish(t.Context(), cronjob.FinishRequest{Lease: lease, Now: finishAt, NextRunAt: task.NextRunAt.Add(90 * time.Second), Result: cronjob.ExecutionResult{Outcome: cronjob.OutcomeFailed}})
	assert.ErrorIs(t, err, cronjob.ErrInvalidArgument)
	task, err = store.Finish(t.Context(), cronjob.FinishRequest{Lease: lease, Now: finishAt, NextRunAt: finishAt.Add(90 * time.Second), Result: cronjob.ExecutionResult{Outcome: cronjob.OutcomeFailed}, Report: cronjob.Report{State: cronjob.DeliverySuppressed}})
	require.NoError(t, err)
	assert.Equal(t, finishAt.Add(90*time.Second), task.NextRunAt)

	retryAt := finishAt.Add(10 * time.Second)
	retried, err := store.Retry(t.Context(), cronjob.RetryRequest{Actor: cronjob.Actor{Scope: scope, UserID: task.CreatorID}, TaskID: task.ID, ExpectedVersion: task.Version, RunID: task.LatestResult.RunID, Now: retryAt, MaxRetries: 1})
	require.NoError(t, err)
	retryLease := claimAgentCronTask(t, store, dueCandidateForTask(t, store, retried.Task, retryAt), "interval-retry", retryAt, 2, 0)
	retryFinish := retryAt.Add(2 * time.Second)
	task, err = store.Finish(t.Context(), cronjob.FinishRequest{Lease: retryLease, Now: retryFinish, NextRunAt: retryFinish.Add(90 * time.Second), Result: cronjob.ExecutionResult{Outcome: cronjob.OutcomeSucceeded}, Report: cronjob.Report{State: cronjob.DeliverySuppressed}})
	require.NoError(t, err)
	assert.Equal(t, retryFinish.Add(90*time.Second), task.NextRunAt)
	assert.Equal(t, 1, task.LatestResult.RetryCount)

	prompt := "updated interval"
	task, err = store.Update(t.Context(), cronjob.UpdateRequest{Actor: cronjob.Actor{Scope: scope, UserID: task.CreatorID}, TaskID: task.ID, ExpectedVersion: task.Version, Now: retryFinish.Add(3 * time.Hour), Prompt: &prompt})
	require.NoError(t, err)
	assert.Equal(t, retryFinish.Add(90*time.Second), task.NextRunAt)
	lease = claimAgentCronTask(t, store, dueCandidateForTask(t, store, task, task.UpdatedAt), "interval-lost", task.UpdatedAt, 2, 0)
	recoverAt := lease.ExpiresAt.Add(time.Second)
	_, err = store.Recover(t.Context(), cronjob.RecoverRequest{Coordinator: scope.Coordinator(), Now: recoverAt})
	require.NoError(t, err)
	task, err = store.Get(t.Context(), cronjob.GetRequest{Scope: scope, TaskID: task.ID})
	require.NoError(t, err)
	assert.Equal(t, recoverAt.Add(90*time.Second), task.NextRunAt)
}
