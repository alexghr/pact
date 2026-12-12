# Design review patterns

These Pact-specific patterns guide investigations alongside current `AGENTS.md`.
Reviewers can also raise other relevant concerns supported by current evidence.
The locations below are starting points in current Pact; find the equivalent
operation at the reviewed revision when replaying older PRs.

## PACT-DESIGN-001: Own operations behind concrete package APIs

When moving or extending application logic, keep the operation in its owning
internal package. Expose concrete operations so callers need not reconstruct
commands or manipulate the package's implementation details. Inspect actual
callers: moving a generic command runner into a package can leave the same
responsibility scattered across its consumers.

Sources: [move image logic out of cmd](https://forge.alexghr.me/ag/pact/pulls/28#issuecomment-169),
[concrete Docker API](https://forge.alexghr.me/ag/pact/pulls/88#issuecomment-765),
[keep bind-mount quotation internal](https://forge.alexghr.me/ag/pact/pulls/88#issuecomment-764).

The layout check detects misplaced packages and the source check detects direct
Docker commands. This rule addresses semantic ownership beyond those checks.
It does not require a public wrapper for every low-level operation or forbid
useful private helpers.

Pattern from PR 88: a caller assembling arguments for `docker.Output` still owns
Docker CLI details despite using the docker package. Compare that shape with
`docker.CreateVolume` in `internal/docker/volumes.go` or `ContainerConfig.Mounts`
in `internal/docker/containers.go`: callers supply intent, and the package builds
arguments and quotes mounts. Trace a changed caller through both sides before
concluding ownership moved. A private command builder inside the owner is fine.

## PACT-DESIGN-002: Keep case handling straightforward

For changed selection or matching logic, prefer a direct loop or explicit named
cases over extra intermediate collections and indirection. Stop when the needed
match is established. A finding must show the redundant work or control flow
in this change and describe a simpler equivalent operation.

Sources: [regular matching loop](https://forge.alexghr.me/ag/pact/pulls/26#issuecomment-154),
[return on the first match](https://forge.alexghr.me/ag/pact/pulls/26#issuecomment-157).

Do not turn these examples into a ban on collection helpers or unrelated
modernization. Some operations intentionally collect all matches.

## PACT-DESIGN-003: Validate the contract Pact actually owns

Treat native thread references as opaque strings rather than imposing UUID
syntax. Avoid broad path heuristics that reject otherwise valid operator-selected
workspaces. For other changed validation, establish the owned invariant and
upstream behavior before claiming that a guard is redundant.

Sources: [opaque thread IDs](https://forge.alexghr.me/ag/pact/pulls/44#issuecomment-389),
[overbroad workspaces-name rejection](https://forge.alexghr.me/ag/pact/pulls/76#issuecomment-678).

This is not permission to remove checks protecting a real host/container boundary
or to accept ambiguous approval requests. A bad historical heuristic does not
make every path check unnecessary.

## PACT-DESIGN-004: Reuse a shared operation when repetition is real

When adding another instance of existing transport setup or lifecycle logic,
inspect whether the existing owner can expose the shared operation. Explain
the repeated responsibility and current consumers rather than proposing an
interface solely for testability or future possibilities.

Sources: [share HTTP-over-Unix dialing](https://forge.alexghr.me/ag/pact/pulls/104#issuecomment-902),
[duplicated binding publication](https://forge.alexghr.me/ag/pact/pulls/93#issuecomment-823).

Keep distinct lifetimes and error behavior visible. Similar syntax alone is not
enough to justify an abstraction.

Pattern from PR 104: compare Unix HTTP setup in `internal/approval/client.go`
with `internal/codex/appserver.go`. That change extracted `internal/unixhttp.Dialer`
(since retired) while keeping the approval caller's additional path check. A
proposed shared helper must preserve that difference. Return the two call sites
and the repeated or distinct operation, rather than just calling the code
"duplicated."

## PACT-DESIGN-005: Approve the same MCP action that is forwarded

For changes to MCP approval parsing and forwarding, compare the tool and
arguments shown to the approver with those interpreted by upstream. Exact JSON
member names and ambiguity matter when the proxy forwards the original bytes.

Sources: [case-insensitive parsing bypass](https://forge.alexghr.me/ag/pact/pulls/104#issuecomment-894),
[operator-confirmed resolution using json/v2](https://forge.alexghr.me/ag/pact/pulls/104#issuecomment-907).

The contract is the pattern; use of a particular JSON package is not itself
proof of safety or a violation. Other concerns in the approval lifecycle can
also be raised on their own evidence, with relevant prior discussion linked.

Pattern from PR 104: `{"arguments":{"repo":"production"},"Arguments":{"repo":"sandbox"}}`
exposed different member selection by the old parser and the upstream. Trace
the message in `internal/mcpproxy/proxy.go` through `Policy.Approve` and the
forwarded body. Determine which value each side uses at this revision; do not
assume the historical bypass still exists.

## PACT-DESIGN-006: Order declarations for a top-to-bottom read

For changed files, start at the entrypoints and read through their operations in
source order. Keep entrypoints together, followed by the helpers that explain
them; place lower-level details after the operations they support. Group related
types and methods where they help the reader understand that flow. Avoid making
a reader skip unrelated helpers before reaching the implementation of the
operation they just encountered.

Source: [entrypoints before their shared implementation](https://forge.alexghr.me/ag/pact/pulls/127#issuecomment-1115).

Pattern from PR 127: `Start` and `Attach` in `internal/daemon/client.go` both
immediately call `connect`. Keep `connect` after those entrypoints and terminal
helpers below it, so the main connection flow is visible before its details.
Likewise, storage preparation reads as `prepareStorage` → `volume` → `owned` in
`internal/session/storage.go`.

This is a readability judgment, not a strict call-graph sort. Shared helpers,
recursive calls, interface methods, and coherent groups may warrant a different
order. A finding should name the reader's entrypoint, the declaration that
interrupts the explanation, and a focused reorder that reduces jumping. Do not
request repository-wide sorting or move declarations merely to satisfy a rule.

## PACT-DESIGN-007: Enforce each invariant once, in its owner

For changed validation or limits, find every layer that checks the same
invariant. Keep the check in the operation that owns the state, and remove
copies in handlers, middleware, or the store unless each protects a distinct
entry point. Do not keep fallback branches for states the owner makes
impossible; fail on them instead. Keep adjustable product limits in application
code rather than database constraints.

Sources: [duplicated checks and fallbacks](https://forge.alexghr.me/ag/pact/pulls/249#issuecomment-2276),
[hop limit belongs in application code](https://forge.alexghr.me/ag/pact/pulls/249#issuecomment-2271).

Pattern from PR 249: per-turn wakeup limits were checked in both
`toolStateMiddleware` and the schedule runner, delay bounds were validated in
the handler and again in the store, and five functions fell back to
`time.Now()` for a zero `now`. A finding names each copy and the owner that
should keep the check. Checks at a real host/container boundary are separate
entry points, not duplicates.

## PACT-DESIGN-008: Ship only what the change uses

Schema columns, enum values, indexes, and options for a later part of a feature
belong in the change that uses them. Check that every added declaration has a
caller or reader in this change.

Source: [part-2 schema shipped early](https://forge.alexghr.me/ag/pact/pulls/249#issuecomment-2276).

Pattern from PR 249: a `session_end` wakeup kind, `watch_session_id` column, and
an index for it shipped with time-based wakeups only. Migrations are hard to
retract, so unused schema costs more than unused code.

## PACT-DESIGN-009: Route mutations through the write path

When adding an agent tool, inbox source, or other entry point, classify it by
its effect. Anything that changes state goes through the same write path as
other mutations, including per-turn limits and the transaction that commits the
decision. Values reserved for one producer must be rejected from other
producers.

Source: [cancel_wakeup treated as read-only; any caller could set source: wakeup](https://forge.alexghr.me/ag/pact/pulls/249#issuecomment-2276).

Pattern from PR 249: `cancel_wakeup` ran through the read-only middleware
branch with no per-turn limit, and scheduled wakeups persisted even when the
turn's decision never committed. Trace the new entry point to where its effect
is persisted and compare that with an existing write tool.
