# Direct resources and app integration validation

## Discover and use your resources directly

Use `resources` to discover resources available to your authenticated identity,
inspect safe metadata, or call HTTP/MCP providers without an app declaration or
binding:

```bash
airlock resources list
airlock resources inspect /personal_spotify
airlock resources request /personal_spotify --path /v1/me/player/currently-playing
airlock resources inspect /personal_github
airlock resources mcp-tools /personal_github
airlock resources mcp-call /personal_github --tool search_repos --data '{"query":"airlock"}'
```

`/name` uses the globally unique resource slug on the selected remote, not its
human display name or a provider name. `/UUID` selects the stable resource ID;
UUID-shaped selectors always mean IDs. Bare names/UUIDs are rejected, never
guessed. Names such as `/preview` and `/production` are ordinary global names.
The list contains only resources visible under your ownership/grants,
not every user's resources. Inspect requires Read (`view`); calls require Bind
(`use`) and, for ordinary system runtime, the enabled direct-runtime setting. Manage does not imply
Bind, and ownership cannot bypass the system-runtime switch. Credentials stay
in Airlock's shared resource transport. HTTP requests
default to GET. These are real provider calls; only perform the authorized
operation, and never repeat an interrupted call just to discover its outcome.

Hosted development uses the injected, per-command execution credential on its
admitted Airlock host. No browser login, app binding or production-app execution
grant is needed. Original conversation/bridge/MCP restrictions, resource grants,
revocation and command-attempt fences remain live. App-originated delegation does
not acquire host resource authority. Local development uses your existing login
and selected/default remote; `--remote <name>` selects another saved remote.
Hosted remotes must match the injected host; credentials cannot be forwarded to
an arbitrary `--url`. Global addresses reject `--agent` and `--target`.
Build-bound codegen integration tokens cannot use direct resources.

Hosted developer calls use a separate durable approval for the exact resource,
user, credential origin and developer workspace. Approval lasts one hour from
the decision. Matching calls reuse it silently without extending expiry.
Denial, expiry or revocation requires a fresh human instruction. Approval never
replays the blocked shell command; inspect state before issuing a fresh command.
The ordinary runtime switch does not gate that developer approval or its use.
An app execution approval does not authorize direct resources. Do not create an
app binding or change resource settings to evade a direct-use restriction.

## Verify an app's declared slots

Use the same `airlock` commands from a bound local workspace or Airlock
codegen to validate configured dependencies without retrieving their
credentials:

```bash
airlock resources list preview
airlock resources inspect preview/spotify
airlock resources request preview/spotify --path /v1/me
airlock resources request production/spotify --path /v1/me
airlock resources mcp-tools preview/github
airlock resources mcp-call preview/github --tool search_repos --data '{"query":"airlock"}'
airlock resources mcp-probe https://example.com/mcp
```

`target/slot` selects a declared app slot, not a global resource name. The logical
app must be unambiguously bound in the workspace/remote or selected with `--agent`.
`preview` selects the authenticated owner's saved preview; `production` selects
production. Other target labels pass through existing deployment resolution and
must already exist; the CLI does not create named deployments. A conflicting
`--target` is rejected. Use `--type connection` or `--type mcp_server` when the
same slot slug is declared with multiple types; the CLI never guesses.
Run `resources list preview` and `resources list production` first.
An integration definition and an authorized resource in your account do not
establish a binding: select that resource for the selected deployment's slot in
Airlock when verifying the app slot. For direct provider inspection, use
`resources request` or `resources mcp-*` instead; do not create an app binding
just to inspect your resource. Per-user slots require the authenticated caller's own binding; another
user's binding or the app owner's identity is never substituted. Preview and
production bindings are independent. A host error saying the slot is not
declared or not bound occurs before any provider request. An upstream failure
prints `HTTP <status>` and `resource returned HTTP <status>`. App-bound production
calls require the existing production execution approval in hosted development;
neither a global name nor an app-slot name grants authority.

```bash
airlock resources bind preview/spotify --resource /personal_spotify
airlock resources unbind preview/spotify
```

Binding compatibility and live resource use are checked by the host.
`resources bind` changes the selected deployed target, not a pending source candidate.

Inspect the server's matching and other candidates before choosing a resource:

