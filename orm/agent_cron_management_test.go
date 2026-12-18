package orm

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"csust-got/cronjob"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func agentCronTestScope(chatID int64) cronjob.Scope {
	return cronjob.Scope{Bot: "testbot", Platform: "tg", ChatID: chatID}
}

func agentCronTestCreate(scope cronjob.Scope, creator int64, now time.Time, suffix string) cronjob.CreateRequest {
	return cronjob.CreateRequest{
		Actor: cronjob.Actor{Scope: scope, UserID: creator}, SourceAgent: "source", ChatType: "group",
		Cron: " */1  * * * * ", Timezone: "UTC", Prompt: "\r\n## Context\r\n" + suffix + "\r\n## Steps\r\nrun\r\n## Goal\r\ndone\r\n",
		NextRunAt: now.Add(time.Minute), Now: now, MaxTasksPerChat: 20,
	}
}

func createAgentCronTask(t *testing.T, store cronjob.Store, scope cronjob.Scope, creator int64, now time.Time, suffix string) cronjob.Task {
	t.Helper()
	created, err := store.Create(t.Context(), agentCronTestCreate(scope, creator, now, suffix))
	require.NoError(t, err)
	return created.Task
}

func TestAgentCronCreateDedupQuotaAndScope(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	scope := agentCronTestScope(-1001)

	request := agentCronTestCreate(scope, 11, now, "same")
	request.MaxTasksPerChat = 2
	first, err := store.Create(t.Context(), request)
	require.NoError(t, err)
	assert.False(t, first.Deduplicated)
	assert.Equal(t, "*/1 * * * *", first.Task.Cron)
	assert.NotContains(t, first.Task.Prompt, "\r")

	duplicate, err := store.Create(t.Context(), request)
	require.NoError(t, err)
	assert.True(t, duplicate.Deduplicated)
	assert.Equal(t, first.Task.ID, duplicate.Task.ID)

	otherCreator := request
	otherCreator.Actor.UserID = 12
	second, err := store.Create(t.Context(), otherCreator)
	require.NoError(t, err)
	assert.NotEqual(t, first.Task.ID, second.Task.ID)

	overQuota := agentCronTestCreate(scope, 11, now, "different")
	overQuota.MaxTasksPerChat = 2
	_, err = store.Create(t.Context(), overQuota)
	assert.ErrorIs(t, err, cronjob.ErrQuotaExceeded)

	page, err := store.List(t.Context(), cronjob.ListRequest{Scope: scope, Limit: 1})
	require.NoError(t, err)
	require.Len(t, page.Tasks, 1)
	assert.NotEmpty(t, page.NextCursor)
	page2, err := store.List(t.Context(), cronjob.ListRequest{Scope: scope, Cursor: page.NextCursor, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page2.Tasks, 1)

	_, err = store.Get(t.Context(), cronjob.GetRequest{Scope: agentCronTestScope(-1002), TaskID: first.Task.ID})
	assert.ErrorIs(t, err, cronjob.ErrNotFound)
}

func TestAgentCronConcurrentCreateIsAtomicAcrossStores(t *testing.T) {
	mr := setupAgentV3Redis(t)
	secondClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = secondClient.Close() })
	stores := []cronjob.Store{NewAgentCronStore(), &agentCronStore{client: secondClient}}
	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	request := agentCronTestCreate(agentCronTestScope(-1100), 21, now, "concurrent")
	const workers = 16
	start := make(chan struct{})
	results := make(chan cronjob.CreateResult, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			created, err := stores[i%len(stores)].Create(t.Context(), request)
			results <- created
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	ids := make(map[string]struct{})
	nonDeduplicated := 0
	for result := range results {
		ids[result.Task.ID] = struct{}{}
		if !result.Deduplicated {
			nonDeduplicated++
		}
	}
	assert.Len(t, ids, 1)
	assert.Equal(t, 1, nonDeduplicated)
}

