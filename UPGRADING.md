# Agent SDK upgrade instructions

This file contains consolidated source migrations for SDK target releases.
Airlock selects entries whose versions are greater than the application's source
SDK version and at most the target SDK version. The v0.8.1 entry describes the
complete final migration from earlier stable and prerelease SDKs. Apply only the
instructions relevant to the application's source. An application already on
v0.8.1 receives no instructions when rebuilding against v0.8.1.

**File reads (Airlock-first rollout; no app-source migration required).** Upgrade
every Airlock replica to support storage snapshot validation before deploying
apps built with this SDK. File opens, including range reads and cache hits,
require a validated content reference. Servers without this support cannot
serve reads to this SDK. The upgraded server accepts unconditional GETs from
older apps. See [file reads and caching](reference/files.md#file-reads-and-caching).

## v0.19.0

**Connector directory providers.** Replace direct calls to
`provider.Write(path, data, overwrite)` with
`provider.Write(protocol.DirectoryWriteRequest{Path: path, Data: data, Overwrite: overwrite})`.
Update matching interfaces and mocks. Use keyed fields in `DirectoryWriteRequest`
literals. App calls through `ConnectorHandle.Write` keep the same signature.
For offset and append writes, deploy PATCH-capable Airlock replicas and rebuild
and install the connector with this SDK. See [directory writes](reference/connectors.md#directory-writes).

## v0.18.0

**Go connection calls.** Replace `ConnectionHandle.Request` and
`ConnectionHandle.RequestStream` in application code, interfaces, and mocks.
Review every call, including `_, err := conn.Request(ctx, opts)` and calls
that discard both results. A mechanical rename to `Do` can leak bodies and
report failed mutations as successes.

- Use `agentsdk.RequestJSON[T](ctx, conn, opts)` for small JSON responses.
  It closes the body, returns `*agentsdk.ConnectionHTTPError` for upstream
  non-2xx, returns zero `T` for empty success, and caps success at 20 MiB.
- For raw bytes, streams, headers, or status-only operations, use
  `conn.Do(ctx, opts)`. Replace `*agentsdk.ConnectionResponse` with
  `*http.Response` and `resp.Headers` with `resp.Header`. Handle `err` first,
  then close `resp.Body` on every path and check `resp.StatusCode` before
  treating the operation as successful. Scope the close to each iteration
  in loops. Stream or bound reads according to the application's needs.

```go
func submit(ctx context.Context, conn *agentsdk.ConnectionHandle, opts agentsdk.RequestOpts) error {
    resp, err := conn.Do(ctx, opts)
    if err != nil {
        return err
    }
    defer resp.Body.Close()
    if resp.StatusCode < 200 || resp.StatusCode >= 300 {
        return fmt.Errorf("submit: HTTP %d", resp.StatusCode)
    }
    return nil
}
```

Move upstream error handling from `errors.As` to the status branch for `Do`.
Only identified upstream failures arrive as responses. Keep handling host
authorization with `agentsdk.IsAuthRequired`, host and unidentified failures
with `errors.As`, and deadlines with `errors.Is`. Editors updating apps should
review success and failure paths in wrappers and tests, including side effects
after a discarded result. See [connection errors](reference/integrations.md#go-connection-errors).

## v0.17.0

**App directories.** `RegisterDirectory` panics for `Development` and its
descendants. If your app registers one of these paths, choose an app-owned
top-level name and update the registration and all path references together.
Plan data transfer separately; changing the declaration does not move files.
The reserved first segment is case-sensitive. See [files](reference/files.md).

**Connector exports.** Deploy matching Airlock replicas together before enabling
rebuilt connectors. Allow two consecutive PUTs in flight, with one body sent at
a time. Wait for all acknowledgements before completion.

**Deployment tooling (no app-source migration required).** Upgrade the installed
`airlock` launcher and repository-pinned CLI with a compatible server. Preserve
dirty files and finish pending recovery with the recorded tool before switching.
Review `.gitignore` and root `.airlockignore` with `airlock deploy --dry-run --diff`;
new exclusions can delete deployed files. Update deployment scripts to supply a
single-line `-m` message and stop on stale source or unsupported capabilities.
Never automate replacement or retry uncertain submissions. See
[remote development](reference/remote-development.md#review-a-deployment).

## v0.16.0

For native MiniApp file downloads, rebuild with this SDK and Airlock v0.9.6,
include `@agentsdk.WebUI(agentsdk.WebUIOptions{})` once in each full-page layout,
and opt in with `data-airlock-download` on registered storage download links or
call `Airlock.downloadFile('/downloads/episode.mkv')` from a user action.
See [WebUI downloads](reference/html-ui.md#file-downloads) for permissions,
browser fallback and result handling.

Rebuild and redeploy directory export connectors with the matching Airlock
server. For custom child protocol integrations, remove `UploadPartGrant`,
`UploadedPart`, `DirectoryExportRequest.Parts` and `DirectoryExportResponse.Parts`
from your code. Read the absolute HTTPS parts base from `Grant.URL`, append
sequential decimal numbers starting at 1, and send the single
`X-Airlock-Upload-Token` grant header on each PUT. Return only `size` and
`sha256`; Airlock records part receipts. See [connector transfers](reference/connectors.md).

## v0.14.0

Host-management integrations require matching management protocol 3, schema-4
connectorhost and Airlock readers/writers. WSS remains `airlock.host.v2`; connector
child protocol remains V2. Custom lifecycle callers must send immutable installed
baselines and exact expected candidate manifests. Refresh and acknowledge actual
per-installation inventory before update/adoption; never infer its revision from
a global host counter. Failed selected transitions carry exact immutable inventory
revisions too; acknowledgment reconciles failure and is not setup success.

Use explicit `airlock connectors update ... --adopt` only for an unverified
installation, with the selected `--agent` and `--need`. Inspect matching CLI help
in the app workspace before use. Omitted update settings preserve host-current
settings at the fenced cutover. Contract matching does not guarantee data/settings
compatibility. Recovery is authorized diagnosis/repair followed by deliberate
digest-pinned `airlock-host connector start ID --sha256 EXPECTED` through the
running daemon, not automatic rollback or effect replay. Hold and process cleanup
evidence must be respected by custom management clients.

## v0.13.1

Review every recurring job's `OverlapPolicy`. Omission and `JobOverlapSkip`
select `skip`: cron consumes due occurrences without creating additional jobs
while that runtime's same handler name/version has queued or running work.
Set `OverlapPolicy: agentsdk.JobOverlapAllow` where each occurrence must enqueue
independently. The default applies to existing definitions as well as new ones;
accepted jobs remain intact. Manual admission, delivery retries, capacity
backpressure and attempt `MaxConcurrency` retain their contracts. The policy
does not cancel work or extend through detached connector tasks. Unknown
nonempty policy values fail validation. Deploy source changes through the normal
manifest upgrade path; no source edit is necessary to select the default.

## v0.13.0

Rebuild affected apps, connector binaries and Airlock together for connector
protocol major 2 / child protocol 2 and request lifetime contract 2. Keep retained
contract-1 task records and child `jobs/` journals for observation/reconciliation;
do not deliver those tasks as contract 2 or rewrite their request hashes.

Remove `connector.CommandOptions.Idempotent`. Every operation has the same
deadline-bound replay protection. Create `request, err := connector.NewRequest(ctx)`
and pass it explicitly after the handle to `CallConnector`, or after `ctx` to
directory methods. Reuse the same request for a retry, never regenerate its ID
or deadline. `StartConnectorJob` takes `agentsdk.ConnectorJobOptions{Request:
request, Deadline: executionDeadline}` instead of a UUID. Orchestration requests
require `RequestID`, `RequestDeadline`, and a separate execution `Deadline`.
Admission expires within 30 seconds; long execution does not extend admission.
Directory `Import`/`Export` also take `ConnectorJobOptions` and return typed
`ConnectorJobHandle` values; call `Wait`/`Get` separately. Export success contains
the finalized application `FileInfo`. Persist task IDs and restore observation
with `OpenImportTask`/`OpenExportTask` without re-admission. Large-transfer
preparation and execution are durable host work, not part of the 30-second
admission request.
Waiting timeout does not cancel a task. Cancellation and timeout do not roll back
side effects; an interrupted request can have an unknown outcome.

## v0.12.0

Replace app `AddInstruction(&agentsdk.Instruction{...})` registrations with ordered
`ToolUsage: []agentsdk.ToolUsage{{Access: []agentsdk.Access{agentsdk.AccessUser,
agentsdk.AccessAdmin}, Text: "..."}}` in `agentsdk.Config`. Move each fragment's
Text and Access unchanged, retaining order. Empty Access applies to all callers;
explicit Access values match exactly. ToolUsage is tool inspection guidance, not
system-prompt injection. Keep task-agent `AgentDefinition.Instructions` unchanged.
Description is UI/discovery metadata, not producer contract assessment content.

Native dependency consent selects a concrete provider deployment and access,
without tool names. Remove `--tools` from native `air resources bind` invocations
and `tools` from app candidate selections. All permitted native tools at the bound
access are eligible after whole-contract assessment. Internal tools remain private.
Rebuild host and apps together for exact runtime protocol v5; v4 images cannot
sync with this host. Stored app guidance preserves its text, access and order.

Applications using observable dependency adaptation can attach ordinary `OnChange`
functions to App/MCP declarations. Callback return does not accept compatibility.
Inspect whole metadata through `Changes` and target the exact receipt with
`AcceptChange`, or use application-wide `Agent.RequestUpgrade` with `ChangeID` and
`Reason`. Use stable job/agent request keys for asynchronous assessment. See
[external changes](reference/changes.md) for scope, permission, selected-tool
independence and practical application/platform lock recovery. These APIs are
additive; adopting the lifecycle requires application source changes.

## v0.11.0

Use `resources list` for global connector/resource discovery and `resources list preview`
for app slots. Replace connector inventory automation with `resources inspect /NAME`
or `/UUID`; inspect a slot with `resources inspect preview/SLOT` and find compatible
selections with `resources candidates preview/SLOT --type connector`.
`connectors` exposes install, update and installation-specific inspect diagnostics,
not a list command. Updates change installed executable/settings, not app-local bindings;
binding/use does not grant management or transfer the installation's management app/need.
A multi-target need can bind a target group containing several installations;
each installation is reserved to one need.
Hosted install/update retains exact-host human confirmation in the developer
conversation; handle `approval_required` (77) without replaying the whole shell.

CLI automation uses the CLI-owned `schemaVersion: 1` result envelope. Read
command data under `data`, admitted operation identities under `operation`,
selected coordinates under `context`, and failures under `error`. Parse one
document from stdout even when the process exits nonzero; diagnostics and local
build/test subprocess output use stderr. See [the CLI contract](reference/cli-output.md).
`status --json` exposes `data.deployment`; build observations expose `data.build`
or `data.builds`. Follow `guidance[].executable` and `guidance[].args` directly,
without shell interpolation or automatic mutation replay.

Use `deploy status --wait --timeout 10m` for bounded build observation.
Use `status --wait --timeout 10m` for admitted-update and runtime readiness.
`--watch` is not a CLI flag. `status` is runtime status, not build status.
Put subcommands immediately after their parent. Use `./list` and `./status`
for deployment directories, and `./status` or `./cancel` for local test directories.
Only the flags advertised by that command's help are accepted; inapplicable
flags are errors rather than ignored inputs. Value flags accept `--flag=value`;
boolean switches take no value. Read decoded tool output at `data.result` and
its run identity at `data.runId`; do not parse a CLI `resultJson` string.
Use `inspect` for deployment identities and source/image provenance.
Snapshot reads of failed builds or remote test runs succeed and expose their
recorded status in `data`. Waiting for failed work exits nonzero; cancellation
acknowledgment is not rollback. Check command outcome and nested operation state
separately in automation.
Accepted operation admission/identities survive later observation authorization
failures (`observation_permission_denied` or `observation_authentication_required`).
Do not treat those errors as permission to resubmit. Structured help includes
option descriptions, defaults and required/conditional requirements. Local help
guidance uses a module-owned Go tool launcher or a verified persistent executable;
when neither is available, no executable help action is supplied.
HTTP/log commands retain raw default stdout; their `--json` data explicitly
declares UTF-8 or base64 body encoding. This changes the CLI interface, not the
public Go method signatures. The CLI/host SDK compatibility check remains in force.

## v0.10.0

Model-backed Sol web search uses `websearch.NewModelClient(backend, model)` for
the `openai`, `gemini`, `grok` and `kimi` backends. Construct the model through
the normal provider factory with the required credentials, configured endpoint
and HTTP client. `websearch.DefaultModel(backend)` supplies the search model ID
when an application does not choose one. This applies to every model-backed
`websearch.NewClient` call, including calls without an explicit model field.

Use `websearch.NewClient(websearch.Options{Provider: backend, APIKey: key,
BaseURL: baseURL, HTTPClient: client})` only for direct `brave`, `perplexity` and
`deepseek` search. Remove `websearch.Options.Model`; the model belongs in
`NewModelClient`. DeepSeek API roots include `/v1`.

Standalone `tools.WebSearch(providerID, opts)` accepts `provider.Options` from
`github.com/airlockrun/sol/provider`, including `APIKey`, `BaseURL` and
`HTTPClient`, rather than an API-key string.

`Agent.WebSearch` retains its signature and carries admitted execution receipts
for application background work. Rebuild applications with this SDK when using
the host's admitted search endpoint. An SDK change triggers the host's normal
application rebuild process; publication does not prove running-app adoption.

Provider factories honor the host-supplied HTTP client for ordinary generation
and model-backed search. Configure a policy-compatible provider endpoint: host
public-URL restrictions can reject loopback URLs. Do not bypass the injected
client to reach a restricted endpoint.

## v0.9.0

Use Go 1.26.11 or later to build the SDK and scaffolded applications.

Host-management integrations use `connector/protocol.HostProtocolVersion = 2`
and the exact-attempt `HostWorkManagementCancel` work kind. Rebuild and reconnect
enrolled connector hosts with the compatible SDK before admitting management
work on a server requiring protocol 2. Host WSS uses `airlock.host.v2`;
application runtime identity is `airlock.app-runtime.v4`.

Use `connector/protocol.ChildProtocolVersion = 1` in custom connector-child
initialization/readiness integrations. `HostProtocolVersion` is exclusively the
host-management version. Connector binaries using child handshake 1 are compatible
with this host and require no rebuild for the management upgrade. Child framing,
connector manifest protocol major and application runtime identity are independent
of the host-management version.

Management cancellation targets the exact job ID and attempt token. Interrupted
operations can have physical effects; cancellation is not rollback and does not
authorize automatic replay. Inspect unknown outcomes before issuing fresh work.

## v0.8.3

Applications using microphone, camera, geolocation, display capture, fullscreen,
or clipboard writes declare the required features in `agentsdk.Config.Capabilities`
using `agentsdk.Capabilities`. Set only the features the application needs.
Declarations establish eligibility, not browser permission; retain user gestures,
consent and denial handling. A host supporting the flat `capabilities` manifest
extension under `airlock.app-runtime.v4` is required. Rebuild the application
with the compatible host SDK. See [`reference/html-ui.md`](reference/html-ui.md).

Resource selections with server-reported compatibility differences require the
exact acknowledgment fingerprint. CLI scripts use `air resources candidates`
to inspect choices, then `air resources bind ... --acknowledge FINGERPRINT`, or
candidate `--bind [type:]slot=UUID@FINGERPRINT`. Native callers set
`wire.CandidateSelection.AcknowledgedFingerprint` to that reported value. Do not
invent fingerprints or acknowledge a changed resource without inspection. See
[`reference/integrations.md`](reference/integrations.md).

## v0.8.1

Environment handles read an immutable process-start configuration snapshot.
Remove calls to `EnvVarHandle.Refresh()`; save configuration through Airlock and
explicitly restart the target to apply it. Rebuild apps and the host together:
manifests require `envConfigProtocol: airlock.env-config.v1` under
`airlock.app-runtime.v4`. `Agent.Start` requires the host-provided snapshot for
declared environment slots before startup hooks run. See
[`reference/environment.md`](reference/environment.md).

Use the unified `airlock resources` CLI in scripts and developer instructions.
Global resource addresses are `/name` or `/UUID`; app bindings use `target/slot`.
Use `resources list [target]`, `resources inspect ADDRESS`, `resources request
ADDRESS --path /path`, `resources mcp-tools ADDRESS`, `resources mcp-call ADDRESS
--tool NAME --data JSON`, and `resources mcp-probe URL`. Remove invocations of
the top-level `integrations`, `connection`, and `mcp` command families. Bind with
`resources bind preview/slot --resource /name`, adding `--type` for ambiguous
slot types. Bare resource selectors are not accepted. Production app-slot calls
retain host approval gates; production configuration uses the approved immutable
candidate rather than a production execution grant.

Generic SQL is not a runtime capability. Remove `agentsdk.CapabilityQueryDB`
from capability policies. Database work belongs in explicit typed app-owned Go
tools using `Agent.DB()`; task agents can declare those private tools. Runtime
scripts use those tools rather than `air.queryDB` or `apps.<alias>.db.query`.

App identity uses `agentsdk.Config.Icon` with one domain-specific emoji, for
example `Icon: "🎧"`. Update `Config` literals that specify `Emoji` to use
`Icon`, retaining the chosen value. Canonical SDK manifests use JSON `icon`.
Image URLs and icon-library names are not supported. Empty icon declarations
preserve the stored app icon. SDK and host must be rebuilt together.

Remove `Tool` fields from `agentsdk.Route` declarations. Share application logic
explicitly between HTTP handlers and registered tools; their access policies are
independent. Set `Logging: agentsdk.LoggingNormal` on sensitive GET/HEAD reads and
exports (corporate secrets, personal data, privileged downloads). Method-default
logging is Off for GET/HEAD and Normal for other methods. Polling and static
assets use Off. Do not implement mutations through GET.

Applications require `airlock.app-runtime.v4` and a matching host rebuild.
Route run-required SDK APIs preserve the host-admitted human or anonymous caller.
Caller reads perform no I/O. Handlers must honor the absolute 30-minute ingress
deadline; durable work belongs in registered jobs. Route metadata never implies
permission to invoke a tool. See `reference/html-ui.md`.

### Long-running tools and application tests

Sol provider attempts have a 15-minute wall ceiling and five-minute meaningful
progress inactivity ceiling. Each tool has a fresh ten-minute ceiling, subject
to shorter operation-specific, caller and task deadlines. Convert long tools to
`RegisterAsyncTool` with an explicit typed `Job` policy. Return the accepted
`AsyncTask` promptly; observe completion with host task controls/subscriptions.
Synchronous handlers must honor cancellation. Cancellation does not roll back
effects; inspect unknown outcomes before retrying. See `reference/jobs.md`.

Application tests use deterministic domain/handler/model fixtures locally and
real Airlock previews for integration. Remove imports of the SDK `localruntime`
and root `agenttest` packages. The SDK exports no local host, Env/New/NewWithOptions,
RunAgent, persistent FileStorage, local model-account selectors or local app
launcher. There are no compatibility aliases or local-state data converters.

Direct caller fixtures use `agentsdk/testutil.WithCaller(ctx, wire.Caller{...})`;
models use explicitly injected `goai/testutil.MockModel`. Offline composition
checks `newAgent().Manifest()`. Put runtime/migration/storage/agent tests behind
`//go:build airlockintegration`; `remote.TestClientFromEnvironment()` uses the
real runner's scoped opaque capability and exact source/runtime coordinates.
Do not copy laptop login/provider/DB credentials into a test runner.

Use `goai/testutil.NewMockModel(testutil.MockConfig{ID: ..., ...})` for streaming
model tests. Configure Text, ToolCalls and Usage in MockResponse, or set Events
for a precise event sequence. Responses supplies a sequence, Default answers
unmatched requests, and Rules selects responses by LastUserText or Match.
Handle the constructor error. Read captured call options through Requests();
Configure changes response behavior while retaining the model's ID.
MockConfig.Stream supplies custom request-boundary streaming behavior. Inject
the model directly into domain services; live evaluations use explicit remote
suites with host-authorized models and budgets. See
`/libs/agentsdk/reference/testing.md`.

`air preview` creates or updates the saved preview per app/remote. General app
commands default to production; `--target preview` requires a saved reference.
Inside a real hosted development workspace, the injected preview is the default.
Candidate `--bind [type:]slot=UUID` and `--fixture slot=name` are atomic source
admission plans, applied by the host at cutover, not live-binding PUTs.
`air test --remote NAME --target preview --revision UUID --suite integration
--wait` executes that candidate's packaged real-host suite. All fixture files are
in the whole source candidate. Platform PG/Deno/image verification is explicitly
selected with `airlockplatformintegration`, outside default SDK unit testing.

### Task submissions and review

Use the model-facing `submit` control in task instructions and mock tool calls.
Its output branch is `{kind:"output",output:<typed result>,artifacts:[{path:"..."}]}`;
artifacts are optional and may include expected `sha256` or `contentId` assertions.
Its question branch is `{kind:"needs_input",question:"..."}`. Inspect reply kind
after completed status; a submitted output is a draft until accepted.

Optional `AgentDefinition.Review` declares a typed `AgentReview[In, Out]` with
positive Version, Timeout (whole milliseconds), MaxAttempts, MaxConcurrency,
nonnegative MaxCorrections and Handler. Return `Accept()`, `Fail(reason)` or
`Continue(feedback)`; nonempty feedback is bounded to 4096 bytes. Use the supplied
`AgentReviewContext.Open(ctx, artifact)` for pinned artifact bytes and the matching
callback context for `handle.Input(ctx)`. Deduplicate reviewer external effects by
submission ID because delivery is at least once.

Handle `AgentRunSubmitted` and `AgentRunReviewing` as nonterminal. Automatic
correction retains the same run ID and cumulative reasoning budget. Public
Continue addresses a completed session and starts a new run. Reviewed
definition/submission integration uses the real host controller; pure engine,
checkpoint and review validation uses deterministic runtime unit tests.

Hosts must support checkpoint version 2 and atomically commit submission,
artifact pins, transcript and bound review scheduling in SaveCheckpoint.
Controller.Complete performs validation only. Result.Submitted marks Reply as a
draft. Persisted version 1 completed journals retain their recorded replies;
in-flight version 1 journals require draining or explicit termination before
cutover. Deploy compatible SDK/host binaries together and retain exact admitted
executable identity throughout review/correction; declaration hashes alone do
not identify callback code. See `/libs/agentsdk/reference/agents.md`.

### Storage declarations

Declare every app-storage prefix used by native Go code with
`RegisterDirectory`. Use `AccessInternal` for private native-only paths, and
preserve the appropriate human access policies and `Scope` for paths exposed to
users or untrusted callers. Native methods such as `WriteFile`, `OpenFile`,
`ListDir`, `CopyFile`, `ShareFileURL`, `SyncUp`, and `SyncDown` reject paths that
do not belong to a registered directory.

Do not register a broad synthetic prefix to cover unrelated paths. Declare the
actual storage roots so the catalog, Files visibility, and longest-prefix nested
directory policy remain consistent.

### HTMX 4

Update applications that use htmx from htmx 2 to the bundled htmx 4 core asset.
Applications without htmx usage require no source changes, but still verify the
application with the normal generated-code, test, and build checks.

Read `/libs/agentsdk/reference/html-ui.md`, then read the version-matched
`.airlock/toolchain/skills/htmx/SKILL.md` and
`.airlock/toolchain/skills/htmx/reference/htmx-upgrade-from-htmx2.md` before
editing. Inspect all `hx-*` and `data-hx-*` attributes, htmx event listeners,
JavaScript API calls, and server-side `HX-*` header handling. Use the bundled
`agentsdk.Assets.HTMX` URL rather than a htmx 2 asset or an extension bundle.

Apply the attribute renames in this order: first replace htmx 2 `hx-disable`
with `hx-ignore`, then replace `hx-disabled-elt` with htmx 4 `hx-disable`.
Add explicit `:inherited` modifiers only where descendants rely on a parent's
attribute. Convert event names to colon-separated htmx 4 names and update event
handlers to use request and response state under `event.detail.ctx`. Review
error responses because htmx 4 swaps HTTP error bodies by default; use
`hx-status`, `hx-swap="none"`, or `htmx.config.noSwap` where an error must not
replace its target.

Preserve the generated authentication behavior: 401 remains a no-swap status,
and the `htmx:response:error` handler reads
`event.detail.ctx.response.status` and reloads the page so Airlock can enter the
authentication relay. Preserve application routes, styling, data contracts,
and unrelated behavior.