```bash
airlock resources candidates preview/spotify --type connection
airlock resources candidates preview/spotify --type connection --revision CANDIDATE_UUID
```

Configuration differences require explicit human confirmation of the current
server-generated `compatibility.overrideFingerprint`. Submit it with
`resources bind preview/spotify --resource /personal_spotify --acknowledge FINGERPRINT`
or select a pending resource with `--bind connection:spotify=UUID@FINGERPRINT`.
The fingerprint belongs to that exact resource, declaration and deployment;
preview acknowledgment cannot authorize production. Relevant configuration
changes require reconfirmation. Type, authentication availability, required OAuth
scopes and live permissions cannot be overridden. Acknowledged differences remain
visible warnings. A no-auth declaration uses its declared endpoint without a
resource unless an explicit resource, fixture or unbound selection exists.
Missing, incompatible or ambiguous resources require user input, not guessing or borrowing
another user's connection. Production live binding edits remain protected
configuration administration, outside a production execution grant in hosted
development. Standalone operator logins retain ordinary app-admin configuration
gates. For hosted production, prepare selections with
`deploy --bind connection:spotify=UUID` in the approved immutable
production candidate. For initial/setup-blocked previews, inspect
`preview configuration <candidate-UUID>` and use `preview --bind connection:spotify=UUID`
to select the pending candidate; do not mutate an unrelated running target.

Required unbound slots do not block source deployment. Report unresolved slots
and the target's existing settings link, and distinguish deployed source from
operational readiness. Apply only compatible, unambiguous selections within the
user's authority; missing authority or a required choice needs user input, not a
pre-deployment configuration gate.

`resources mcp-probe` connects directly to a URL and reports the public tool list plus a
passive OAuth assessment. `auth.dynamicClientRegistration` is `advertised`,
`not_advertised`, or `unknown`; the probe never attempts to register a client.
When OAuth endpoints are discovered without DCR, the output identifies
manual `MCPAuthOAuth` as a possible mode and reports authorization and token URLs.
The probe does not assess CIMD or supplied registrations, so absent DCR does not
establish that `MCPAuthOAuthDiscovery` is unavailable. An `unknown`
assessment means the auth mode must come from current server documentation; it
does not mean `MCPAuthNone`. `mcpStatus` is `connected` when the public handshake
succeeds and `authentication_required` when the endpoint returns 401; the latter
still returns the auth assessment with an empty tool list.

The other commands resolve a deployment target through
`.airlock/local/agent.toml` for local development or the build-bound environment
in hosted codegen. A named remote binds one Airlock URL and one stable agent ID,
so one checkout can address production and development agents on the same or
different instances:

```bash
airlock deploy --remote dev --url https://airlock.example.com --agent my-agent-dev -m "Configure development integrations"
airlock resources list preview --remote dev
airlock resources request preview/spotify --remote dev --path /v1/me
airlock resources mcp-tools preview/github --remote dev
```

Selecting `dev` does not change `default_remote`. Subsequent deploys and pulls
can use `--remote dev` without repeating the URL or agent. Run
`airlock remote default dev` only when `dev` should become the workspace
default. An existing remote cannot be rebound to another URL or agent; use a
different remote name so source synchronization state stays attached to one
deployment target.

Addresses always state their scope explicitly. `resources list` lists global
resources; `resources list <target>` and `resources bindings --target <target>`
list that app target's slots without exposing credentials.

Airlock injects credentials for authenticated connection and MCP declarations.
Native Go no-auth handles use their fixed manifest endpoint directly and require no
resource setup or binding. Their `BindingMode` is optional and ignored; known
values remain accepted for source compatibility. Independently created no-auth
resources remain available through the direct resource namespace and retain
their resource grants.
App-slot calls require agent-admin access and independent live resource-use access.
Hosted development uses its verified execution credential; preview calls need
no separate browser login or production approval. Hosted codegen receives a short-lived
integration token that cannot deploy, update source, configure credentials, or
call unrelated agent APIs. In codegen, `resources list` lists only the build's
slots; use `<injected-runtime-UUID>/<slot>` addresses. Codegen cannot select a
different remote/target or resolve global resource names.

Connection response bodies are written to stdout. `resources mcp-tools` discovers the
authorized server's live tool schemas and instructions; `resources mcp-call` invokes the
live server. Both print JSON so their output can become sanitized test fixtures.
Connection and MCP results are capped at 20 MiB.

