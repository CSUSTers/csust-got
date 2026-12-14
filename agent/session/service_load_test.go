package session

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeRepository struct {
	Repository
	mu         sync.Mutex
	node       Node
	lease      Lease
	lastActive time.Time
	renewed    int
	confirmed  int
	released   int
	selection  Selection
	resolveErr error
	resolve    func(context.Context)
	confirm    func(context.Context)
	renew      func(context.Context)
	release    func(context.Context)
	reject     func(context.Context, Scope, NodeRef, string) error
	renewErr   func() error
}

func (*fakeRepository) Namespace() string { return StorageNamespace("service-load-test") }

func (r *fakeRepository) ResolveAndPin(ctx context.Context, selection Selection, token string, duration time.Duration) (Pinned, error) {
	if r.resolve != nil {
		r.resolve(ctx)
	}
	if err := ctx.Err(); err != nil {
		return Pinned{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.selection = selection
	if r.resolveErr != nil {
		return Pinned{}, r.resolveErr
	}
	r.lease = Lease{DAGID: r.node.Ref.DAGID, Generation: r.node.Ref.DAGID, Token: token, Deadline: time.Now().Add(duration).UnixMilli()}
	return Pinned{Nodes: []Node{r.node}, Lease: r.lease}, nil
}

func (r *fakeRepository) RejectContext(ctx context.Context, scope Scope, ref NodeRef, key string) error {
	return r.reject(ctx, scope, ref, key)
}

func (r *fakeRepository) valid(lease Lease) bool {
	return r.lease.Token == lease.Token && r.lease.Generation == lease.Generation && r.lease.DAGID == lease.DAGID && r.lease.Deadline > time.Now().UnixMilli()
}

func (r *fakeRepository) Renew(ctx context.Context, _ Scope, lease Lease, duration time.Duration) error {
	if r.renew != nil {
		r.renew(ctx)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.renewErr != nil {
		if err := r.renewErr(); err != nil {
			return err
		}
	}
	if !r.valid(lease) {
		return ErrFence
	}
	r.renewed++
	r.lease.Deadline = time.Now().Add(duration).UnixMilli()
	return nil
}

func (r *fakeRepository) ConfirmLoaded(ctx context.Context, _ Scope, lease Lease, duration time.Duration) (string, error) {
	if r.confirm != nil {
		r.confirm(ctx)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.confirmed++
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !r.valid(lease) {
		return "", ErrFence
	}
	r.lastActive = time.Now()
	r.lease.Deadline = time.Now().Add(duration).UnixMilli()
	return "", nil
}

func (r *fakeRepository) Release(ctx context.Context, _ Scope, lease Lease) error {
	if r.release != nil {
		r.release(ctx)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	r.released++
	if r.lease.Token == lease.Token {
		r.lease = Lease{}
	}
	return nil
}

func (r *fakeRepository) setRenewErr(hook func() error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.renewErr = hook
}

func newFakeLoadService(t *testing.T, options Options) (*Service, *fakeRepository, Scope) {
	t.Helper()
	repo := &fakeRepository{}
	scope := Scope{Namespace: repo.Namespace(), Bot: "bot", Platform: "telegram", ChatID: 1}
	id := func() string {
		id, err := NewID()
		require.NoError(t, err)
		return id
	}
	repo.node = Node{Scope: scope, Ref: NodeRef{DAGID: id(), NodeID: id()}, Agent: "agent", RunID: id(), Version: Version}
	repo.node.FileName = repo.node.Ref.NodeID + ".jsonl"
	files, err := NewFileStore(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, files.WithScopeLock(t.Context(), scope, func(files *ScopeFiles) error {
		var err error
		repo.node.Digest, repo.node.Size, err = files.WriteAtomic(repo.node, TurnCapture{
			Delta: History(schema.UserMessage("root"), schema.AssistantMessage("answer", nil)), Complete: true,
		})
		return err
	}))
	svc, err := NewService(repo, files, options)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, svc.Close()) })
	return svc, repo, scope
}

func TestServiceSlowAcceptanceHasIndependentBudgetAndRenewedPin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, repo, scope := newFakeLoadService(t, Options{LeaseDuration: 6 * time.Second, RenewInterval: time.Second})
		repo.resolve = func(ctx context.Context) {
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			require.Equal(t, 10*time.Second, time.Until(deadline))
			time.Sleep(2 * time.Second)
		}
		repo.confirm = func(ctx context.Context) {
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			require.Equal(t, 10*time.Second, time.Until(deadline), "confirmation must receive a fresh IO budget")
		}
		loaded, err := svc.LoadWithAcceptance(t.Context(), Selection{Scope: scope, Mode: SelectLatest}, func(ctx context.Context, _ *LoadCandidate) error {
			_, hasDeadline := ctx.Deadline()
			assert.False(t, hasDeadline, "callback must not inherit the read phase deadline")
			require.NoError(t, svc.files.WithScopeLock(ctx, scope, func(*ScopeFiles) error { return nil }))
			other := scope
			other.ChatID++
			require.NoError(t, svc.files.WithScopeLock(ctx, other, func(*ScopeFiles) error { return nil }))
			time.Sleep(12 * time.Second)
			synctest.Wait()
			repo.mu.Lock()
			renewed, confirmed, active := repo.renewed, repo.confirmed, repo.lastActive
			repo.mu.Unlock()
			assert.Positive(t, renewed, "pin must renew while acceptance is running")
			require.Zero(t, confirmed)
			require.Zero(t, active)
			return ctx.Err()
		})
		require.NoError(t, err)
		require.NotNil(t, loaded.Parent)
		require.Len(t, loaded.Messages, 2)
		require.NoError(t, loaded.Parent.Close())
		require.Equal(t, 1, repo.confirmed)
		require.Equal(t, 1, repo.released)
		require.Empty(t, repo.lease.Token)
	})
}

