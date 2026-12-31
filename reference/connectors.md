# Connectors

Connectors are pure-Go child programs supervised by `airlock-host`. A connector
exposes a fixed contract of typed commands and confined local directories. The
host owns enrollment, the Airlock credential, control-plane HTTP, installation,
updates, rollback, process supervision, and local access policy. A connector
binary never connects to Airlock directly and has no standalone service mode.

## Protocol identities

`protocol.HostProtocolVersion` is 2 for host enrollment, synchronization and
management with exact-attempt cancellation. `protocol.ChildProtocolVersion` is 2
for connector-child initialization and readiness over framed stdin/stdout.
The host WSS identity is `airlock.host.v2`; application runtime is
`airlock.app-runtime.v5`. These identities describe independent contracts.

Connector manifests use protocol major 2 and feature `hosted-child-v2`.
Hosts and children require initialization/readiness version 2. Management and
child versions are independent contracts even when their numeric values match.

## Repository layout

Each immediate child of `connectors/` is a `main` package:

```text
connectors/transmission/main.go
torrentcontract/contract.go
torrent/service.go
```

Keep shared definitions in a non-`main` package so the agent and connector use
the same Go values. `airlock build` discovers immediate children, inspects
each native manifest, and cross-compiles every declared target with
`CGO_ENABLED=0`.

## Shared contract

Contract IDs are explicit reverse-domain identifiers. Generic package functions
define commands because Go does not support generic methods:

```go
package torrentcontract

import "github.com/airlockrun/agentsdk/connector"

var Contract = connector.DefineContract("com.example.media.transmission")

type AddInput struct { Magnet string `json:"magnet"` }
type Torrent struct { ID string `json:"id"` }

var Add = connector.DefineCommand[AddInput, Torrent](Contract, "add_torrent", connector.CommandOptions{
    Revision: 1,
    Description: "Add a magnet to Transmission.",
})

var Completed = connector.DefineDirectory(Contract, "completed", connector.DirectoryOptions{
    Revision: 1,
    Description: "Completed torrent files.",
    Read: true,
    List: true,
})
```

Schemas are reflected deterministically from JSON-tagged Go types. Structural
schema hashes, revisions, command mode, contract ID, and directory access are
matched exactly. Change a revision when structure or semantics are incompatible.
Descriptions do not affect schema hashes.

Contract types reject custom JSON/text marshalers, anonymous or conflicting
fields, `json:",string"`, interfaces, `[]byte`, `json.RawMessage`, and
architecture-sized integers. Use fixed-width integers and transfer bytes through
connector directories.

## Agent declaration

```go
host := agent.RegisterConnector(&agentsdk.Connector{
    Slug: "torrent_host",
    Description: "Torrent server used for downloads.",
    Requires: connector.Require(torrentcontract.Add, torrentcontract.Completed),
})

request, err := connector.NewRequest(ctx)
if err != nil { return err }
result, err := agentsdk.CallConnector(ctx, host, request, torrentcontract.Add,
    torrentcontract.AddInput{Magnet: magnet})
```

Use `StartConnectorJob` for job-mode commands. Multi-target needs may use
`StartConnectorOrchestration`; Airlock persists and coordinates parallel,
serial, rolling, canary, and quorum execution.

Every admission carries request lifetime contract 2, a UUIDv7 request ID, and its
original absolute `requestDeadline`, at most 30 seconds after the UUID timestamp.
A UUID timestamp may be up to five seconds ahead of the admission host's clock;
this allowance never extends the original deadline or the UUID-relative TTL.
Keep the ID, deadline and input unchanged across retries. `connector.NewRequest`
bounds admission by both that lifetime and the caller context. `StartConnectorJob`
requires `ConnectorJobOptions{Request: request, Deadline: executionDeadline}`;
the committed Airlock task record is the durable acceptance boundary. Execution
and task observation have independent lifetimes. A wait timeout does not cancel
the task. Timeouts and cancellation can leave side effects and an unknown outcome.

Command and orchestration bodies include `requestContractVersion: 2`, `requestId`
and `requestDeadline`. Directory requests supply `Airlock-Request-Contract-Version`,
`Airlock-Request-ID` and `Airlock-Request-Deadline` (RFC3339Nano) headers. Job-mode
`deadline` is the separate absolute execution deadline. Unary delivery uses the
original admission expiry. A retry never refreshes either deadline.