## Go connection response bodies

Use `agentsdk.RequestJSON[T](ctx, conn, opts)` for small JSON responses. It
checks for 2xx, closes the body, and decodes a buffered success into `T`.
An empty success returns zero `T`; over 20 MiB returns `agentsdk.ErrOutputTooLarge`.

Use `conn.Do(ctx, opts)` for raw data, headers, status-only calls, or downloads.
It returns a live `*http.Response`. After checking `err`, defer `resp.Body.Close()`
even when ignoring the body. Check `resp.StatusCode` before processing data.
Read headers from `resp.Header`. The SDK does not follow proxy redirects;
`resp.Request` is nil to keep the authenticated proxy request private.
Choose streaming up front: repeating a request can duplicate a mutation or
return different data. Use a streaming parser or `io.Copy` to a local `os.CreateTemp` file.
Seek the file back to the start before reading it in-process. Close it before an
external program opens its path, and arrange immediate deferred cleanup while
handling cleanup failures that matter to the operation. A local temporary file
is a processing cache, not durable Airlock file storage.

Native connection responses stream through `Do` without an SDK
response-size limit. The host's 30-second outbound network deadline still
applies. Request bodies remain bounded. JavaScript and MCP calls keep their
separate buffered limits.

## Go connection errors

`Do` returns identified upstream non-2xx responses with a nil error.
`RequestJSON` converts those responses to `*agentsdk.ConnectionHTTPError`.
Both return errors for host failures and unidentified non-2xx responses.
For example, suppose a booking API returns HTTP 422 with
`{"code":"slot_taken"}`. Map only known codes to fixed explanations. Never
log the raw error, response body, provider text, or credentials.

```go
reserve := func(ctx context.Context, booking Booking) error {
    resp, err := bookings.Do(ctx, agentsdk.RequestOpts{
        Method: "POST", Path: "/reservations", Body: booking,
    })
    if err != nil {
        var e *agentsdk.ConnectionHTTPError
        if errors.As(err, &e) {
            agent.Logger(ctx).Error("Could not reach booking service",
                zap.Int("status", e.StatusCode), zap.String("source", string(e.Source)))
        }
        return err
    }
    defer resp.Body.Close()
    if resp.StatusCode >= 200 && resp.StatusCode < 300 {
        return nil
    }

    reason := "Reservation request failed"
    if resp.StatusCode == 422 {
        const limit = agentsdk.MaxConnectionErrorBodyBytes
        body, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
        var detail struct {
            Code string `json:"code"`
        }
        if readErr == nil && len(body) <= limit &&
            json.Unmarshal(body, &detail) == nil && detail.Code == "slot_taken" {
            reason = "The selected time slot is already booked"
        }
    }
    agent.Logger(ctx).Error(reason,
        zap.Int("status", resp.StatusCode), zap.String("source", "upstream"))
    return fmt.Errorf("%s: HTTP %d", reason, resp.StatusCode)
}
```

`ConnectionHTTPError.Source` is `host`, `upstream`, or `unknown`. `unknown` means the host did not
send the trusted response discriminator, including hosts that do not implement
structured connection errors. `Code` is populated only for host errors such as
`not_bound`, `forbidden`, `invalid_request`, `gateway`, and `gateway_timeout`.
Only an explicit host `authorization_required` response
becomes `*agentsdk.AuthRequiredError`.

`ConnectionHTTPError.Body` preserves up to 4096 bytes for domain details, with `BodyTruncated`
reporting overflow. `Error()` never includes `Body`, so ordinary logs do not
expose response data. `Do` responses retain their upstream status,
headers, and body; the internal discriminator header is not exposed.

Status alone does not establish retry or idempotency safety, and the SDK does
not retry connection requests automatically. A host `gateway_timeout` supports
`errors.Is(err, context.DeadlineExceeded)`, but does not assert whether the
upstream observed a mutating request. Local request cancellation and deadlines
continue to preserve their ordinary `errors.Is` behavior.

JavaScript connection callbacks currently report capability failures through
the JavaScript tool-error channel rather than this Go error type. MCP tool calls
are also unchanged: a valid MCP `CallToolResult` retains `IsError`, `Content`,
and `StructuredContent` as tool-result data rather than becoming an HTTP error.
