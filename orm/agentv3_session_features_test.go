package orm

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"csust-got/agent/session"
	"csust-got/config"

	"github.com/cloudwego/eino/schema"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type sessionDAG struct {
	ID         string
	Generation string
	State      string
	LastActive int64
	Nodes      map[string]session.Node
	Intents    map[string]session.Intent
	Leases     map[string]session.Lease
}

type sessionState struct {
	Version  int
	Scope    session.Scope
	Sequence int64
	DAGs     map[string]*sessionDAG
	Messages map[string]session.NodeRef
	Runs     map[string]session.NodeRef
}

func emptySessionState(scope session.Scope) sessionState {
	return sessionState{Version: session.Version, Scope: scope, DAGs: map[string]*sessionDAG{}, Messages: map[string]session.NodeRef{}, Runs: map[string]session.NodeRef{}}
}

func sessionFixtureState(t testing.TB, f *sessionFixture) sessionState {
	t.Helper()
	s, err := f.repo.scopeKeys(f.scope)
	require.NoError(t, err)
	out := emptySessionState(f.scope)
	seq, err := f.repo.client.Get(t.Context(), s.sequence).Result()
	if !errors.Is(err, redis.Nil) {
		require.NoError(t, err)
		out.Sequence, err = strconv.ParseInt(seq, 10, 64)
		require.NoError(t, err)
	}
	ids, err := f.repo.client.SMembers(t.Context(), s.dags).Result()
	require.NoError(t, err)
	for _, id := range ids {
		d := s.dag(id)
		rawMeta, err := f.repo.client.Get(t.Context(), d.meta).Result()
		require.NoError(t, err)
		var meta sessionMeta
		require.NoError(t, json.Unmarshal([]byte(rawMeta), &meta))
		view := &sessionDAG{ID: meta.ID, Generation: meta.Generation, State: meta.State, LastActive: meta.LastActive, Nodes: map[string]session.Node{}, Intents: map[string]session.Intent{}, Leases: map[string]session.Lease{}}
		nodes, err := f.repo.client.HGetAll(t.Context(), d.nodes).Result()
		require.NoError(t, err)
		for field, value := range nodes {
			var n session.Node
			require.NoError(t, json.Unmarshal([]byte(value), &n))
			view.Nodes[field] = n
		}
		intents, err := f.repo.client.HGetAll(t.Context(), d.intents).Result()
		require.NoError(t, err)
		for field, value := range intents {
			var i session.Intent
			require.NoError(t, json.Unmarshal([]byte(value), &i))
			view.Intents[field] = i
		}
		leases, err := f.repo.client.HGetAll(t.Context(), d.leases).Result()
		require.NoError(t, err)
		for field, value := range leases {
			var l session.Lease
			require.NoError(t, json.Unmarshal([]byte(value), &l))
			view.Leases[field] = l
		}
		out.DAGs[id] = view
	}
	messages, err := f.repo.client.HGetAll(t.Context(), s.messages).Result()
	require.NoError(t, err)
	for field, value := range messages {
		var ref session.NodeRef
		require.NoError(t, json.Unmarshal([]byte(value), &ref))
		out.Messages[field] = ref
	}
	runs, err := f.repo.client.HGetAll(t.Context(), s.runs).Result()
	require.NoError(t, err)
	for field, value := range runs {
		var run sessionRunIndex
		require.NoError(t, json.Unmarshal([]byte(value), &run))
		if run.Status == sessionIntentPublished {
			out.Runs[field] = run.Ref
		}
	}
	return out
}

func sessionCompactedRequest(t testing.TB, scope session.Scope, source session.Node) session.CommitRequest {
	t.Helper()
	capture := session.TurnCapture{Complete: true, Bootstrap: session.History(schema.UserMessage("<session_summary>older turns</session_summary>")), Delta: session.History(schema.UserMessage("recent"), schema.AssistantMessage("recent answer", nil))}
	ref := source.Ref
	return session.CommitRequest{Scope: scope, Agent: source.Agent, RunID: sessionRun(t), Capture: capture, Receipt: session.DeliveryReceipt{MessageIDs: source.ReplyMessageIDs, RedirectFrom: &ref}}
}

func sessionLatestRef(t *testing.T, f *sessionFixture, agent string) (session.NodeRef, error) {
	t.Helper()
	token := sessionRun(t)
	pinned, err := f.repo.ResolveAndPin(t.Context(), session.Selection{Scope: f.scope, Agent: agent, Mode: session.SelectLatest}, token, time.Minute)
	if err != nil {
		return session.NodeRef{}, err
	}
	require.NoError(t, f.repo.Release(t.Context(), f.scope, pinned.Lease))
	return pinned.Nodes[len(pinned.Nodes)-1].Ref, nil
}

