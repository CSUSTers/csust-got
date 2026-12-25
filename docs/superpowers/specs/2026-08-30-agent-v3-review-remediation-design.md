# Agent v3 Runtime and State Safety Contracts

## Goal

This specification covers Go context persistence and tracing, startup configuration validation, and deployment verification. The Runtime and the Fetch broker have their own repository, which describes their [trust model](https://github.com/CSUSTers/agent-runtime/blob/v0.3.0/docs/security.md), [workspaces and reset](https://github.com/CSUSTers/agent-runtime/blob/v0.3.0/docs/api.md) and [Fetch](https://github.com/CSUSTers/agent-runtime/blob/v0.3.0/docs/fetch.md).

The supported coordination boundary is one Runtime process. This contract doesn't introduce distributed filesystem locks, force-reset or a new memory schema. MCP/MCPO egress remains separate from Fetch, and generic read-only `/skills` access remains available.

## Redis State Consistency

Redis writers use `WATCH`/`MULTI` without changing the existing keys:

- summary rebuild reads the expected summary version before loading turns and retries the complete read/compute/CAS sequence on conflict;
- memory snapshot rebuild reads its expected version before listing items and retries the complete sequence on conflict;
- `trace:last` writes only when `(FinishedAt, RunID)` is newer than the stored value.

Memory mutation rebuilds also clean stale active IDs. Retries are bounded and return an error rather than committing stale content. Memory items, active-set, snapshot and epoch are persistent keys, not rolling-summary TTL data; legacy memory TTLs are cleared on the current read/write paths. The [memory contract](../../agent_memory.md) defines capacity, deletion epochs, session invalidation, migration and rollback.

## Trace Writes and Permissions

Marshal outside the write lock, append the newline to the payload, then serialize each process's complete-record writes through a shared sink lock. Existing single-process deployment contracts do not require cross-process file locking. Go creates trace directories and files as owner-only and tightens existing targets before writing. Runtime keeps its existing audit semantics while making JSONL records indivisible within the process.

## Startup and Deployment Contracts

Configuration validation rejects a globally enabled Agent v3 setup when an enabled v3 chat cannot use the configured Runtime. Request-time checks remain defensive. `custom.yaml` stays optional and ignored by Git/Docker, but an existing unreadable or malformed file produces an explicit diagnostic instead of disappearing silently.

English and Chinese quick-start/upgrade instructions list required Compose inputs.

## Verification

- Go: deterministic Redis conflict tests, memory TTL tests, concurrent trace tests, permissions tests on Unix, config validation tests, race detector, full suite.
- Deployment: Compose config checks with required inputs, README command review, the host validator where the current platform supports it.

## Non-Goals

No rich-message contract change, stable-prefix redesign, MCP routing change, `/skills` capability removal, per-namespace disk quota, force-reset, log rotation service, Broker shutdown protocol, or unrelated cleanup.
