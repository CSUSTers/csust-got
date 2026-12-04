package orm

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"csust-got/cronjob"

	"github.com/stretchr/testify/require"
)

func createAgentCronUntil(t *testing.T, store cronjob.Store, expression string, now time.Time, chatID int64) cronjob.Task {
	t.Helper()
	schedule, err := cronjob.Resolve(expression, "UTC", now)
	require.NoError(t, err)
	next, err := schedule.Next(now)
	require.NoError(t, err)
	request := agentCronTestCreate(agentCronTestScope(chatID), 11, now, expression)
	request.Cron, request.NextRunAt, request.Until = schedule.Expression(), next, next
	request.MaxTasksPerChat = 1
	created, err := store.Create(t.Context(), request)
	require.NoError(t, err)
	return created.Task
}

func finishAgentCronUntil(t *testing.T, store cronjob.Store, lease cronjob.Lease, now time.Time, outcome cronjob.Outcome, state cronjob.DeliveryState) cronjob.Task {
	t.Helper()
	schedule, err := cronjob.Parse(lease.Task.Cron, lease.Task.Timezone)
	require.NoError(t, err)
	next, _, err := schedule.AfterRunUntil(now, lease.Task.Until)
	require.NoError(t, err)
	task, err := store.Finish(t.Context(), cronjob.FinishRequest{
		Lease: lease, Now: now, NextRunAt: next,
		Result: cronjob.ExecutionResult{Outcome: outcome, Text: "final output", Format: "plain"},
		Report: cronjob.Report{State: state},
	})
	require.NoError(t, err)
	return task
}

func failAgentCronUntilReport(t *testing.T, store cronjob.Store, task cronjob.Task) cronjob.Task {
	t.Helper()
	for range 3 {
		now := task.Report.NextAttemptAt
		task = failReport(t, store, claimReportForTask(t, store, task, now), now.Add(time.Second), &cronjob.DeliveryReceipt{MessageIDs: []int{101}})
	}
	require.Equal(t, cronjob.DeliveryExhausted, task.Report.State)
	return task
}

func requireAgentCronMissing(t *testing.T, store cronjob.Store, task cronjob.Task) {
	t.Helper()
	_, err := store.Get(t.Context(), cronjob.GetRequest{Scope: task.Scope, TaskID: task.ID})
	require.ErrorIs(t, err, cronjob.ErrNotFound)
}

func TestAgentCronUntilCreateDedupAndQuota(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	now := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	request := agentCronTestCreate(agentCronTestScope(-3000), 11, now, "same")
	request.Until = request.NextRunAt.Add(time.Nanosecond)
	request.MaxTasksPerChat = 2

	first, err := store.Create(t.Context(), request)
	require.NoError(t, err)
	require.True(t, first.Task.Until.Equal(request.Until))

	offsetReq := request
	offsetReq.Until = request.Until.In(time.FixedZone("offset", 8*3600))
	dup, err := store.Create(t.Context(), offsetReq)
	require.NoError(t, err)
	require.True(t, dup.Deduplicated)
	require.Equal(t, first.Task.ID, dup.Task.ID)

	bad := request
	bad.Until = bad.NextRunAt.Add(-time.Nanosecond)
	_, err = store.Create(t.Context(), bad)
	require.ErrorIs(t, err, cronjob.ErrInvalidArgument)
	bad.Until = now
	_, err = store.Create(t.Context(), bad)
	require.ErrorIs(t, err, cronjob.ErrInvalidArgument)

	request.Until = time.Time{}
	unbounded, err := store.Create(t.Context(), request)
	require.NoError(t, err)
	require.NotEqual(t, first.Task.ID, unbounded.Task.ID)

	request.Until = first.Task.Until.Add(time.Second)
	_, err = store.Create(t.Context(), request)
	require.ErrorIs(t, err, cronjob.ErrQuotaExceeded)
}