func TestAgentCronCreatorCASUpdateAndDelete(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	scope := agentCronTestScope(-1200)
	task := createAgentCronTask(t, store, scope, 31, now, "original")
	prompt := "## Context\nupdated\n## Steps\nrun\n## Goal\ndone"

	_, err := store.Update(t.Context(), cronjob.UpdateRequest{
		Actor: cronjob.Actor{Scope: scope, UserID: 32}, TaskID: task.ID, ExpectedVersion: task.Version,
		Prompt: &prompt, NextRunAt: now.Add(2 * time.Minute), Now: now.Add(time.Second),
	})
	assert.ErrorIs(t, err, cronjob.ErrForbidden)

	updated, err := store.Update(t.Context(), cronjob.UpdateRequest{
		Actor: cronjob.Actor{Scope: scope, UserID: 31}, TaskID: task.ID, ExpectedVersion: task.Version,
		Prompt: &prompt, NextRunAt: task.NextRunAt, Now: now.Add(time.Second),
	})
	require.NoError(t, err)
	assert.Equal(t, int64(2), updated.Version)
	assert.Equal(t, prompt, updated.Prompt)
	assert.Equal(t, task.NextRunAt, updated.NextRunAt)

	err = store.Delete(t.Context(), cronjob.DeleteRequest{Actor: cronjob.Actor{Scope: scope, UserID: 31}, TaskID: task.ID, ExpectedVersion: task.Version})
	assert.ErrorIs(t, err, cronjob.ErrConflict)
	err = store.Delete(t.Context(), cronjob.DeleteRequest{Actor: cronjob.Actor{Scope: scope, UserID: 31}, TaskID: task.ID, ExpectedVersion: updated.Version})
	require.NoError(t, err)
	_, err = store.Get(t.Context(), cronjob.GetRequest{Scope: scope, TaskID: task.ID})
	assert.True(t, errors.Is(err, cronjob.ErrNotFound), fmt.Sprintf("unexpected error: %v", err))
}

func TestAgentCronListOmitsNextCursorWhenSkippedPrefixReachesEnd(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore().(*agentCronStore)
	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	scope := agentCronTestScope(-1300)

	first := createAgentCronTask(t, store, scope, 41, now, "first")
	second := createAgentCronTask(t, store, scope, 42, now.Add(time.Minute), "second")

	require.NoError(t, store.client.Del(t.Context(), store.taskKey(scope, first.ID)).Err())

	page, err := store.List(t.Context(), cronjob.ListRequest{Scope: scope, Limit: 1})
	require.NoError(t, err)
	require.Len(t, page.Tasks, 1)
	require.Equal(t, second.ID, page.Tasks[0].ID)
	require.Empty(t, page.NextCursor)
}

func agentCronScheduledRequest(t *testing.T, scope cronjob.Scope, now time.Time, expression, suffix string) cronjob.CreateRequest {
	t.Helper()
	schedule, err := cronjob.Resolve(expression, "UTC", now)
	require.NoError(t, err)
	next, err := schedule.Next(now)
	require.NoError(t, err)
	request := agentCronTestCreate(scope, 42, now, suffix)
	request.Cron = schedule.Expression()
	request.NextRunAt = next
	return request
}

func TestAgentCronPolicyReadsCurrentRedisStateAndReturnsErrors(t *testing.T) {
	setupAgentV3Redis(t)
	ctx := t.Context()
	chatID := int64(-2100)
	userID := int64(121)
	require.NoError(t, rc.SAdd(ctx, wrapKey("white_list"), "-2100", "-2101").Err())
	require.NoError(t, rc.SAdd(ctx, wrapKey("black_list"), "-2200").Err())
	require.NoError(t, rc.Set(ctx, wrapKeyWithChat("shutdown", chatID), 1, 0).Err())
	require.NoError(t, rc.Set(ctx, wrapKeyWithChatMember("banned", chatID, userID), 1, 0).Err())

	state, err := AgentCronPolicy(ctx, chatID, userID)
	require.NoError(t, err)
	assert.True(t, state.WhiteListed)
	assert.False(t, state.Blocked)
	assert.True(t, state.Shutdown)
	assert.True(t, state.Banned)

	require.NoError(t, rc.SAdd(ctx, wrapKey("black_list"), "121").Err())
	state, err = AgentCronPolicy(ctx, chatID, userID)
	require.NoError(t, err)
	assert.True(t, state.Blocked)

	require.NoError(t, rc.Close())
	_, err = AgentCronPolicy(ctx, chatID, userID)
	assert.Error(t, err)
}