func TestAgentV3SessionProductionFactoryUsesPrivateClientAndPrefix(t *testing.T) {
	f := newSessionFixture(t, session.Options{})
	oldClient, oldConfig := rc, config.BotConfig
	t.Cleanup(func() { rc, config.BotConfig = oldClient, oldConfig })
	rc = f.repo.client
	config.BotConfig = config.NewBotConfig()
	config.BotConfig.RedisConfig.KeyPrefix = "production-factory:"
	repo, err := NewProductionAgentV3SessionRepository()
	require.NoError(t, err)
	files, err := session.NewFileStore(f.dir)
	require.NoError(t, err)
	svc, err := session.NewService(repo, files, session.Options{TTL: time.Hour})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, svc.Close()) })
	scope := session.Scope{Bot: "bot", Platform: "telegram", ChatID: -100}
	node, err := svc.Commit(t.Context(), sessionRequest(t, scope, "agent", nil, 101, "factory"))
	require.NoError(t, err)
	require.Equal(t, session.StorageNamespace("production-factory:"), node.Scope.Namespace)
	loaded, err := svc.Load(t.Context(), session.Selection{Scope: scope, Mode: session.SelectReply, ReplyMessageID: 101})
	require.NoError(t, err)
	require.Equal(t, node.Ref, loaded.Parent.Ref())
	require.NoError(t, loaded.Parent.Close())
	cfg := config.AgentV3SessionConfig{TTL: "1ns"}
	require.NoError(t, cfg.Validate())
	tinyFiles, err := session.NewFileStore(t.TempDir())
	require.NoError(t, err)
	tinySvc, err := session.NewService(repo, tinyFiles, session.Options{TTL: cfg.IdleTTL()})
	require.NoError(t, err)
	require.NoError(t, tinySvc.Close())
	_, err = session.NewService(repo, files, session.Options{TTL: -time.Second})
	require.Error(t, err)
	rc = nil
	_, err = NewProductionAgentV3SessionRepository()
	require.Error(t, err)
	config.BotConfig = nil
	_, err = NewProductionAgentV3SessionRepository()
	require.Error(t, err)
}

func TestAgentV3SessionCollectionMarkerRoundTrip(t *testing.T) {
	f := newSessionFixture(t, session.Options{})
	last, err := f.repo.LastCollection(t.Context())
	require.NoError(t, err)
	require.Empty(t, last)
	require.ErrorIs(t, f.repo.MarkCollection(t.Context(), " "), session.ErrCorrupt)
	require.NoError(t, f.repo.MarkCollection(t.Context(), "2026-10-08"))
	last, err = f.repo.LastCollection(t.Context())
	require.NoError(t, err)
	require.Equal(t, "2026-10-08", last)
	require.NoError(t, f.service.MarkCollection(t.Context(), "2026-10-09"))
	last, err = f.service.LastCollection(t.Context())
	require.NoError(t, err)
	require.Equal(t, "2026-10-09", last)
	require.Contains(t, f.mr.Keys(), f.repo.base+sessionLastCollectionKey)
}

