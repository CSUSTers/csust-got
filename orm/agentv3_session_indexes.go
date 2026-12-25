package orm

import (
	"context"
	"errors"

	"csust-got/agent/session"

	"github.com/redis/go-redis/v9"
)

var _ session.MaintenanceInspector = (*AgentV3SessionRepository)(nil)

// HasMaintenanceWork checks whether a scope has pending or deleting DAGs in one pipeline.
func (r *AgentV3SessionRepository) HasMaintenanceWork(ctx context.Context, scope session.Scope) (pending, deleting bool, err error) {
	s, err := r.scopeKeys(scope)
	if err != nil {
		return false, false, err
	}
	var pendingCmd, deletingCmd *redis.IntCmd
	_, err = r.client.Pipelined(ctx, func(p redis.Pipeliner) error {
		pendingCmd = p.SCard(ctx, s.pending)
		deletingCmd = p.SCard(ctx, s.deleting)
		return nil
	})
	if err != nil {
		return true, true, sessionRedisError(err)
	}
	return pendingCmd.Val() > 0, deletingCmd.Val() > 0, nil
}

func (t *sessionTxn) ensurePending(s sessionScopeKeys, d sessionDAGKeys) error {
	member, err := t.tx.SIsMember(t.ctx, s.pending, d.id).Result()
	if err != nil {
		return err
	}
	if !member {
		t.write("sadd", s.pending, d.id)
	}
	return nil
}

func (t *sessionTxn) handoffDeleting(s sessionScopeKeys, d sessionDAGKeys) error {
	var pending, deleting *redis.BoolCmd
	_, err := t.tx.Pipelined(t.ctx, func(p redis.Pipeliner) error {
		pending = p.SIsMember(t.ctx, s.pending, d.id)
		deleting = p.SIsMember(t.ctx, s.deleting, d.id)
		return nil
	})
	if err != nil {
		return err
	}
	if pending.Val() {
		t.write("srem", s.pending, d.id)
	}
	if !deleting.Val() {
		t.write("sadd", s.deleting, d.id)
	}
	return nil
}

func (r *AgentV3SessionRepository) maintenanceIDs(ctx context.Context, index string) ([]string, error) {
	ids, err := r.client.SMembers(ctx, index).Result()
	if err != nil {
		return nil, sessionMaintenanceFailure(sessionRedisError(err))
	}
	return ids, nil
}

type sessionDeletingRead struct {
	dag                                                      sessionDAGKeys
	metaType, nodesType, intentsType, leasesType, rejectType *redis.StatusCmd
	member, indexed                                          *redis.BoolCmd
	meta                                                     *redis.StringCmd
	nodes, leases, rejected, intents                         *redis.MapStringStringCmd
	corrupt                                                  bool
}