func TestAgentCronCanonicalScheduleBoundaryAndDedup(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	now := time.Date(2026, 9, 23, 10, 0, 0, 987654321, time.UTC)
	scope := agentCronTestScope(-3101)
	request := agentCronScheduledRequest(t, scope, now, "@at 90s", "same")
	assert.Equal(t, now.Add(90*time.Second), request.NextRunAt)
	invalid := request
	invalid.Cron = "@at 90s"
	_, err := store.Create(t.Context(), invalid)
	assert.ErrorIs(t, err, cronjob.ErrInvalidArgument)
	invalid = request
	invalid.NextRunAt = request.NextRunAt.Add(time.Nanosecond)
	_, err = store.Create(t.Context(), invalid)
	assert.ErrorIs(t, err, cronjob.ErrInvalidArgument)

	first, err := store.Create(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, "@at "+request.NextRunAt.UTC().Format(time.RFC3339Nano), first.Task.Cron)
	duplicateRequest := request
	duplicateRequest.Cron = " @at   " + request.NextRunAt.In(time.FixedZone("other", 3600)).Format(time.RFC3339Nano)
	duplicate, err := store.Create(t.Context(), duplicateRequest)
	require.NoError(t, err)
	assert.True(t, duplicate.Deduplicated)
	assert.Equal(t, first.Task.ID, duplicate.Task.ID)
	alias := agentCronScheduledRequest(t, scope, now, "@daily 10:05", "alias")
	plain := alias
	plain.Cron = "5 10 * * *"
	aliasCreated, err := store.Create(t.Context(), alias)
	require.NoError(t, err)
	plainCreated, err := store.Create(t.Context(), plain)
	require.NoError(t, err)
	assert.True(t, plainCreated.Deduplicated)
	assert.Equal(t, aliasCreated.Task.ID, plainCreated.Task.ID)
	_, err = store.Create(t.Context(), agentCronScheduledRequest(t, scope, now, "@every 90s", "quota"))
	require.NoError(t, err)
	page, err := store.List(t.Context(), cronjob.ListRequest{Scope: scope})
	require.NoError(t, err)
	assert.Len(t, page.Tasks, 3)
}

