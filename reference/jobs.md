# Durable jobs

## Asynchronous tools

Sol provider attempts have a 15-minute wall ceiling and five-minute meaningful
progress inactivity ceiling, including setup and first-token thinking. Each tool
receives a fresh ten-minute ceiling independent of model time and earlier tools;
operation-specific, caller and task deadlines can be shorter. Tools must honor
their context. Use
`RegisterAsyncTool` for reports, imports, builds, or other potentially long work;
the tool should return its accepted `AsyncTask` rather than wait for job output.
Use the existing typed `Job` timeout, attempts, concurrency, progress and effect
deduplication policy. Do not detach a Go goroutine or create a second reasoning
loop to make a synchronous tool appear asynchronous. A foreground deadline does
not cancel an independently accepted durable job or undo external effects.
Unknown interrupted foreground effects require inspection before any retry.

`RegisterAsyncTool` exposes a typed durable job as a tool that returns immediately
after acceptance. Register the declaration in the agent definition factory:

```go
agentsdk.RegisterAsyncTool(agent, &agentsdk.AsyncTool[ReportInput, ReportOutput]{
    Access: agentsdk.AccessUser,
    Job: &agentsdk.Job[ReportInput, ReportOutput]{
        Name: "generate_report",
        Description: "Generate an account report.",
        Version: 1,
        Timeout: 10 * time.Minute,
        MaxAttempts: 3,
        MaxConcurrency: 2,
        Handler: func(ctx context.Context, job agentsdk.JobContext, in ReportInput) (ReportOutput, error) {
            return ReportOutput{Path: "reports/" + job.ID + ".pdf"}, nil
        },
    },
})
```

The immediate result is an `AsyncTask` with exact `id` and `status` fields; the ID
has the form `job:<uuid>`. Global task controls expose `tasks.get({id})` and
`tasks.cancel({id})`. Hosted conversations also expose
`tasks.subscribe({id, notifyAfterMs?})`, which returns promptly and queues terminal
completion into the conversation inbox. Active reasoning reads it after the current
model/tool batch; an idle conversation starts a response, and a pending permission
decision retains it. Stateless MCP callers observe work with `tasks.get`
or `tasks.list`. Task handles identify logical work, not execution attempts.
Job handlers retain their typed contract, progress, cancellation and idempotency
requirements. Registering the async tool also registers its job contract; do not
register a second job with the same name/version.

## Job contracts

Jobs are typed, versioned contracts with durable lifecycle state and at-least-once
delivery. Input must be a struct. Use `JobContext.ID` as the idempotency key.
`JobContext.ScheduledAt` contains the intended occurrence time for cron and
delayed jobs and is nil for immediate jobs.

For each agent, Airlock permanently records the contract for each job name and
version, including inactive versions. Input/output schema hashes, `Timeout`, and
`MaxAttempts` are immutable. `Description`, `MaxConcurrency` and `OverlapPolicy` may change.
Restore the recorded values for an accidental change; intentional contract
changes require an explicit new version. Keep the original version registered
with its original contract while queued or running jobs require it. A handler
that rejects work still needs to preserve that contract; ordinary handler errors
are terminal, regardless of `MaxAttempts`.

`go tool air build` validates deterministic local source/domain tests without a
host or database. A passing local build is not a deployment compatibility check.
`go tool air deploy --target <name>` uploads
source; Airlock checks the built candidate against its persisted history before
cutover. Offline validation cannot establish compatibility with that history.

Declare jobs and crons in the definition factory. Registration is offline and
is included in the complete canonical `Agent.Manifest()`; it must not enqueue or
perform runtime work. Job handles are late-bound: `Enqueue`, `EnqueueAt`, `Get`,
and `Cancel` are available after `Start`. `Serve` starts and synchronizes the
runtime before serving deliveries. Startup/sync/job integration uses a real
remote target and its admitted host controller. Durable startup work belongs in a job rather
than a process-local `OnStart` hook.

Handlers can synchronously persist a progress snapshot for their active delivery:

```go
err := job.ReportProgress(ctx, agentsdk.JobProgress{
    Phase:     "rendering",
    Message:   "Rendered 40 of 100 pages",
    Completed: 40,
    Total:     100,
})
```

`Phase` must be nonblank after trimming and at most 128 bytes. `Message` is at
most 4096 bytes. Counts are nonnegative; a zero total requires zero completed,
and a positive total requires completed not to exceed total. Reporting blocks
until Airlock durably accepts the snapshot and returns any rejection to the
handler. It is available only on the `JobContext` and `context.Context` passed
to the active delivery attempt. A delivery without progress authorization still
runs, but `ReportProgress` returns an error.

```go
type ReportInput struct {
    AccountID string `json:"accountId"`
}
type ReportOutput struct {
    Path string `json:"path"`
}

reports := agentsdk.RegisterJob(agent, &agentsdk.Job[ReportInput, ReportOutput]{
    Name:           "generate_report",
    Version:        1,
    Description:    "Generate a report and store it.",
    Timeout:        10 * time.Minute,
    MaxAttempts:    3,
    MaxConcurrency: 2,
    Handler: func(ctx context.Context, job agentsdk.JobContext, in ReportInput) (ReportOutput, error) {
        // Commit effects idempotently under job.ID.
        return ReportOutput{Path: "reports/" + job.ID + ".pdf"}, nil
    },
})
```

Enqueue IDs are canonical non-nil UUIDs chosen by the caller. Retrying the same
work and ID from the same source run while Airlock retains the job is idempotent
and returns the existing job. A different source run cannot reuse that ID because
Airlock preserves the original job provenance. Airlock retains terminal jobs for
30 days; reusing an ID after retention creates new work, so handlers must retain
domain-level effect deduplication for as long as their side effects require it.
`Get` returns typed output after success.

Each concrete runtime accepts at most 1000 nonterminal jobs, including future
jobs, retry waiting and running/cancellation-requested jobs until terminal.
`Enqueue` and `EnqueueAt` return `*agentsdk.JobQueueFullError` for typed HTTP 429
`job_queue_full` backpressure. Inspect `Retryable`, `Limit`, `ObservedCount` and
`CountRelation`; `at_least` is a lower bound, not an exact large-backlog total.
No new job is accepted on this error. Retry the same work ID with bounded caller
backoff when capacity is available; equivalent retained-job replays succeed even
at capacity. Do not replay uncertain external effects to retry admission.
Queue-full does not grant a replacement delivery or change the rule that ordinary
handler errors are terminal. Existing jobs above the cap remain stored and drain;
there are no reserved/exempt jobs or overflow queues.

`Job.OverlapPolicy` controls automatic cron admission. Its zero value and
`agentsdk.JobOverlapSkip` mean `skip`: when the same concrete runtime, handler
name and version already has queued or running work, the due occurrence is
consumed without creating a job. This includes manually accepted jobs, future
queued work, retry backoff and cancellation-requested running jobs. A stale lease
does not release the logical job's slot. Different definitions, versions and
production/preview runtimes remain independent. Intentional overlap uses
`OverlapPolicy: agentsdk.JobOverlapAllow` (`allow`); `MaxConcurrency` still limits
delivery attempts. Unknown nonempty policies fail declaration validation.

This is a cron-only policy: manual fire, `Enqueue`, `EnqueueAt` and explicit retry
remain intentional requests, even when another job is active. Delivery remains
at least once; this policy does not cancel previous work, change recovery, undo
effects or make external operations exactly once. A handler that returns a
connector task handle has completed its own work; detached connector tasks do not
keep the parent job active. Wait for owned work in the handler when its lifetime
must be protected by the job's cron admission policy.