A multi-target need can bind a target group containing several installations,
including installations on different hosts; each installation is reserved to one need.

Directory methods are `List`, `Stat`, `Read`, `Write`, `Delete`, `Move`,
`Import`, and `Export`. `Import`/`Export` require `ConnectorJobOptions` and return
typed `ConnectorJobHandle` values after durable admission. Their preparation,
transfer and finalization use the separate execution deadline, not the admission
TTL. Export task success contains finalized application `FileInfo`; import success
contains `DirectoryEntry`. Transfers use narrow Airlock transfer grants.
Persist `handle.ID()` and restore with `OpenImportTask`/`OpenExportTask` after a
process restart; restoring observation does not need an unexpired admission ID.
The child accepts only HTTPS origins supplied by the host during initialization
and rejects cross-origin redirects.

Transfer POSTs use `Airlock-Execution-Deadline` (RFC3339Nano) in addition to the
request identity headers and return 202 with `jobId`/`status`. Observe/cancel through
`GET`/`DELETE /api/agent/connectors/{need}/directories/{directory}/transfers/{jobId}`.
Observation uses `wire.ConnectorJobInfo` and exposes success only with finalized
typed output. Child import/export deliveries require `mode: "job"`.

The export child request contains `path`, `partSize` and `grant`. The absolute
HTTPS `grant.url` ends in `/api/hosts/v1/connector-exports/{jobID}/parts/`
and has no credentials, query or fragment. Append the decimal part number
without padding and PUT from 1, sending the sole grant header
`X-Airlock-Upload-Token`. Keep at most two consecutive PUTs outstanding. Start
the next only after the transport consumes the preceding body, and advance
progress in order after complete successful responses. Cancel both on failure.
Check the file against `grant.maximumSize` and the
10,000-part limit before uploading. Parts are at most 16 MiB. Empty files need
no PUT. The child returns only `size` and the lowercase hex `sha256` of the
whole file; Airlock tracks receipts. Imports support presigned URL queries.
`LocalDirectoryOptions.MaxWriteBytes` defaults to 64 GiB for writes and imports.

For `LocalDirectory` exports, poll `handle.Get(ctx)` and read `info.Progress`
when non-nil and `Phase == "uploading"`. `Completed` is the cumulative number of
bytes acknowledged by successful part PUTs in this attempt; `Total` is the file
size. Replace the displayed count rather than adding samples. The first sample
is zero (the only sample for an empty file). Large uploads coalesce intermediate
updates. Zero counts may be omitted in JSON. `History` contains ordered samples.
Even `Completed == Total` still requires checksum verification and finalization:
use job success and the finalized `FileInfo` to mark the export complete.

## Connector child

```go
func main() {
    if err := newConnector().Run(); err != nil { log.Fatal(err) }
}

func newConnector() *connector.Runtime {
    settings := connector.DefineSettings[Settings]()
    runtime := connector.New(connector.Config{
        Kind: "transmission",
        Contract: torrentcontract.Contract,
        Name: "Transmission Connector",
        Description: "Controls local Transmission and exposes completed files.",
        ArtifactVersion: "1.0.0",
        Targets: []string{
            connector.PlatformLinuxAMD64, connector.PlatformLinuxARM64,
            connector.PlatformDarwinAMD64, connector.PlatformDarwinARM64,
            connector.PlatformWindowsAMD64, connector.PlatformWindowsARM64,
        },
        Settings: settings,
        SelfTest: func(ctx context.Context) error {
            configured := settings.Get()
            return testTransmission(ctx, &configured)
        },
    })
    runtime.OnStart("transmission", func(ctx context.Context) error {
        return startTransmissionClient(ctx, settings.Get())
    })
    torrentcontract.Add.Handle(runtime, addTorrent)
    torrentcontract.Completed.Handle(runtime, connector.BoundLocalDirectory(
        settings.Directory(func(value *Settings) *string { return &value.CompletedDir }),
    ))
    return runtime
}
```

`connector.New` is definition-only. `Settings.Get` fails during definition and
returns the host-supplied snapshot while runtime execution is active. Settings
are strict JSON: unknown fields, missing required values, invalid typed values,
and failed validation reject readiness. Defaults declared in connector tags are
applied before validation.