func TestAgentCronOncePromptUpdateAndExplicitReschedule(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	now := time.Date(2026, 9, 23, 10, 0, 0, 0, time.UTC)
	scope := agentCronTestScope(-3300)
	created, err := store.Create(t.Context(), agentCronScheduledRequest(t, scope, now, "@at 90s", "edit"))
	require.NoError(t, err)
	task := created.Task
	prompt := "different prompt"
	task, err = store.Update(t.Context(), cronjob.UpdateRequest{Actor: cronjob.Actor{Scope: scope, UserID: 42}, TaskID: task.ID, ExpectedVersion: task.Version, Now: task.NextRunAt.Add(time.Hour), Prompt: &prompt, NextRunAt: task.NextRunAt.Add(24 * time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, created.Task.NextRunAt, task.NextRunAt)

	lease := claimAgentCronTask(t, store, dueCandidateForTask(t, store, task, task.UpdatedAt), "edit-run", task.UpdatedAt, 2, 0)
	finishAt := task.UpdatedAt.Add(time.Second)
	task, err = store.Finish(t.Context(), cronjob.FinishRequest{Lease: lease, Now: finishAt, Result: cronjob.ExecutionResult{Outcome: cronjob.OutcomeFailed}, Report: cronjob.Report{State: cronjob.DeliverySuppressed}})
	require.NoError(t, err)
	_, err = store.Update(t.Context(), cronjob.UpdateRequest{Actor: cronjob.Actor{Scope: scope, UserID: 42}, TaskID: task.ID, ExpectedVersion: task.Version, Now: finishAt.Add(time.Second), Prompt: &prompt})
	assert.ErrorIs(t, err, cronjob.ErrConflict)

	editAt := finishAt.Add(time.Minute)
	priorCron, priorNext, priorVersion := task.Cron, task.NextRunAt, task.Version
	schedule, err := cronjob.Resolve("@every 90s", "UTC", editAt)
	require.NoError(t, err)
	canonical := schedule.Expression()
	next, err := schedule.Next(editAt)
	require.NoError(t, err)
	_, err = store.Update(t.Context(), cronjob.UpdateRequest{Actor: cronjob.Actor{Scope: scope, UserID: 42}, TaskID: task.ID, ExpectedVersion: task.Version, Now: editAt, Cron: &canonical, NextRunAt: next.Add(time.Nanosecond)})
	assert.ErrorIs(t, err, cronjob.ErrInvalidArgument)
	task, err = store.Update(t.Context(), cronjob.UpdateRequest{Actor: cronjob.Actor{Scope: scope, UserID: 42}, TaskID: task.ID, ExpectedVersion: task.Version, Now: editAt, Cron: &canonical, NextRunAt: next})
	require.NoError(t, err)
	assert.Equal(t, canonical, task.Cron)
	assert.Equal(t, next, task.NextRunAt)
	assert.Nil(t, task.LatestResult)
	assert.Nil(t, task.Report)
	_, err = store.Claim(t.Context(), cronjob.ClaimRequest{Candidate: cronjob.Candidate{Scope: scope, TaskID: task.ID, TaskVersion: priorVersion, Kind: cronjob.RunScheduled, ScheduledAt: priorNext}, RunID: "old-schedule", Now: editAt.Add(time.Hour), RunTimeout: time.Minute, MaxConcurrency: 2})
	assert.ErrorIs(t, err, cronjob.ErrConflict)
	if strings.HasPrefix(priorCron, "@at ") && priorNext.After(now) {
		oldRequest := agentCronTestCreate(scope, 42, now, "unused")
		oldRequest.Cron, oldRequest.NextRunAt, oldRequest.Prompt = priorCron, priorNext, task.Prompt
		oldTask, createErr := store.Create(t.Context(), oldRequest)
		require.NoError(t, createErr)
		assert.NotEqual(t, task.ID, oldTask.Task.ID)
	}
}

func TestAgentCronCompletedOneTimeTaskExemptFromQuota(t *testing.T) {
	setupAgentV3Redis(t)
	store := NewAgentCronStore()
	now := time.Date(2026, 9, 24, 10, 0, 0, 0, time.UTC)
	scope := agentCronTestScope(-3400)
	req := agentCronScheduledRequest(t, scope, now, "@at 90s", "one-time")
	req.MaxTasksPerChat = 1
	created, err := store.Create(t.Context(), req)
	require.NoError(t, err)
	task := created.Task

	secondReq := agentCronScheduledRequest(t, scope, now, "@at 120s", "second")
	secondReq.MaxTasksPerChat = 1
	_, err = store.Create(t.Context(), secondReq)
	assert.ErrorIs(t, err, cronjob.ErrQuotaExceeded)

	lease := claimAgentCronTask(t, store, dueCandidateForTask(t, store, task, task.NextRunAt), "run-1", task.NextRunAt, 2, 0)
	_, err = store.Finish(t.Context(), cronjob.FinishRequest{
		Lease:  lease,
		Now:    task.NextRunAt.Add(time.Second),
		Result: cronjob.ExecutionResult{Outcome: cronjob.OutcomeSucceeded},
		Report: cronjob.Report{State: cronjob.DeliverySuppressed},
	})
	require.NoError(t, err)

	second, err := store.Create(t.Context(), secondReq)
	require.NoError(t, err)
	assert.NotEqual(t, task.ID, second.Task.ID)
}
