# Native application dependencies

Web, bridge, and global MCP conversations expose registered tools in `run_js` as
`apps.<alias>.tools.<name>(input)` after app discovery, with no bare `tools`
global. Airlock publishes their schemas during inspection and validates inputs.
Application-owned task agents are separate model loops with definition-private
`tools.<name>` bindings inside synchronous `run_js` calls. Native dependency
slots below use the same catalog machinery with consumer-local identities.

`RegisterApp` declares a consumer-local native application slot:

```go
provider := app.RegisterApp(&agentsdk.App{
    Slug: "catalog",
    Name: "Catalog",
    Description: "Look up product information in the bound catalog application.",
})
```

The declaration contains no provider UUID, credential, duplicate tool schema or
manual contract identifier. An administrator of both applications selects the
exact provider deployment and provider access. User access
is the default; administrator access is an explicit binding selection.
`RequiredAccess: agentsdk.AccessAdmin` declares a requirement, not a grant.

Consent belongs to the applications, not the creator's account. Current
administrators of either application can revoke it. All provider tools permitted
by the binding access are eligible, including new tools after whole-contract
assessment; internal and higher-access tools are excluded. A private provider preview cannot be exposed through a
published consumer; preview privacy remains independent of logical-app admin.

## Native calls and task agents

```go
result, err := provider.CallTool(ctx, "lookup", map[string]any{"query": "book"})
```

`CallTool` returns the native `tool.Result` and Go error, preserving output,
metadata and attachments even on native tool failure. It does not return an MCP
content envelope. Admission denial returns no provider output. Failed and
unknown-effect calls are never automatically retried.

Async tools retain the existing `job:UUID` handle and provider-owned durable job.
Use `app.GetTask(ctx, handle)` or `app.WaitTask(ctx, handle, timeout)` to read its
native `TaskInfo` snapshot and eventual raw JSON output, and
`app.CancelTask(ctx, handle)` to request cancellation. Wait is bounded to 30
seconds; cancelling observation does not cancel the work. Access is checked as
the application caller, not as its owner or human initiator. A handle cannot
read, list or cancel unrelated provider jobs. These methods reuse the existing
job lifecycle and native job snapshot; no provider job contract is duplicated.

Stored results use the accepted job's immutable output schema. Reading them does
not dispatch provider work or require the foreground caller to remain running.
Runtime rebuilds do not erase application ownership. Consent revocation denies
future consumer result access without implicitly cancelling accepted execution;
explicit cancellation retains the existing job lifecycle semantics. File outputs
are copied by immutable content identity into consumer-owned scratch storage;
concurrent observations reuse the same persisted copy, never provider namespace
access.

## Target configuration and CLI

Settings lists native dependency slots and incoming application consent. Select
an exact provider deployment and user or administrator tool
access. Provider administrators can revoke incoming consent without gaining
access to private consumer details. Configuration writes use the ordinary target
source fences and advance the consuming deployment's config revision.

```sh
air resources candidates preview/catalog --type app
air resources bind preview/catalog --type app --provider-runtime UUID
air resources bindings --target production
air resources unbind production/catalog --type app --binding CONSENT_UUID
```

`--access admin` is an explicit elevated tool selection, not provider management
membership. `--binding` revokes exact incoming or outgoing consent on a target
participating in it. SDK code declarations and candidate discovery never create
grants. Production changes from a developer execution remain subject to the
existing approved-candidate configuration flow.

Task definitions select handles explicitly with `AgentDefinition.Apps`, just as
they select `MCPs`. Handles must belong to the same app. Selection participates in
the immutable definition hash. Restricted parents cannot give children app slots
outside their own selection. Built-in chat receives the registered app slots;
private task definitions receive only their declared slots.

The host catalog uses provider native descriptions, input/output schemas and
examples verbatim. Presentations use `apps.<slot>.tools.<tool>` in JavaScript and
bounded direct-tool names. Canonical dependency identities are scoped to the
consumer declaration, not a bare provider UUID. Provider dependencies, platform
operations and private task tools are not recursively re-exported.

## Caller attribution and eligibility

Provider execution acts as the consuming application. Use
`agentsdk.CallerFromContext(ctx).Application()` for its typed identity. Its owner
or binding creator is never substituted as `Caller.User()`. Human attribution,
when present, is separate in `Caller.Initiator()`. Scheduled application work
does not manufacture a human initiator. Binding access applies only to accessible native
tools; it is not provider membership or permission to invoke management APIs.

`AppHandle.Status(ctx)` returns a `ResourceStatus` eligibility snapshot. It is not
a health probe, reservation or acceptance of a changed provider interface. Every
dispatch independently checks live consent, provider selection, interface and
runtime eligibility. Infrastructure lookup errors remain errors. Runtime
cutover cannot reroute an admitted call or authorize replay of unknown effects.

Producer contracts include accessible tool schemas/descriptions and applicable
`Config.ToolUsage` entries, in declaration order. Guidance access matches exactly;
tool access is hierarchical. App Description is discovery metadata and does not
enter that contract. Inaccessible guidance is absent from consumer inspection and
assessment payloads. ToolUsage is inspection help, not system-prompt injection.

This execution contract requires `airlock.app-runtime.v5`. Host and app runtimes
must use the same exact protocol; SDK semantic version alone is not a protocol
negotiation mechanism. Rebuild app runtimes with the matching SDK when changing
the required runtime protocol.