Cron processes missed occurrences individually. With `allow`, every due
occurrence is accepted as capacity permits. With `skip`, due occurrences
encountered while work is active are skipped rather than queued for replay.
At capacity the cursor does not advance: pending jobs are bounded, but accumulated
catch-up age and obligations are not discarded. Static cron input is copied unchanged;
`JobContext.ScheduledAt` identifies the intended occurrence and `JobContext.ID`
is the stable effect-deduplication key across its delivery attempts. Different
occurrences have different IDs. Cron materialization takes durable fair turns
across eligible non-full runtimes independently of job dispatch turns.

Schedule inspection exposes `overlapPolicy`, `lastSkippedAt` (intended occurrence),
`lastSkipRecordedAt`, `lastSkipReason` (`overlap_active`) and `lastSkipJobId`.
These are bounded latest-skip diagnostics, not a complete occurrence history or
a successful execution. `lastFiredAt` identifies actual job materialization and
does not advance on a skip.

Operators can inspect the read-only `GET /api/v1/agents/{runtimeID}/jobs?limit=1`
response's `queue` object (and the dashboard Jobs tab). It reports the limit,
observed count and `exact`/`at_least` relation without scanning an entire backlog.
`JobResult.Progress` contains the latest progress snapshot when one has been
reported. `MaxAttempts` is the contract's delivery-attempt cap including the
first attempt; `JobResult.AttemptLimit` is the current effective cap after any
platform-granted replacement delivery. Ordinary handler errors are terminal;
platform interruptions and `ErrJobEnqueueUnavailable` can receive another
delivery within the effective cap. `Cancel` requests cancellation of queued or
running work.

During a deployment transition, `Enqueue` and `EnqueueAt` can return a
`*JobEnqueueUnavailableError`. Test it with
`errors.Is(err, agentsdk.ErrJobEnqueueUnavailable)` and retry the enclosing
operation. A job handler that returns or wraps this error is reported as
retryable to Airlock and receives a replacement delivery even when its normal
attempt budget is exhausted; other handler errors remain terminal.

```go
id := uuid.NewString()
result, err := reports.Enqueue(ctx, id, ReportInput{AccountID: accountID})
result, err = reports.EnqueueAt(ctx, id, when, ReportInput{AccountID: accountID})
result, err = reports.Get(ctx, id)
err = reports.Cancel(ctx, id)
```

`EnqueueAt` sends a durable delayed enqueue. The SDK requires a nonzero time and
normalizes it to UTC microsecond precision. Never use an in-process timer; the
container can suspend.

Attach recurring cron declarations to the exact job version they execute. Cron
slugs are lowercase snake_case and unique across the agent. The input is encoded
and synced as static typed input. Changing behavior or schemas requires a new job
version and an updated cron declaration.

```go
reports.Cron(&agentsdk.JobCron[ReportInput]{
    Slug:        "daily_report",
    Schedule:    "0 9 * * *",
    Input:       ReportInput{AccountID: "daily"},
    Description: "Generate the daily report.",
})
```

## Operational data changes

Use jobs, not goose migrations or `OnStart`, for S3 moves, remote API backfills,
and other external data changes. Jobs keep startup bounded and expose durable
attempts, errors, cancellation, and progress in Airlock. External effects still
need domain-level idempotency because delivery is at least once.

For a rare operator-controlled change, expose an admin-only route or tool. Store
a maintenance row with its generated job ID, call `Enqueue` when no accepted job
exists, and use `Get` on later requests. A stable ID alone is not duplicate
suppression across requests because each request has distinct source-run
provenance. Persist completion and checkpoints in the maintenance row when
effects must remain deduplicated beyond Airlock's job retention.

Keep the application compatible with both old and new external layouts while
the job runs:

1. Expand: deploy readers and writers that tolerate both layouts.
2. Migrate: enqueue the versioned job and report progress as it works.
3. Contract: remove old-layout support in a later deployment after completion.

Do not use `OnStart` as the maintenance coordinator. It runs independently on
every replica, only when a process starts, and blocks readiness on failure. It
does not provide the durable single-owner state needed to close the gap between
recording an operation and enqueueing it. Use an explicit action with an
app-owned maintenance row; add a recurring reconciler only when unattended
initiation and recovery are actual requirements.