func TestAgentV3SessionDropLatestKeepsNewerAndReplies(t *testing.T) {
	f := newSessionFixture(t, session.Options{})
	nodes := map[int]session.Node{}
	for _, c := range []struct {
		agent string
		id    int
	}{{"A", 101}, {"A", 102}, {"A", 103}, {"B", 201}} {
		node, err := f.service.Commit(t.Context(), sessionRequest(t, f.scope, c.agent, nil, c.id, "turn"))
		require.NoError(t, err)
		nodes[c.id] = node
	}

	require.NoError(t, f.service.DropLatest(t.Context(), f.scope, "A", nodes[102].Ref))
	latest, err := sessionLatestRef(t, f, "A")
	require.NoError(t, err)
	require.Equal(t, nodes[103].Ref, latest)

	require.NoError(t, f.service.DropLatest(t.Context(), f.scope, "A", nodes[103].Ref))
	_, err = sessionLatestRef(t, f, "A")
	require.ErrorIs(t, err, session.ErrMiss)
	latest, err = sessionLatestRef(t, f, "B")
	require.NoError(t, err)
	require.Equal(t, nodes[201].Ref, latest)
	for _, id := range []int{101, 102, 103} {
		loaded := fixtureLoad(t, f, f.service, id)
		require.Equal(t, nodes[id].Ref, loaded.Parent.Ref())
	}

	require.NoError(t, f.service.DropLatest(t.Context(), f.scope, "A", session.NodeRef{DAGID: nodes[101].Ref.DAGID, NodeID: sessionRun(t)}))
	require.ErrorIs(t, f.service.DropLatest(t.Context(), f.scope, "B", nodes[101].Ref), session.ErrCorrupt)
	require.ErrorIs(t, f.service.DropLatest(t.Context(), f.scope, "", nodes[101].Ref), session.ErrCorrupt)

	next, err := f.service.Commit(t.Context(), sessionRequest(t, f.scope, "A", nil, 104, "turn"))
	require.NoError(t, err)
	latest, err = sessionLatestRef(t, f, "A")
	require.NoError(t, err)
	require.Equal(t, next.Ref, latest)
	f.mr.SetTime(f.now.Add(72 * time.Hour))
	require.NoError(t, f.service.Collect(t.Context()))
	_, err = sessionLatestRef(t, f, "A")
	require.ErrorIs(t, err, session.ErrMiss)
}

func TestAgentV3SessionDropLatestRemovesCompactedRedirect(t *testing.T) {
	f := newSessionFixture(t, session.Options{})
	parent, err := f.service.Commit(t.Context(), sessionRequest(t, f.scope, "A", nil, 101, "turn"))
	require.NoError(t, err)
	compacted, err := f.service.Commit(t.Context(), sessionCompactedRequest(t, f.scope, parent))
	require.NoError(t, err)
	require.Greater(t, compacted.CommitSequence, parent.CommitSequence)
	latest, err := sessionLatestRef(t, f, "A")
	require.NoError(t, err)
	require.Equal(t, compacted.Ref, latest)

	require.NoError(t, f.service.DropLatest(t.Context(), f.scope, "A", parent.Ref))
	_, err = sessionLatestRef(t, f, "A")
	require.ErrorIs(t, err, session.ErrMiss)

	parent, err = f.service.Commit(t.Context(), sessionRequest(t, f.scope, "A", nil, 102, "turn"))
	require.NoError(t, err)
	_, err = f.service.Commit(t.Context(), sessionCompactedRequest(t, f.scope, parent))
	require.NoError(t, err)
	newer, err := f.service.Commit(t.Context(), sessionRequest(t, f.scope, "A", nil, 103, "turn"))
	require.NoError(t, err)
	require.NoError(t, f.service.DropLatest(t.Context(), f.scope, "A", parent.Ref))
	latest, err = sessionLatestRef(t, f, "A")
	require.NoError(t, err)
	require.Equal(t, newer.Ref, latest)
}