func TestAgentCronUntilUpdatePreservesOccurrenceAndMigratesDedup(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	now := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	task := createAgentCronTask(t, store, agentCronTestScope(-3001), 11, now, "update")
	actor := cronjob.Actor{Scope: task.Scope, UserID: task.CreatorID}
	until := task.NextRunAt
	task, err := store.Update(t.Context(), cronjob.UpdateRequest{Actor: actor, TaskID: task.ID, ExpectedVersion: task.Version, Until: &until, Now: now.Add(time.Second)})
	require.NoError(t, err)
	require.True(t, until.Equal(task.Until))
	originalNext := task.NextRunAt
	prompt := "new prompt"
	task, err = store.Update(t.Context(), cronjob.UpdateRequest{Actor: actor, TaskID: task.ID, ExpectedVersion: task.Version, Prompt: &prompt, Now: until.Add(time.Hour)})
	require.NoError(t, err)
	require.Equal(t, originalNext, task.NextRunAt)
	require.True(t, task.Until.Equal(until))
	cron := "@every 1h"
	_, err = store.Update(t.Context(), cronjob.UpdateRequest{Actor: actor, TaskID: task.ID, ExpectedVersion: task.Version, Cron: &cron, NextRunAt: until.Add(2 * time.Hour), Now: until.Add(time.Hour)})
	require.ErrorIs(t, err, cronjob.ErrInvalidArgument)
	noCutoff := time.Time{}
	task, err = store.Update(t.Context(), cronjob.UpdateRequest{Actor: actor, TaskID: task.ID, ExpectedVersion: task.Version, Cron: &cron, Until: &noCutoff, NextRunAt: until.Add(2 * time.Hour), Now: until.Add(time.Hour)})
	require.NoError(t, err)
	require.True(t, task.Until.IsZero())
	require.Equal(t, until.Add(2*time.Hour), task.NextRunAt)

	request := agentCronTestCreate(task.Scope, task.CreatorID, now, "update")
	created, err := store.Create(t.Context(), request)
	require.NoError(t, err)
	require.False(t, created.Deduplicated)
	conflictUntil := request.NextRunAt.Add(time.Minute)
	bounded := request
	bounded.Until = conflictUntil
	_, err = store.Create(t.Context(), bounded)
	require.NoError(t, err)
	_, err = store.Update(t.Context(), cronjob.UpdateRequest{Actor: actor, TaskID: created.Task.ID, ExpectedVersion: created.Task.Version, Until: &conflictUntil, Now: now.Add(time.Second)})
	require.ErrorIs(t, err, cronjob.ErrConflict)
}

func TestAgentCronUntilFinalLifecycleAndQuota(t *testing.T) {
	cases := []struct {
		expression string
		outcome    cronjob.Outcome
	}{
		{expression: "* * * * *", outcome: cronjob.OutcomeSucceeded},
		{expression: "@at 90s", outcome: cronjob.OutcomeSkipped},
	}
	for _, tc := range cases {
		t.Run(tc.expression+"/"+string(tc.outcome), func(t *testing.T) {
			setupAgentV3Redis(t)
			store := NewAgentCronStore()
			now := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
			task := createAgentCronUntil(t, store, tc.expression, now, -3010)
			claimAt := task.Until.Add(24 * time.Hour)
			candidate := dueCandidateForTask(t, store, task, claimAt)
			lease := claimAgentCronTask(t, store, candidate, "final", claimAt, 1, 0)
			_, err := store.Finish(t.Context(), cronjob.FinishRequest{Lease: lease, Now: claimAt.Add(time.Second), NextRunAt: claimAt.Add(time.Hour), Result: cronjob.ExecutionResult{Outcome: tc.outcome}})
			require.ErrorIs(t, err, cronjob.ErrInvalidArgument)
			task = finishAgentCronUntil(t, store, lease, claimAt.Add(time.Second), tc.outcome, cronjob.DeliveryPending)
			require.True(t, task.NextRunAt.IsZero())
			require.Equal(t, tc.outcome, task.LatestResult.Outcome)

			request := agentCronTestCreate(task.Scope, task.CreatorID, now, "replacement")
			request.MaxTasksPerChat = 1
			_, err = store.Create(t.Context(), request)
			require.ErrorIs(t, err, cronjob.ErrQuotaExceeded)

			reportLease := claimReportForTask(t, store, task, task.UpdatedAt)
			finish := cronjob.ReportFinishRequest{Lease: reportLease, Now: task.UpdatedAt.Add(time.Second), Delivered: tc.outcome != cronjob.OutcomeSkipped, Suppressed: tc.outcome == cronjob.OutcomeSkipped}
			_, err = store.FinishReport(t.Context(), finish)
			require.NoError(t, err)
			requireAgentCronMissing(t, store, task)
			_, err = store.Create(t.Context(), request)
			require.NoError(t, err)
		})
	}
}