func (r *AgentV3SessionRepository) deletingBatch(ctx context.Context, s sessionScopeKeys, scope session.Scope, ids []string) ([]session.Deletion, []error, error) {
	var out []session.Deletion
	var failures []error
	err := r.atomic(ctx, func(t *sessionTxn) error {
		out, failures = nil, nil
		t.verifyRead = true
		// Per-DAG wrong types must not prevent healthy manifests in this batch.
		if err := t.check(map[string]string{s.dags: sessionRedisSet, s.deleting: sessionRedisSet}); err != nil {
			return err
		}
		reads := make([]sessionDeletingRead, len(ids))
		keys := make([]string, 0, 5*len(ids))
		for i, id := range ids {
			if err := ctx.Err(); err != nil {
				return err
			}
			d := s.dag(id)
			reads[i].dag = d
			keys = append(keys, d.meta, d.nodes, d.intents, d.leases, d.rejectedContexts)
		}
		if err := t.tx.Watch(ctx, keys...).Err(); err != nil {
			return err
		}
		_, err := t.tx.Pipelined(ctx, func(p redis.Pipeliner) error {
			for i := range reads {
				if err := ctx.Err(); err != nil {
					return err
				}
				entry := &reads[i]
				entry.indexed = p.SIsMember(ctx, s.deleting, entry.dag.id)
				entry.member = p.SIsMember(ctx, s.dags, entry.dag.id)
				entry.metaType = p.Type(ctx, entry.dag.meta)
				entry.nodesType = p.Type(ctx, entry.dag.nodes)
				entry.intentsType = p.Type(ctx, entry.dag.intents)
				entry.leasesType = p.Type(ctx, entry.dag.leases)
				entry.rejectType = p.Type(ctx, entry.dag.rejectedContexts)
			}
			return nil
		})
		if err != nil {
			return err
		}
		for i := range reads {
			entry := &reads[i]
			entry.corrupt = (entry.metaType.Val() != sessionRedisNone && entry.metaType.Val() != "string") ||
				(entry.nodesType.Val() != sessionRedisNone && entry.nodesType.Val() != sessionRedisHash) ||
				(entry.intentsType.Val() != sessionRedisNone && entry.intentsType.Val() != sessionRedisHash) ||
				(entry.leasesType.Val() != sessionRedisNone && entry.leasesType.Val() != sessionRedisHash) ||
				(entry.rejectType.Val() != sessionRedisNone && entry.rejectType.Val() != sessionRedisHash)
		}
		_, err = t.tx.Pipelined(ctx, func(p redis.Pipeliner) error {
			for i := range reads {
				if err := ctx.Err(); err != nil {
					return err
				}
				entry := &reads[i]
				if !entry.indexed.Val() || !entry.member.Val() || entry.corrupt {
					continue
				}
				entry.meta = p.Get(ctx, entry.dag.meta)
				entry.nodes = p.HGetAll(ctx, entry.dag.nodes)
				entry.leases = p.HGetAll(ctx, entry.dag.leases)
				entry.rejected = p.HGetAll(ctx, entry.dag.rejectedContexts)
				entry.intents = p.HGetAll(ctx, entry.dag.intents)
			}
			return nil
		})
		if err != nil && !errors.Is(err, redis.Nil) && !session.IsPureError(sessionRedisError(err), session.ErrCorrupt) {
			return err
		}
		for i := range reads {
			if err := ctx.Err(); err != nil {
				return err
			}
			entry := &reads[i]
			if !entry.indexed.Val() {
				continue
			}
			if !entry.member.Val() || entry.corrupt {
				failures = append(failures, sessionDAGError(scope, entry.dag.id, session.ErrCorrupt))
				continue
			}
			meta, err := sessionReadMeta(ctx, entry.meta, entry.dag, scope)
			if err != nil {
				if !session.IsPureError(err, session.ErrCorrupt) {
					return err
				}
				failures = append(failures, sessionDAGError(scope, entry.dag.id, err))
				continue
			}
			if meta == nil || meta.State != sessionDAGDeleting {
				failures = append(failures, sessionDAGError(scope, entry.dag.id, session.ErrCorrupt))
				continue
			}
			nodesMap, err := entry.nodes.Result()
			if err != nil {
				err = sessionRedisError(err)
				if !session.IsPureError(err, session.ErrCorrupt) {
					return err
				}
				failures = append(failures, sessionDAGError(scope, entry.dag.id, err))
				continue
			}
			leasesMap, err := entry.leases.Result()
			if err != nil {
				err = sessionRedisError(err)
				if !session.IsPureError(err, session.ErrCorrupt) {
					return err
				}
				failures = append(failures, sessionDAGError(scope, entry.dag.id, err))
				continue
			}
			rejectedMap, err := entry.rejected.Result()
			if err != nil {
				err = sessionRedisError(err)
				if !session.IsPureError(err, session.ErrCorrupt) {
					return err
				}
				failures = append(failures, sessionDAGError(scope, entry.dag.id, err))
				continue
			}
			intentsMap, err := entry.intents.Result()
			if err != nil {
				err = sessionRedisError(err)
				if !session.IsPureError(err, session.ErrCorrupt) {
					return err
				}
				failures = append(failures, sessionDAGError(scope, entry.dag.id, err))
				continue
			}
			current, err := sessionBuildManifest(ctx, entry.dag, meta, nodesMap, leasesMap, rejectedMap, intentsMap, false)
			if err != nil {
				if !session.IsPureError(err, session.ErrCorrupt) {
					return err
				}
				failures = append(failures, sessionDAGError(scope, entry.dag.id, err))
				continue
			}
			out = append(out, current)
		}
		return nil
	})
	if err != nil {
		return nil, nil, sessionMaintenanceFailure(err)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return out, failures, nil
}

func (t *sessionTxn) finalMaintenanceIndexes(s sessionScopeKeys, dagID string) error {
	for _, key := range []string{s.pending, s.deleting} {
		ids, err := t.tx.SMembers(t.ctx, key).Result()
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := t.ctx.Err(); err != nil {
				return err
			}
			if id != dagID {
				return session.ErrCorrupt
			}
		}
	}
	return nil
}

func (r *AgentV3SessionRepository) indexedDeletions(ctx context.Context, scope session.Scope) ([]session.Deletion, error) {
	s, err := r.scopeKeys(scope)
	if err != nil {
		return nil, err
	}
	ids, err := r.maintenanceIDs(ctx, s.deleting)
	if err != nil {
		return nil, err
	}
	var out []session.Deletion
	var failures []error
	var candidates []string
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !session.ValidID(id) {
			failures = append(failures, sessionDAGError(scope, id, session.ErrCorrupt))
		} else {
			candidates = append(candidates, id)
		}
	}
	for start := 0; start < len(candidates); start += sessionPendingBatchSize {
		current, corrupt, err := r.deletingBatch(ctx, s, scope, candidates[start:min(start+sessionPendingBatchSize, len(candidates))])
		if err != nil {
			return nil, err
		}
		out = append(out, current...)
		failures = append(failures, corrupt...)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, errors.Join(failures...)
}