func TestAgentV3SessionGCSameDAGMessageTakeoverLastAndNonlast(t *testing.T) {
	for _, otherDAG := range []bool{false, true} {
		t.Run(fmt.Sprintf("otherDAG=%t", otherDAG), func(t *testing.T) {
			f := newSessionFixture(t, session.Options{TTL: time.Hour})
			root, err := f.service.Commit(t.Context(), sessionRequest(t, f.scope, "A", nil, 101, "root"))
			require.NoError(t, err)
			loaded := fixtureLoad(t, f, f.service, 101)
			child, err := f.service.Commit(t.Context(), sessionRequest(t, f.scope, "A", loaded.Parent, 101, "same message child"))
			require.NoError(t, err)
			require.NoError(t, loaded.Parent.Close())
			require.Equal(t, root.Ref.DAGID, child.Ref.DAGID)
			require.Equal(t, child.Ref, sessionReadState(t, f).Messages["101"])
			f.mr.SetTime(f.now.Add(2 * time.Hour))
			var survivor session.Node
			if otherDAG {
				survivor, err = f.service.Commit(t.Context(), sessionRequest(t, f.scope, "B", nil, 202, "survivor"))
				require.NoError(t, err)
			}
			require.NoError(t, f.service.Collect(t.Context()))
			view := sessionReadState(t, f)
			require.NotContains(t, view.DAGs, root.Ref.DAGID)
			require.NotContains(t, view.Messages, "101")
			for _, node := range []session.Node{root, child} {
				_, err := os.Stat(sessionArchivePath(f.dir, node))
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			catalog, err := f.repo.Scopes(t.Context())
			require.NoError(t, err)
			if otherDAG {
				require.Len(t, view.DAGs, 1)
				require.Equal(t, survivor.Ref, view.Messages["202"])
				require.Equal(t, []session.Scope{f.scope}, catalog)
				_, err := os.Stat(sessionArchivePath(f.dir, survivor))
				require.NoError(t, err)
			} else {
				require.Empty(t, view.DAGs)
				require.Empty(t, view.Messages)
				require.Empty(t, catalog)
			}
		})
	}
}

func TestAgentV3SessionChainReadsAncestorsWithoutActivity(t *testing.T) {
	f := newSessionFixture(t, session.Options{})
	root, err := f.service.Commit(t.Context(), sessionRequest(t, f.scope, "A", nil, 101, "root"))
	require.NoError(t, err)
	loaded := fixtureLoad(t, f, f.service, 101)
	child, err := f.service.Commit(t.Context(), sessionRequest(t, f.scope, "A", loaded.Parent, 102, "child"))
	require.NoError(t, err)
	before := sessionReadState(t, f)
	f.mr.SetTime(f.now.Add(time.Hour))
	chain, err := f.repo.Chain(t.Context(), f.scope, child.Ref)
	require.NoError(t, err)
	require.Equal(t, []session.Node{root, child}, chain)
	turns, err := f.service.Replay(t.Context(), f.scope, child.Ref)
	require.NoError(t, err)
	require.Len(t, turns, 2)
	require.Equal(t, root, turns[0].Node)
	require.Len(t, turns[0].Delta, 2)
	require.Equal(t, "child", turns[1].Delta[0].Content)
	require.Equal(t, before, sessionReadState(t, f))
	_, err = f.repo.Chain(t.Context(), f.scope, session.NodeRef{DAGID: root.Ref.DAGID, NodeID: sessionRun(t)})
	require.ErrorIs(t, err, session.ErrMiss)
	_, err = f.repo.Chain(t.Context(), f.scope, session.NodeRef{DAGID: sessionRun(t), NodeID: sessionRun(t)})
	require.ErrorIs(t, err, session.ErrMiss)
}

func TestAgentV3SessionRedirectPublishMovesOnlyMappedMessages(t *testing.T) {
	tests := []struct {
		name         string
		prepare      func(t *testing.T, f *sessionFixture, source session.Node)
		wantMoved    []int
		wantLatest   bool
		wantStaleErr bool
	}{
		{name: "all mapped", wantMoved: []int{201, 202}, wantLatest: true},
		{name: "one remapped", prepare: func(t *testing.T, f *sessionFixture, source session.Node) {
			s, err := f.repo.scopeKeys(f.scope)
			require.NoError(t, err)
			other := session.NodeRef{DAGID: source.Ref.DAGID, NodeID: sessionRun(t)}
			require.NoError(t, f.repo.client.HSet(t.Context(), s.messages, "202", sessionEncode(other)).Err())
		}, wantMoved: []int{201}, wantLatest: true},
		{name: "newer latest keeps precedence", prepare: func(t *testing.T, f *sessionFixture, source session.Node) {
			_, err := f.service.Commit(t.Context(), sessionRequest(t, f.scope, source.Agent, nil, 301, "newer root"))
			require.NoError(t, err)
		}, wantMoved: []int{201, 202}},
		{name: "all moved", prepare: func(t *testing.T, f *sessionFixture, source session.Node) {
			s, err := f.repo.scopeKeys(f.scope)
			require.NoError(t, err)
			require.NoError(t, f.repo.client.HDel(t.Context(), s.messages, "201", "202").Err())
		}, wantStaleErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSessionFixture(t, session.Options{})
			req := sessionRequest(t, f.scope, "A", nil, 201, "source")
			req.Receipt.MessageIDs = []int{201, 202}
			source, err := f.service.Commit(t.Context(), req)
			require.NoError(t, err)
			if tt.prepare != nil {
				tt.prepare(t, f, source)
			}
			before := sessionReadState(t, f)
			compacted, err := f.service.Commit(t.Context(), sessionCompactedRequest(t, f.scope, source))
			if tt.wantStaleErr {
				require.ErrorIs(t, err, session.ErrStale)
				after := sessionReadState(t, f)
				require.Equal(t, before.Messages, after.Messages)
				require.Equal(t, before.Runs, after.Runs)
				require.Equal(t, before.DAGs[source.Ref.DAGID], after.DAGs[source.Ref.DAGID])
				return
			}
			require.NoError(t, err)
			require.Nil(t, compacted.Parent)
			require.NotEqual(t, source.Ref.DAGID, compacted.Ref.DAGID)
			require.Equal(t, &source.Ref, compacted.RedirectedFrom)
			require.Equal(t, tt.wantMoved, compacted.ReplyMessageIDs)
			state := sessionReadState(t, f)
			for _, id := range tt.wantMoved {
				require.Equal(t, compacted.Ref, state.Messages[strconv.Itoa(id)])
			}
			require.Equal(t, before.DAGs[source.Ref.DAGID], state.DAGs[source.Ref.DAGID])
			latest, err := f.service.Load(t.Context(), session.Selection{Scope: f.scope, Agent: "A", Mode: session.SelectLatest, LoadOnly: true})
			require.NoError(t, err)
			t.Cleanup(func() { _ = latest.Parent.Close() })
			if tt.wantLatest {
				require.Equal(t, compacted.Ref, latest.Parent.Ref())
				require.Equal(t, "<session_summary>older turns</session_summary>", latest.Messages[0].Content)
			} else {
				require.NotEqual(t, compacted.Ref, latest.Parent.Ref())
			}
			replay, err := f.service.Load(t.Context(), session.Selection{Scope: f.scope, Mode: session.SelectReply, ReplyMessageID: tt.wantMoved[0], LoadOnly: true})
			require.NoError(t, err)
			t.Cleanup(func() { _ = replay.Parent.Close() })
			require.Equal(t, compacted.Ref, replay.Parent.Ref())
			require.True(t, replay.Parent.ContainsReplyMessageID(tt.wantMoved[0]))
			require.Len(t, replay.Messages, 3)
			again, err := f.service.Commit(t.Context(), session.CommitRequest{Scope: f.scope, Agent: compacted.Agent, RunID: compacted.RunID, Capture: sessionCompactedRequest(t, f.scope, source).Capture, Receipt: session.DeliveryReceipt{MessageIDs: source.ReplyMessageIDs, RedirectFrom: &source.Ref}})
			require.NoError(t, err)
			require.Equal(t, compacted, again)
		})
	}
}