func TestServiceSlowAcceptanceCancellationAndClose(t *testing.T) {
	for _, cause := range []string{"caller", "deadline", "close"} {
		t.Run(cause, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc, repo, scope := newFakeLoadService(t, Options{LeaseDuration: 6 * time.Second, RenewInterval: time.Second})
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				entered := make(chan struct{})
				type outcome struct {
					result LoadResult
					err    error
				}
				finished := make(chan outcome, 1)
				go func() {
					result, err := svc.LoadWithAcceptance(ctx, Selection{Scope: scope, Mode: SelectLatest}, func(ctx context.Context, _ *LoadCandidate) error {
						deadline, ok := ctx.Deadline()
						require.True(t, ok)
						require.Equal(t, 20*time.Second, time.Until(deadline))
						close(entered)
						<-ctx.Done()
						return nil
					})
					finished <- outcome{result: result, err: err}
				}()
				<-entered
				time.Sleep(12 * time.Second)
				synctest.Wait()
				select {
				case out := <-finished:
					t.Fatalf("load ended before caller/service cancellation: %v", out.err)
				default:
				}
				switch cause {
				case "caller":
					cancel()
				case "deadline":
					time.Sleep(8 * time.Second)
				case "close":
					require.NoError(t, svc.Close())
				}
				out := <-finished
				expected := context.Canceled
				if cause == "deadline" {
					expected = context.DeadlineExceeded
				}
				require.ErrorIs(t, out.err, expected)
				require.Nil(t, out.result.Parent)
				require.Nil(t, out.result.Messages)
				require.Zero(t, repo.confirmed)
				require.Zero(t, repo.lastActive)
				require.Equal(t, 1, repo.released)
				require.Empty(t, repo.lease.Token)
			})
		})
	}
}

func TestServiceLoadStoragePhasesRemainBounded(t *testing.T) {
	for _, phase := range []string{"read", "confirm"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc, repo, scope := newFakeLoadService(t, Options{})
				blocked := func(ctx context.Context) { <-ctx.Done() }
				if phase == "read" {
					repo.resolve = blocked
				} else {
					repo.confirm = blocked
				}
				repo.release = func(ctx context.Context) {
					deadline, ok := ctx.Deadline()
					require.True(t, ok)
					require.Equal(t, 10*time.Second, time.Until(deadline))
					require.NoError(t, ctx.Err())
				}
				start := time.Now()
				called := false
				loaded, err := svc.LoadWithAcceptance(t.Context(), Selection{Scope: scope, Mode: SelectLatest}, func(context.Context, *LoadCandidate) error {
					called = true
					return nil
				})
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, 10*time.Second, time.Since(start))
				require.Nil(t, loaded.Parent)
				require.Nil(t, loaded.Messages)
				require.Zero(t, repo.lastActive)
				require.Equal(t, phase == "confirm", called)
				if phase == "confirm" {
					require.Equal(t, 1, repo.released)
				}
			})
		})
	}
}

