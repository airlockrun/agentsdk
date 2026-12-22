# Deployment projection v1

Use `FreezeDeployment(root)` once for a whole preview or production candidate.
Review `Files()`, `Exclusions()` and `Compare(deployedArchive, withDiff)` on
that result and send its `Archive()` with `Digest()`. The archive and file list
are copies. The digest covers sorted paths, executable bits, sizes and bytes;
the tar.gz normalizes permissions to 0644 or 0755. Store `DeploymentVersion`
separately from the digest. A deployment has at most 10,000 files and 100 MiB
of file contents.

The root `.airlockignore` uses the source bundle's `.gitignore` pattern
grammar (comments, `/` anchoring, glob patterns, `**`, and ordered `!`
exceptions). Deployment patterns match Unicode characters; `\!` and `\#`
match literal leading punctuation. All reachable policies must be UTF-8 and
together may contain at most 1 MiB and 4,096 non-comment, nonempty rules.
For example:

```gitignore
/scratch/
**/*.dev
!examples/public.dev
```

Fixed exclusions, scoped `.gitignore` rules, and root `.airlockignore` rules
are independent. An exception only cancels a match in its own layer. Excluding
a directory prunes its entire subtree, including nested policies; exceptions
inside it cannot restore children. The summary counts that directory once.
Reachable `.gitignore` files and the root `.airlockignore` are policy inputs
and part of the archive. If Git ignores the root `.airlockignore`, explicitly
include it with `!/.airlockignore` in the root `.gitignore` before deploying.
Nested `.airlockignore` files are ordinary files. Included links and special
files are errors. Policy files are visible to reviewers and must not hold secrets.

`ReviewDeploymentExclusions` returns the deployment digest and bounded owner-only
`.airlockignore` paths from one traversal. Git and system exclusions are private.
Each pruned directory contributes only its name. A truncated result means the
complete list is unavailable; never infer that an unlisted path was included.

`Compare` takes the exact canonical tar.gz of the deployment being reviewed,
or `nil` only for a first deployment. It never projects that archive again.
Changes are sorted by path. A newly excluded deployed file is a deletion
with `excluded: true`; its contents are omitted even if no local copy exists.
Optional unified diffs omit `binary`, `oversized` (over 64 KiB per input),
`overbudget` (256 KiB combined diff budget), and `excluded` content.
`binary` also covers standalone carriage returns and bidirectional controls;
ordinary CRLF line endings are preserved. Mode-only
changes carry executable flags. The change list covers the whole candidate;
it is not a file selection or a patch to apply.

Use `Digest`, `WriteArchive` and `Mirror` for
development trees, checkpoints and historical source. Development-only files
excluded by `.airlockignore` remain in those trees and their source states.

`SourceSync.StagePull` freezes both sides and the final binding in the source
journal. `FinishPull` applies its exact plan, verifies the workspace, commits
the binding and cleans verified backups. Opening the journal does not replay
an interrupted pull. Each side uses its recorded projection. A revision
without a projection header uses historical Git filtering and treats
`.airlockignore` as ordinary source. Projection v1 and reconciliation use
both ignore layers. Pull preflights every destination, including file/directory
transitions. A new exclusion leaves the local bytes in place. A policy change
that would expose or replace an excluded local file or subtree stops the
operation, including a forced pull. Move that private data to a safe location
outside the workspace before retrying. Reconciliation snapshots and explicit
conflict resolution upload only projected files. Recovery verifies the recorded
projection and applied policies before adopting the result.

The workspace base identifies the local projection independently of the
selected destination. If a recorded base no longer matches an observed
revision, pull protects local files under v1 rules. Pull rejects policy
handoffs that can expose excluded files between completed replacements.
Before staging, applying or resuming a plan, the CLI probes the required
filesystem operations with temporary files on each affected route. A failed
probe stops the plan before any source path changes.

Linux and macOS use atomic exchange for policy replacements. A racing
editor's displaced file is retained at the reported `.next` path. Windows
moves the verified original to a private backup without replacing an existing
file, then installs a hardlink to the staged file only if the name is free.
**Git, editors and other external tools can see a missing policy on Windows**
between those operations, including after an interruption until recovery.
The source lock and pending journal fence Airlock readers, including dry runs
and runtime staging. Recovery verifies the backup and refuses an unexpected
occupant, even if its contents match the incoming policy. Preserve competing
edits outside the workspace before resuming.

Use `airlock recover --status` to inspect an interruption. `airlock recover`
resumes only the retained operation, using the exact workspace, executable,
source states and binding recorded before application. Ordinary pull recovery
is local: it does not refresh credentials, redownload the target or submit a
merge. A changed input, binding or staged result stops recovery. If staging
was interrupted before application, `airlock recover --restart` retains the
unapplied data for inspection. Start a new pull separately. Once application
starts, `--restart` cannot discard the pending operation.