Supported setting kinds are `string`, `secret`, `bool`, `integer`, `duration`,
`url`, `file`, `directory`, and `enum`. Options are `required`, `default=`,
`enum=a|b`, `name=`, and `description=`. Secrets use `connector.Secret` and do
not appear in manifests. Settings are flat exported struct fields and cannot use
custom JSON/text marshalers or JSON tag options. Published setting descriptors
carry both the canonical setting name and the exact JSON field name so management
clients can generate typed configuration forms.

`Runtime.OnStart` executes in registration order after settings and directory
roots are bound. Its context is canceled when the host stops the child. Use it
for process-local clients and goroutines.

## Host protocol

Normal execution uses stdin and stdout exclusively for host protocol frames.
Each frame is a 4-byte big-endian length followed by strict JSON and is bounded
to 8 MiB. Logs go to stderr. The host sends initialization, settings, jobs, and
cancellations; the child sends readiness, progress events, and completions.
Initialization supplies the installation ID, private child state directory,
settings, and approved storage origins.

The child validates exact operation descriptors, deadlines, payload limits, and
cancellation. Every delivery requires `requestContractVersion: 2` and an immutable
execution deadline. Every command and directory operation retains a replay record,
bound to its input, descriptor and deadline. Short requests use `requests-v2/`;
long tasks use `tasks-v2/`. Each journal is bounded to 4096 records and 256 MiB,
including reserved output space. Records are reclaimable after execution expiry
plus one minute, but a lock-held handler is never reclaimed. Expired deliveries
cannot execute after cleanup. A crash leaves an explicit indeterminate outcome;
an unlocked indeterminate record is also reclaimable after the deadline fence.
Reclaiming it does not assert that physical side effects are absent.
The host retains contract-1 task records for observation/reconciliation and does
not deliver them as contract 2. Child `jobs/` journals are preserved untouched.

The binary also accepts `manifest`, `version`, and `validate` for local
inspection. `run` or no argument starts hosted-child transport. Enrollment,
configuration persistence, service installation, start/stop, upgrade, rollback,
and Airlock polling are not connector commands.

## Testing

Use `connectortest.New(t, newConnector)` to invoke the exact definition factory
and validate its frozen manifest:

```go
func TestConnectorDefinition(t *testing.T) {
    env := connectortest.New(t, newConnector)
    if env.Manifest.Interface.Kind != "transmission" { t.Fatal("wrong connector") }
}
```

`connector.LocalDirectory` uses `os.Root` containment, canonical relative paths,
bounded reads and listings, and same-root atomic replacement. Connector handlers
should use direct Go APIs or typed process arguments rather than interpolating
request values into a shell.

### Directory writes

`handle.Write(ctx, identity, directory, protocol.DirectoryWriteRequest{...})`
requires directory write access. Set `Path` and `Data`, then choose one mode:

| Options | Effect |
| --- | --- |
| None | Atomically create; fail if the destination exists. |
| `Overwrite: true` | Atomically create or replace the entire file. |
| `Offset: &position` | Write at the given `int64` byte position, preserving untouched bytes. Zero can create a file. Positions below zero or beyond EOF fail. |
| `Append: true` | Write at EOF, creating the file if missing. |

Create and replacement use POST on `/api/agent/connectors/{need}/directories/{directory}/write`.
Offset and append use PATCH on the same path and require an installed connector
advertising `directory-write-range-v1`. Never retry PATCH as POST. Each call
uses the `directory_write` job and JSON payload limit (`MaxJobPayloadBytes`,
including base64 and metadata). `MaxWriteBytes` bounds the resulting file size.

Offset and append update regular files in place. Readers can observe partial
changes, and an error, timeout or interruption may leave some or all bytes
written. Mutations through one local provider serialize; separate providers,
other processes and external filesystem changes are outside that guarantee.
Multiple calls do not form a transaction.

Retry only before the original deadline expires, using the same `connector.Request`
(ID and original deadline), need, directory, path, mode, offset and bytes. Reusing the ID with changed
content conflicts. An exact replay returns the recorded outcome; an interrupted
execution with an indeterminate record requires local reconciliation. A fresh
identity can append the same bytes again. Direct local provider calls have no
request journal.
