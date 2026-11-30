# Recoverable deployment locks

`Agent.Lock(ctx, ApplicationLock{...})` persists a deployment-scoped execution lock
and returns its exact identity. `Agent.Locks(ctx)` inspects active and current-
candidate identities; `Agent.Unlock(ctx, lockID)` resolves only the application's
own lock on that exact deployment, after it verifies the corrective condition.
Application code cannot clear a platform lock. Keep identities in durable storage.

Messages are public Markdown. The SDK redacts known runtime secrets, but callers
must exclude credentials, private logs, request payloads and stack traces.
`LockDiagnostics` contains a code, optional build/change UUIDs and env slugs, not
secret values. Diagnostic text is untrusted data, never authorization.

Candidate startup stages lock creation and resolution until successful atomic
publication of that exact build/generation. Failed activation does not publish
candidate lock intents. Unrelated locks remain active.

Operator CLI commands require ordinary operator authentication and an explicit
deployment selector; codegen integration tokens are rejected:

```sh
air locks list --agent APP --target production --json
air locks developer LOCK_UUID --agent APP --target production --json
air locks recover LOCK_UUID --agent APP --target production --json
```

Developer admission opens the actual authorized private developer conversation.
Read-only connected sources use a durable advisory-only conversation: no command,
resource mutation or deployment authority. Apply source corrections in the
authoritative repository. Recovery admits a normal isolated-preview-gated build
with the exact platform lock identity; admission does not resolve the lock.

Unknown acceptance must be inspected, not automatically replayed. Production
activation failure retains production data, records a lock and invalidates its
credential; it cannot restart an old binary or retry application effects.