type baselineJSONProbe struct{ calls *atomic.Int64 }

func (p baselineJSONProbe) MarshalJSON() ([]byte, error) {
	p.calls.Add(1)
	return []byte(`{"integer":9007199254740993}`), nil
}

func TestServiceLoadOnlySkipsBaselineSnapshot(t *testing.T) {
	var calls atomic.Int64
	input := &schema.Message{Role: schema.User, Content: "media", Extra: map[string]any{"probe": baselineJSONProbe{calls: &calls}}}
	baseline, err := loadBaseline([]*schema.Message{input}, true)
	require.NoError(t, err)
	require.Nil(t, baseline)
	require.Zero(t, calls.Load())
	baseline, err = loadBaseline([]*schema.Message{input}, false)
	require.NoError(t, err)
	require.Positive(t, calls.Load())
	require.Equal(t, json.Number("9007199254740993"), baseline[0].Message.Extra["probe"].(map[string]any)["integer"])
}

func TestServiceDefaultBaselineIsDeeplyDetachedAndKeepsCodecValidation(t *testing.T) {
	capture := mediaCapture(t)
	messages, err := replayRecords(capture.Delta)
	require.NoError(t, err)
	baseline, err := loadBaseline(messages, false)
	require.NoError(t, err)
	want, err := json.Marshal(baseline)
	require.NoError(t, err)
	messages[0].Content = "mutated content"
	*messages[0].UserInputMultiContent[0].Image.Base64Data = "mutated media"
	messages[0].Extra["nested"].([]any)[0] = false
	messages[1].ToolCalls[0].Function.Arguments = "mutated tool arguments"
	messages[3].ResponseMeta.Usage.TotalTokens = 999
	messages[3].AssistantGenMultiContent[0].Reasoning.Signature = "mutated signature"
	got, err := json.Marshal(baseline)
	require.NoError(t, err)
	require.Equal(t, want, got)
	messages[0].Extra["unsupported"] = make(chan int)
	_, err = loadBaseline(messages, false)
	require.Error(t, err)
}

func TestServiceLoadOnlyParentRenewsConfirmsReleasesAndCannotCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, repo, scope := newFakeLoadService(t, Options{LeaseDuration: 6 * time.Second, RenewInterval: time.Second})
		loaded, err := svc.Load(t.Context(), Selection{Scope: scope, Mode: SelectLatest, LoadOnly: true})
		require.NoError(t, err)
		require.NotNil(t, loaded.Parent)
		require.Nil(t, loaded.Parent.baseline)
		require.True(t, loaded.Parent.loadOnly)
		active := repo.lastActive
		time.Sleep(12 * time.Second)
		synctest.Wait()
		require.Positive(t, repo.renewed)
		require.Equal(t, active, repo.lastActive)
		require.Equal(t, 1, repo.confirmed)
		id, err := NewID()
		require.NoError(t, err)
		req := CommitRequest{Scope: scope, Agent: "agent", RunID: id, Parent: loaded.Parent,
			Capture: TurnCapture{Delta: History(schema.UserMessage("next"), schema.AssistantMessage("answer", nil)), Complete: true},
			Receipt: DeliveryReceipt{MessageIDs: []int{102}},
		}
		_, err = svc.Commit(t.Context(), req)
		require.ErrorIs(t, err, errSessionLoadOnlyParent)
		require.NoError(t, loaded.Parent.Close())
		_, err = svc.Commit(t.Context(), req)
		require.ErrorIs(t, err, errSessionLoadOnlyParent)
		require.Equal(t, 1, repo.released)
		require.Empty(t, repo.lease.Token)
	})
}