func TestAgentCronUntilRetainedReportExpiryAndActiveLease(t *testing.T) {
	for _, mode := range []string{"pending", "claimed"} {
		t.Run(mode, func(t *testing.T) {
			setupAgentV3Redis(t)
			store := NewAgentCronStore()
			now := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
			task := createAgentCronUntil(t, store, "@at 90s", now, -3020)
			lease := claimAgentCronTask(t, store, dueCandidateForTask(t, store, task, task.NextRunAt), "retained", task.NextRunAt, 1, 0)
			task = finishAgentCronUntil(t, store, lease, task.NextRunAt.Add(time.Second), cronjob.OutcomeSucceeded, cronjob.DeliveryPending)
			deadline := task.LatestResult.FinishedAt.Add(24 * time.Hour)
			var reportLease cronjob.ReportLease
			if mode == "claimed" {
				reportLease = claimReportForTask(t, store, task, deadline.Add(-time.Second))
			}
			_, err := store.Reports(t.Context(), cronjob.ReportsRequest{Coordinator: task.Scope.Coordinator(), Now: deadline.Add(-time.Nanosecond)})
			require.NoError(t, err)
			_, err = store.Get(t.Context(), cronjob.GetRequest{Scope: task.Scope, TaskID: task.ID})
			require.NoError(t, err)
			_, err = store.Reports(t.Context(), cronjob.ReportsRequest{Coordinator: task.Scope.Coordinator(), Now: deadline})
			require.NoError(t, err)
			if mode == "claimed" {
				_, err = store.Get(t.Context(), cronjob.GetRequest{Scope: task.Scope, TaskID: task.ID})
				require.NoError(t, err)
				_, err = store.Reports(t.Context(), cronjob.ReportsRequest{Coordinator: task.Scope.Coordinator(), Now: reportLease.ExpiresAt})
				require.NoError(t, err)
				_, err = store.FinishReport(t.Context(), cronjob.ReportFinishRequest{Lease: reportLease, Now: reportLease.ExpiresAt.Add(time.Second), Delivered: true})
				require.ErrorIs(t, err, cronjob.ErrNotFound)
			}
			requireAgentCronMissing(t, store, task)
		})
	}
}

func TestAgentCronUntilExecutionRetryExpiryAndActiveLease(t *testing.T) {
	for _, mode := range []string{"queued", "active-finish"} {
		t.Run(mode, func(t *testing.T) {
			setupAgentV3Redis(t)
			store := NewAgentCronStore()
			now := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
			task := createAgentCronUntil(t, store, "* * * * *", now, -3030)
			lease := claimAgentCronTask(t, store, dueCandidateForTask(t, store, task, task.NextRunAt), "failed", task.NextRunAt, 1, 0)
			task = finishAgentCronUntil(t, store, lease, task.NextRunAt.Add(time.Second), cronjob.OutcomeFailed, cronjob.DeliveryPending)
			task = failAgentCronUntilReport(t, store, task)
			deadline := task.LatestResult.FinishedAt.Add(24 * time.Hour)
			request := cronjob.RetryRequest{Actor: cronjob.Actor{Scope: task.Scope, UserID: task.CreatorID}, TaskID: task.ID, ExpectedVersion: task.Version, RunID: task.LatestResult.RunID, Now: deadline.Add(-time.Second), MaxRetries: 2}
			retried, err := store.Retry(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, cronjob.RetryExecution, retried.Mode)
			task = retried.Task
			candidate := dueCandidateForTask(t, store, task, request.Now)
			if mode == "queued" {
				_, err = store.Reports(t.Context(), cronjob.ReportsRequest{Coordinator: task.Scope.Coordinator(), Now: deadline})
				require.NoError(t, err)
				requireAgentCronMissing(t, store, task)
				return
			}
			retryLease := claimAgentCronTask(t, store, candidate, "retry-active", request.Now, 1, 0)
			_, err = store.Reports(t.Context(), cronjob.ReportsRequest{Coordinator: task.Scope.Coordinator(), Now: deadline})
			require.NoError(t, err)
			_, err = store.Get(t.Context(), cronjob.GetRequest{Scope: task.Scope, TaskID: task.ID})
			require.NoError(t, err)
			task = finishAgentCronUntil(t, store, retryLease, deadline.Add(time.Second), cronjob.OutcomeFailed, cronjob.DeliveryPending)
			require.Equal(t, 1, task.LatestResult.RetryCount)
			require.True(t, task.LatestResult.FinishedAt.After(deadline))
			_, err = store.Reports(t.Context(), cronjob.ReportsRequest{Coordinator: task.Scope.Coordinator(), Now: task.LatestResult.FinishedAt.Add(24 * time.Hour)})
			require.NoError(t, err)
			requireAgentCronMissing(t, store, task)
		})
	}
}

