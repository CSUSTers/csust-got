package session

import (
	"context"
	"errors"
	"io/fs"
)

// Recover retries durable intents and already-deleting DAGs without claiming idle
// active DAGs. It is safe to call at startup and between scheduled collections.
func (s *Service) Recover(ctx context.Context) error {
	return s.maintain(ctx, false)
}

// Collect also claims idle active DAGs. The caller schedules it at local 02:00.
func (s *Service) Collect(ctx context.Context) error {
	return s.maintain(ctx, true)
}

func (s *Service) maintain(ctx context.Context, collectExpired bool) error {
	op, done, err := s.track(ctx)
	if err != nil {
		return err
	}
	defer done()
	catalog, cancel := context.WithTimeout(op, s.options.OperationTimeout)
	scopes, err := s.repo.Scopes(catalog)
	cancel()
	if err != nil && !IsPureError(err, ErrCorrupt) {
		return err
	}
	var failures []error
	if err != nil {
		failures = append(failures, err)
	}
	scopeTimeout := s.options.OperationTimeout
	if collectExpired {
		scopeTimeout = s.options.CollectTimeout
	}
	for _, scope := range scopes {
		if err = op.Err(); err != nil {
			return errors.Join(err, errors.Join(failures...))
		}
		scopeCtx, scopeCancel := context.WithTimeout(op, scopeTimeout)
		err = s.maintainScope(scopeCtx, scope, collectExpired)
		scopeCancel()
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(op.Err(), errors.Join(failures...))
}

// maintainScope skips locking idle scopes during Recover, runs pure-Redis ClaimDeleting/Deleting
// outside the scope lock, and locks per DAG removal so loads and commits interleave.
func (s *Service) maintainScope(ctx context.Context, scope Scope, collectExpired bool) error {
	checkPending, checkDeleting := true, true
	if inspector, ok := s.repo.(MaintenanceInspector); ok {
		hasPending, hasDeleting, err := inspector.HasMaintenanceWork(ctx, scope)
		if err == nil {
			checkPending = hasPending
			checkDeleting = hasDeleting
		}
	}

	var recoveryErrors []error
	if checkPending {
		err := s.files.WithScopeLock(ctx, scope, func(files *ScopeFiles) error {
			var err error
			recoveryErrors, err = s.recoverIntents(ctx, files, scope)
			return err
		})
		if err != nil {
			return errors.Join(err, errors.Join(recoveryErrors...))
		}
	}

	var deletions []Deletion
	if collectExpired || checkDeleting {
		var err error
		if collectExpired {
			deletions, err = s.repo.ClaimDeleting(ctx, scope, s.options.TTL)
		} else {
			deletions, err = s.repo.Deleting(ctx, scope)
		}
		if err != nil && !IsPureError(err, ErrCorrupt) {
			return errors.Join(err, errors.Join(recoveryErrors...))
		}
		if err != nil {
			recoveryErrors = append(recoveryErrors, err)
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(err, errors.Join(recoveryErrors...))
		}
	}

	for _, deletion := range deletions {
		if err := ctx.Err(); err != nil {
			return errors.Join(err, errors.Join(recoveryErrors...))
		}
		err := s.files.WithScopeLock(ctx, scope, func(files *ScopeFiles) error {
			return s.removeDeletion(ctx, files, scope, deletion)
		})
		if err != nil {
			recoveryErrors = append(recoveryErrors, err)
		}
	}
	return errors.Join(ctx.Err(), errors.Join(recoveryErrors...))
}

func (s *Service) recoverIntents(ctx context.Context, files *ScopeFiles, scope Scope) ([]error, error) {
	intents, err := s.repo.Pending(ctx, scope)
	if err != nil && !IsPureError(err, ErrCorrupt) {
		return nil, err
	}
	var recoveryErrors []error
	if err != nil {
		recoveryErrors = append(recoveryErrors, err)
	}
	for _, intent := range intents {
		if err = ctx.Err(); err != nil {
			return recoveryErrors, err
		}
		if intent.Status == "published" {
			err = s.repo.FinishIntent(ctx, scope, intent)
		} else {
			err = s.abortIntent(ctx, files, scope, intent)
		}
		if err != nil {
			recoveryErrors = append(recoveryErrors, err)
		}
	}
	return recoveryErrors, ctx.Err()
}

func (s *Service) removeDeletion(ctx context.Context, files *ScopeFiles, scope Scope, deletion Deletion) error {
	if !ValidID(deletion.DAGID) || !ValidID(deletion.Generation) {
		return ErrCorrupt
	}
	var removeErrors []error
	for _, n := range deletion.Nodes {
		if err := ctx.Err(); err != nil {
			return errors.Join(err, errors.Join(removeErrors...))
		}
		if n.Scope != scope || n.Ref.DAGID != deletion.DAGID {
			removeErrors = append(removeErrors, ErrCorrupt)
		}
	}
	for _, i := range deletion.Intents {
		if err := ctx.Err(); err != nil {
			return errors.Join(err, errors.Join(removeErrors...))
		}
		if i.Node.Scope != scope || i.Node.Ref.DAGID != deletion.DAGID || i.Lease.Generation != deletion.Generation {
			removeErrors = append(removeErrors, ErrCorrupt)
		}
	}
	if len(removeErrors) > 0 {
		return errors.Join(removeErrors...)
	}

	dag, openErr := files.openDAG(deletion.DAGID)
	if openErr != nil && !errors.Is(openErr, fs.ErrNotExist) {
		return openErr
	}
	if dag != nil {
		removedAny := false
		for _, n := range deletion.Nodes {
			if err := ctx.Err(); err != nil {
				return errors.Join(err, errors.Join(removeErrors...), dag.close())
			}
			removed, err := dag.removeNoSync(n)
			if removed {
				removedAny = true
			}
			if err != nil {
				removeErrors = append(removeErrors, err)
			}
		}
		for _, i := range deletion.Intents {
			if err := ctx.Err(); err != nil {
				return errors.Join(err, errors.Join(removeErrors...), dag.close())
			}
			removed, err := dag.removeNoSync(i.Node)
			if removed {
				removedAny = true
			}
			if err != nil {
				removeErrors = append(removeErrors, err)
			}
		}
		var syncErr error
		if removedAny {
			syncErr = dag.sync()
		}
		closeErr := dag.close()
		if err := errors.Join(syncErr, closeErr); err != nil {
			removeErrors = append(removeErrors, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, errors.Join(removeErrors...))
	}
	if len(removeErrors) > 0 {
		return errors.Join(removeErrors...)
	}
	// If an unknown file prevents rmdir, retain the tombstone for diagnosis/retry.
	if err := files.RemoveEmptyDAG(deletion.DAGID); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.repo.FinishDelete(ctx, scope, deletion)
}