func TestAgentV3SessionRedirectRejectsChildAndInvalidSource(t *testing.T) {
	f := newSessionFixture(t, session.Options{})
	source, err := f.service.Commit(t.Context(), sessionRequest(t, f.scope, "A", nil, 201, "source"))
	require.NoError(t, err)
	loaded := fixtureLoad(t, f, f.service, 201)
	req := sessionCompactedRequest(t, f.scope, source)
	req.Parent = loaded.Parent
	req.Capture.Bootstrap = nil
	_, err = f.service.Commit(t.Context(), req)
	require.ErrorIs(t, err, session.ErrCorrupt)
	req = sessionCompactedRequest(t, f.scope, source)
	req.Receipt.RedirectFrom = &session.NodeRef{DAGID: "bad", NodeID: "bad"}
	_, err = f.service.Commit(t.Context(), req)
	require.ErrorIs(t, err, session.ErrCorrupt)
}

func TestAgentV3SessionRedirectSurvivesSourceCollection(t *testing.T) {
	f := newSessionFixture(t, session.Options{TTL: 2 * time.Hour})
	source, err := f.service.Commit(t.Context(), sessionRequest(t, f.scope, "A", nil, 201, "source"))
	require.NoError(t, err)
	f.mr.SetTime(f.now.Add(time.Hour))
	compacted, err := f.service.Commit(t.Context(), sessionCompactedRequest(t, f.scope, source))
	require.NoError(t, err)
	f.mr.SetTime(f.now.Add(2*time.Hour + time.Second))
	require.NoError(t, f.service.Collect(t.Context()))
	state := sessionReadState(t, f)
	require.NotContains(t, state.DAGs, source.Ref.DAGID)
	require.Contains(t, state.DAGs, compacted.Ref.DAGID)
	require.Equal(t, compacted.Ref, state.Messages["201"])
	_, err = os.Stat(sessionArchivePath(f.dir, source))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(sessionArchivePath(f.dir, compacted))
	require.NoError(t, err)
}

