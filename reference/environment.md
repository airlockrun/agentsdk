# Application environment configuration

`RegisterEnvVar` declares a target-local ordinary value or write-only secret.
`EnvVarHandle.Get(ctx)` reads the immutable configuration supplied when the
process starts; it does not fetch configuration or refresh it dynamically.
Startup hooks and later calls see the same snapshot. An explicitly configured
empty string overrides a declared default. An unset slot uses its declaration's
default, or an empty string. `Pattern` validates that effective value; a pattern
rejecting an empty string declares a nonempty requirement. Secrets cannot declare
defaults and join the SDK redact set before startup hooks execute.

Manifest inspection and the explicit validation, down-to and up-only migration
modes do not load runtime environment snapshots. Migration-only processes exit
before host synchronization and startup hooks. Environment handles are unavailable
there; migration validation must not depend on live configuration or secrets.

Use the existing Preview or Production settings pane to set, rotate or clear
declared slots. Saving never restarts a runtime. A running target displays
**Configuration changed—restart required** until its explicit restart produces a
ready replacement with the desired revision. Stopped targets use saved values on
their next start. An edit during startup remains pending; unsuccessful startup
does not advance the applied revision.

`airlock env list` includes declared secrets as set/unset metadata only.
`env get` reads ordinary values only; `env set` accepts declared non-secret values
only. `airlock env configure SLUG` returns a server-generated action link for
human entry in the existing editor, including laptop and named targets. Do not
put secrets in command arguments, stdin, files or JSON payloads. Missing secret
classification is an error, not permission to write. `env clear` explicitly
clears a configured slot without accepting a value. `airlock status --json` exposes
desired/applied environment revisions and configuration state without values.
Hosted production mutations retain the server's operation-approval gates.
Developer execution origins cannot write secret values through alternate HTTP
clients either. Ordinary authorized human API/UI writes retain their app gates.

The host and apps require matching `airlock.env-config.v1` support. Rebuild apps
with the compatible SDK; loaded-revision status is unknown until a compatible
runtime reaches readiness. The host's private startup payload must never appear
in logs, build input, operator metadata or source attachments. No additional SDK
runtime protocol version is required beyond `airlock.app-runtime.v5`.

Production configuration is available after the deployment exists. Missing
configuration is informational; it does not introduce a build/deployment gate.

## Declaration and access

Use code constants for ordinary configuration and proxied HTTP/MCP resources for
credentials that application code does not need to handle. Declare env slots for
explicit operator configuration or subprocess credentials:

```go
region := agent.RegisterEnvVar(&agentsdk.EnvVar{
    Slug: "aws_region", Description: "Default AWS region",
    Default: "us-east-1", Pattern: `^[a-z]{2}-[a-z]+-\d$`,
})
accessKey := agent.RegisterEnvVar(&agentsdk.EnvVar{
    Slug: "aws_access_key_id", Description: "AWS IAM access key id",
    Secret: true, Pattern: `^AKIA[0-9A-Z]{16}$`,
})
```

Ordinary values are visible/editable; secrets are write-only and cannot declare
defaults. Read subprocess credentials inside the tool and pass them through its
environment, for example `cmd.Env = append(os.Environ(), "AWS_ACCESS_KEY_ID="+ak, ...)`.
`Get` returns the stored value, declared default, or empty string without network
I/O. Invalid effective values, including empty strings rejected by `Pattern`,
return errors. Without a pattern, `("", nil)` is valid. Surface the slug, not the
secret value, when directing operators to settings. Applications can use
[recoverable locks](locks.md) for explicit missing-configuration corrective checks.
