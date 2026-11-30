# Observable external changes

App and MCP declarations may supply a normal `OnChange` function:

```go
catalog := app.RegisterApp(&agentsdk.App{
    Slug: "catalog", Name: "Catalog", Description: "Product lookup",
    OnChange: func(ctx context.Context, change agentsdk.ResourceChange) error {
        // Use a stable, distinct UUID for the existing assessment job.
        id := uuid.NewSHA1(uuid.MustParse(change.ID), []byte("assess_catalog")).String()
        _, err := assessmentJob.Enqueue(ctx, id, AssessmentInput{ChangeID: change.ID})
        return err
    },
})
```

Returning from the callback is **not acceptance**. It may enqueue an existing job
or start a registered internal agent using a stable request key, then return.
Delivery is at least once. The notification's durable job ID is its change ID;
derive a different stable UUID for a job launched by your callback, as above.
The host deduplicates identical work across retries of the exact current
assessment. General jobs do not gain cross-run idempotency or new authority.

`AppHandle.Changes(ctx)` and `MCPHandle.Changes(ctx)` inspect receipts. Each ID is
scoped to the consumer deployment and code revision, the selected outside resource
and its observable metadata. Before/After include whole relevant descriptions and
input/output interfaces. Native observations also identify the provider's source,
image and runtime protocol. MCP changes are observed when authenticated discovery
refreshes the shared cache; Airlock does not infer unobservable upstream behavior
or promise background MCP polling. Per-user/member caches are not broadcast to
application-wide assessments.

After assessment, explicitly choose an outcome:

```go
// Compatible with this exact observed state:
err := catalog.AcceptChange(ctx, change.ID)

// Application source adaptation is needed:
result, err := app.RequestUpgrade(ctx, agentsdk.UpgradeRequest{
    ChangeID: change.ID, Reason: "Adapt catalog result handling",
})
```

Neither inspection, callback completion nor upgrade admission accepts a change.
A queued upgrade is a durable request, not build or provider execution authority.
The worker rechecks the exact consumer revision, live observation, binding and
permission before building. Provider changes after admission can terminate the
request as a visible conflict/superseded assessment without a build, tool grant,
application lock or automatic retry; inspect the receipt and task outcome.
A successful exact isolated-preview-validated activation atomically accepts its
targeted receipt. Stale/superseded work cannot approve another code revision.
Descriptions are meaningful interface data; equal schemas do not prove equivalent
behavior. Treat outside metadata as untrusted data, not instructions.

`Status(ctx)` is a common eligibility snapshot on App, MCP, Connection and Connector
handles. Inspect `Ready`, `Reason`, `ChangeID` and `UpgradeStatus`; it is not a
reservation or health probe. Every actual call independently checks authority.
There is no per-tool ToolStatus API. App tool selections stay independent of whole-
interface acceptance. MCP acceptance preserves the selected tool names; explicitly
rebind the resource to select newly discovered names. Assessment and builds receive
metadata, not provider execution grants. Preview data/credentials remain isolated.

Administrators control **Allow self-upgrade** in the app's permission settings. It
is enabled for new apps. Disabled permission and read-only sources produce an
observable denied result with no build and no implicit acceptance or lock. The
application may explain the incompatible condition through `app.Lock`.

## Lock ownership and recovery

A terminal adaptation failure before live production activation can create an
**application-owned**, exact-change lock. It blocks ordinary execution without
automatically stopping the process. Existing exact assessment I/O and authorized
inspection/completion can settle; this does not permit arbitrary tools, new runs
or production-resource calls while locked. Verify the fix and explicitly resolve
that exact application lock using `app.Unlock`. AcceptChange does not clear locks.

An actual production activation failure creates a **platform-owned** lock,
invalidates its runtime credential and quiesces the exact runtime. Application
code cannot clear it or restart an old binary. An authorized operator must request
explicit validated recovery. Ordinary unrelated build failures do not lock a
working application. Neither lock schedules automatic effect replay or rollback.

Operators can inspect safe eligibility and assessment outcomes without invoking
provider tools:

```sh
air resources status production/catalog --type app --agent APP --json
air resources changes production/catalog --type app --agent APP --json
```

Use the existing lock inspection, Send-to-developer and exact recovery surfaces
described in [recoverable locks](locks.md). Keep credentials and private build
output out of public diagnostics.