func TestServiceContextRejectionPropagationAndResolveGate(t *testing.T) {
	svc, repo, scope := newFakeLoadService(t, Options{})
	called := 0
	repo.reject = func(context.Context, Scope, NodeRef, string) error {
		called++
		return ErrFence
	}
	require.ErrorIs(t, svc.RejectContext(t.Context(), scope, repo.node.Ref, "key"), ErrFence)
	require.Equal(t, 1, called)
	badScope := scope
	badScope.Namespace = StorageNamespace("another-deployment")
	require.ErrorIs(t, svc.RejectContext(t.Context(), badScope, repo.node.Ref, "key"), ErrCorrupt)
	require.Equal(t, 1, called)

	repo.resolveErr = ErrContextRejected
	acceptCalled := false
	loaded, err := svc.LoadWithAcceptance(t.Context(), Selection{Scope: scope, Mode: SelectLatest, ContextKey: "agent:model:context"}, func(context.Context, *LoadCandidate) error {
		acceptCalled = true
		return nil
	})
	require.ErrorIs(t, err, ErrContextRejected)
	require.Equal(t, "agent:model:context", repo.selection.ContextKey)
	require.Nil(t, loaded.Parent)
	require.Nil(t, loaded.Messages)
	require.False(t, acceptCalled)
	require.Zero(t, repo.confirmed)
	require.Zero(t, repo.released)
}

var errRenewTransient = errors.New("transient redis failure")

func TestServiceRenewLeaseResilienceAndFencing(t *testing.T) {
	t.Run("retries transient failure during acceptance", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			svc, repo, scope := newFakeLoadService(t, Options{LeaseDuration: 6 * time.Second, RenewInterval: time.Second})
			failures := 0
			repo.renewErr = func() error {
				failures++
				if failures == 1 {
					return errRenewTransient
				}
				return nil
			}
			loaded, err := svc.LoadWithAcceptance(t.Context(), Selection{Scope: scope, Mode: SelectLatest}, func(ctx context.Context, _ *LoadCandidate) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(3500 * time.Millisecond):
					return nil
				}
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, loaded.Parent.Close()) })
			repo.mu.Lock()
			defer repo.mu.Unlock()
			require.GreaterOrEqual(t, repo.renewed, 2)
			require.Equal(t, 1, repo.confirmed)
		})
	})

	t.Run("gives up before lease expiry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			svc, repo, scope := newFakeLoadService(t, Options{LeaseDuration: 6 * time.Second, RenewInterval: time.Second})
			var attempts []time.Duration
			start := time.Now()
			repo.renewErr = func() error {
				attempts = append(attempts, time.Since(start))
				return errRenewTransient
			}
			loaded, err := svc.LoadWithAcceptance(t.Context(), Selection{Scope: scope, Mode: SelectLatest}, func(ctx context.Context, _ *LoadCandidate) error {
				<-ctx.Done()
				return nil
			})
			require.ErrorIs(t, err, errRenewTransient)
			require.Nil(t, loaded.Parent)
			require.GreaterOrEqual(t, len(attempts), 5)
			require.LessOrEqual(t, attempts[len(attempts)-1], 6*time.Second)
			require.Zero(t, repo.confirmed)
			require.Equal(t, 1, repo.released)
		})
	})

	t.Run("fence stops immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			svc, repo, scope := newFakeLoadService(t, Options{LeaseDuration: 6 * time.Second, RenewInterval: time.Second})
			calls := 0
			repo.renewErr = func() error {
				calls++
				return ErrFence
			}
			_, err := svc.LoadWithAcceptance(t.Context(), Selection{Scope: scope, Mode: SelectLatest}, func(ctx context.Context, _ *LoadCandidate) error {
				<-ctx.Done()
				return nil
			})
			require.ErrorIs(t, err, ErrFence)
			require.Equal(t, 1, calls)
		})
	})

	t.Run("loaded parent survives transient failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			svc, repo, scope := newFakeLoadService(t, Options{LeaseDuration: 6 * time.Second, RenewInterval: time.Second})
			loaded, err := svc.Load(t.Context(), Selection{Scope: scope, Mode: SelectLatest})
			require.NoError(t, err)
			var failing atomic.Bool
			failing.Store(true)
			repo.setRenewErr(func() error {
				if failing.Load() {
					return errRenewTransient
				}
				return nil
			})
			time.Sleep(2500 * time.Millisecond)
			synctest.Wait()
			require.True(t, loaded.Parent.alive())
			failing.Store(false)
			time.Sleep(2 * time.Second)
			synctest.Wait()
			require.True(t, loaded.Parent.alive())
			failing.Store(true)
			time.Sleep(7 * time.Second)
			synctest.Wait()
			require.False(t, loaded.Parent.alive())
			require.NoError(t, loaded.Parent.Close())
		})
	})
}