func TestAgentCronUntilDeletePreservesInFlightResourcesAndOtherTaskLock(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore().(*agentCronStore)
	now := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	task := createAgentCronUntil(t, store, "@at 90s", now, -3042)
	lease := claimAgentCronTask(t, store, dueCandidateForTask(t, store, task, task.NextRunAt), "delete", task.NextRunAt, 1, 0)
	require.NoError(t, store.Delete(t.Context(), cronjob.DeleteRequest{Actor: cronjob.Actor{Scope: task.Scope, UserID: task.CreatorID}, TaskID: task.ID, ExpectedVersion: task.Version}))
	require.True(t, rc.HExists(t.Context(), store.slotsKey(task.Scope.Coordinator()), lease.Token).Val())
	require.Contains(t, rc.HGet(t.Context(), store.chatLocksKey(task.Scope.Coordinator()), strconv.FormatInt(task.Scope.ChatID, 10)).Val(), lease.Token)
	replacement := createAgentCronUntil(t, store, "@at 90s", now, task.Scope.ChatID)
	newLease := claimAgentCronTask(t, store, dueCandidateForTask(t, store, replacement, lease.ExpiresAt), "replacement", lease.ExpiresAt, 1, 0)
	_, err := store.Finish(t.Context(), cronjob.FinishRequest{Lease: lease, Now: lease.ExpiresAt.Add(time.Second), Result: cronjob.ExecutionResult{Outcome: cronjob.OutcomeSucceeded}})
	require.ErrorIs(t, err, cronjob.ErrNotFound)
	require.True(t, rc.HExists(t.Context(), store.slotsKey(task.Scope.Coordinator()), newLease.Token).Val())
	finishAgentCronUntil(t, store, newLease, newLease.Task.ActiveRun.StartedAt.Add(time.Second), cronjob.OutcomeSucceeded, cronjob.DeliverySuppressed)
	requireAgentCronMissing(t, store, replacement)
}

func TestAgentCronUntilSuppressedFinishAndBoundedRecovery(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	now := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	task := createAgentCronUntil(t, store, "@at 90s", now, -3050)
	lease := claimAgentCronTask(t, store, dueCandidateForTask(t, store, task, task.NextRunAt), "suppressed", task.NextRunAt, 1, 0)
	finishAgentCronUntil(t, store, lease, task.NextRunAt.Add(time.Second), cronjob.OutcomeSkipped, cronjob.DeliverySuppressed)
	requireAgentCronMissing(t, store, task)
	task = createAgentCronUntil(t, store, "@every 90s", now, -3050)
	recoverAt := task.NextRunAt.Add(2 * time.Minute)
	until := recoverAt.Add(90 * time.Second)
	task, err := store.Update(t.Context(), cronjob.UpdateRequest{Actor: cronjob.Actor{Scope: task.Scope, UserID: task.CreatorID}, TaskID: task.ID, ExpectedVersion: task.Version, Until: &until, Now: now.Add(time.Second)})
	require.NoError(t, err)
	claimAgentCronTask(t, store, dueCandidateForTask(t, store, task, task.NextRunAt), "recovered", task.NextRunAt, 1, 0)
	_, err = store.Recover(t.Context(), cronjob.RecoverRequest{Coordinator: task.Scope.Coordinator(), Now: recoverAt})
	require.NoError(t, err)
	task, err = store.Get(t.Context(), cronjob.GetRequest{Scope: task.Scope, TaskID: task.ID})
	require.NoError(t, err)
	require.Equal(t, until, task.NextRunAt)
}

func TestAgentCronUntilCleanupDoesNotConsumeReportCandidateLimit(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	now := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	expired := make([]cronjob.Task, 0, 3)
	for i := range 3 {
		task := createAgentCronUntil(t, store, "@at 90s", now, int64(-3060-i))
		lease := claimAgentCronTask(t, store, dueCandidateForTask(t, store, task, task.NextRunAt), fmt.Sprint("expired", i), task.NextRunAt, 1, 0)
		task = finishAgentCronUntil(t, store, lease, task.NextRunAt.Add(time.Second), cronjob.OutcomeSucceeded, cronjob.DeliveryPending)
		expired = append(expired, failAgentCronUntilReport(t, store, task))
	}
	deadline := expired[0].LatestResult.FinishedAt.Add(24 * time.Hour)
	ready := createAgentCronUntil(t, store, "@at 90s", deadline.Add(-2*time.Minute), -3070)
	lease := claimAgentCronTask(t, store, dueCandidateForTask(t, store, ready, ready.NextRunAt), "ready", ready.NextRunAt, 1, 0)
	ready = finishAgentCronUntil(t, store, lease, deadline.Add(time.Second), cronjob.OutcomeSucceeded, cronjob.DeliveryPending)
	candidates, err := store.Reports(t.Context(), cronjob.ReportsRequest{Coordinator: ready.Scope.Coordinator(), Now: ready.UpdatedAt, Limit: 1})
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.Equal(t, ready.ID, candidates[0].TaskID)
	for _, task := range expired {
		requireAgentCronMissing(t, store, task)
	}
}