func TestAgentV3SessionContextRejectionIsCandidateAndModelScoped(t *testing.T) {
	f := newSessionFixture(t, session.Options{TTL: time.Hour})
	older, err := f.service.Commit(t.Context(), sessionRequest(t, f.scope, "A", nil, 101, "older"))
	require.NoError(t, err)
	newer, err := f.service.Commit(t.Context(), sessionRequest(t, f.scope, "A", nil, 102, "newer"))
	require.NoError(t, err)
	archive, err := os.ReadFile(sessionArchivePath(f.dir, newer))
	require.NoError(t, err)
	s, err := f.repo.scopeKeys(f.scope)
	require.NoError(t, err)
	d := s.dag(newer.Ref.DAGID)
	meta := f.repo.client.Get(t.Context(), d.meta).Val()
	f.mr.SetTime(f.now.Add(30 * time.Minute))
	key := "agent-A/model-X:\x00key"
	require.NoError(t, f.repo.RejectContext(t.Context(), f.scope, newer.Ref, key))
	require.NoError(t, f.repo.RejectContext(t.Context(), f.scope, newer.Ref, key))
	for _, mode := range []session.SelectionMode{session.SelectLatest, session.SelectReply} {
		sel := session.Selection{Scope: f.scope, Agent: "A", Mode: mode, ReplyMessageID: 102, ContextKey: key}
		pin, err := f.repo.ResolveAndPin(t.Context(), sel, sessionRun(t), time.Hour)
		require.ErrorIs(t, err, session.ErrContextRejected)
		require.Equal(t, session.Pinned{}, pin)
		for _, otherKey := range []string{"", "agent-A/model-Y", "agent-B/model-X"} {
			sel.ContextKey = otherKey
			pin, err := f.repo.ResolveAndPin(t.Context(), sel, sessionRun(t), time.Hour)
			require.NoError(t, err)
			require.Equal(t, newer.Ref, pin.Nodes[0].Ref)
			require.NoError(t, f.repo.Release(t.Context(), f.scope, pin.Lease))
		}
	}
	oldPin, err := f.repo.ResolveAndPin(t.Context(), session.Selection{Scope: f.scope, Mode: session.SelectReply, ReplyMessageID: 101, ContextKey: key}, sessionRun(t), time.Hour)
	require.NoError(t, err)
	require.Equal(t, older.Ref, oldPin.Nodes[0].Ref)
	require.NoError(t, f.repo.Release(t.Context(), f.scope, oldPin.Lease))
	require.Equal(t, meta, f.repo.client.Get(t.Context(), d.meta).Val())
	after, err := os.ReadFile(sessionArchivePath(f.dir, newer))
	require.NoError(t, err)
	require.Equal(t, archive, after)
	f.mr.SetTime(f.now.Add(2 * time.Hour))
	require.NoError(t, f.service.Collect(t.Context()))
	require.Equal(t, sessionRedisNone, f.repo.client.Type(t.Context(), d.rejectedContexts).Val())
}

func TestAgentV3SessionGCHandlesCrashedCompactedRootPublishedIntent(t *testing.T) {
	f := newSessionFixture(t, session.Options{TTL: time.Hour})
	source, err := f.service.Commit(t.Context(), sessionRequest(t, f.scope, "A", nil, 201, "source"))
	require.NoError(t, err)
	files, err := session.NewFileStore(f.dir)
	require.NoError(t, err)
	defer files.Close()
	var compacted session.Node
	require.NoError(t, files.WithScopeLock(t.Context(), f.scope, func(fs *session.ScopeFiles) error {
		req := sessionCompactedRequest(t, f.scope, source)
		intent, err := f.repo.Reserve(t.Context(), session.Reservation{Scope: f.scope, Agent: req.Agent, RunID: req.RunID}, time.Minute)
		require.NoError(t, err)
		digest, size, err := fs.WriteAtomic(intent.Node, req.Capture)
		require.NoError(t, err)
		compacted, err = f.repo.Publish(t.Context(), f.scope, intent, digest, size, req.Receipt)
		return err
	}))
	f.mr.SetTime(f.now.Add(2 * time.Hour))
	deletions, err := f.repo.ClaimDeleting(t.Context(), f.scope, time.Hour)
	require.NoError(t, err)
	var found bool
	for _, d := range deletions {
		if d.DAGID == compacted.Ref.DAGID {
			found = true
			require.Len(t, d.Intents, 1)
			require.Equal(t, &source.Ref, d.Intents[0].Node.RedirectedFrom)
		}
	}
	require.True(t, found)
	require.NoError(t, f.service.Collect(t.Context()))
	require.NotContains(t, sessionReadState(t, f).DAGs, compacted.Ref.DAGID)
	_, err = os.Stat(sessionArchivePath(f.dir, compacted))
	require.ErrorIs(t, err, os.ErrNotExist)
}
