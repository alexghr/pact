# Pact sessions

A Pact session binds a workspace and private agent state to one initial native
conversation. Pact owns the session ID, saved backend reference, launch settings,
capabilities, storage references, and execution outcomes. The backend owns its
conversation format and interprets the opaque `BackendRef`.

## Lifecycle

`cmd/pact` parses flags before setup and sends start, resume, attach, or setup
requests to the daemon. `pact daemon` opens the host catalogue and calls
`session.New` or `session.Restore` (or `session.NewSetup` for ephemeral harness
setup). These record session executions before preparing
the shared Nix service and private storage. The daemon runs
`StartTerminal`, followed by `Cleanup`. Constructors allocate or restore
persistent resources. `StartTerminal` owns transient service startup and terminal
execution. Config loading resolves `databasePath`, `workspaceRoot`, and `harnessStateRoot`,
validates their layout, and validates optional `defaultHarness`, `pkgs`, and `nix`.
`session.New` receives the configured root for managed allocation.
`state.Open` accepts an explicit database path, creates missing catalogue parent
directories, and applies migrations.

`session.Options` contains the workspace, initial title, backend, model, effort,
current config path, capabilities, and optional initial prompt. The prompt is
execution input and is not persisted with launch settings. `Capabilities`
currently contains `DIND` and `HostNetwork`. Restoring a session retains its saved
settings; it uses current host credentials and service endpoints.

The daemon pins `databasePath`, `workspaceRoot`, and the canonical
`<harnessStateRoot>/claude` directory at startup. Start, resume, setup, and
inbox config reloads reject different storage locations. Another config with
matching locations can supply Git, MCP, and permissions settings for a new
execution. Reattaching a live execution keeps the config it started with.

A new session allocates a managed directory when no workspace is supplied,
records its private agent-state volume and root key, and prepares persistent
roots in the shared Nix store. The shared container and volume names are not
session data or catalogue entries. Restore reuses the private state and root key,
and validates the recorded workspace. It does not search native history or choose another conversation.

`StartTerminal` loads current host configuration, passes any configured
global `pkgs` to the agent container, starts the Git broker and
private HTTP bridge, starts DinD when requested, appends a `# Pact session`
metadata section (session ID, `pact resume` command, harness, and when present
role/staff name, title, and linked inbox item ID) to `options.SystemPrompt` for
both initial and resumed runs, and asks the backend to prepare native
state/authentication mounts and a launch request. It creates the agent container
and attaches its terminal streams. Sessions use the native terminal UI; command
line `--prompt`/`-p` task input is submitted by the Pi extension or agy's
`--prompt-interactive` at startup, including when detached. It is not a print-mode execution and is never replayed
on resume. Startup and delivery errors are visible on attachment to that session.

`Cleanup` removes the agent container, private DinD container/socket volume,
bridge, broker temporary files, and login snapshot, then records the outcome.
It tolerates partial startup and repeated calls. Persistent workspace files,
private agent state and the shared daemon remain available.

`running` describes attached process startup. Outcomes are `succeeded`, `failed`,
`startupFailed`, `interrupted`, or `stopUnconfirmed`. A run that fails or times
out before the harness reports ready (including image builds, initial auth
refresh, and container `nix shell` bootstrapping) records `startupFailed`, not
`failed` or `interrupted`. Cleanup and final
bookkeeping have bounded contexts independent of cancellation.

Before starting the agent container, Pact records its ID and Docker engine.
At daemon startup, a `starting` run that never crossed this boundary, or an
unfinished run whose recorded container is gone or terminal on that engine,
becomes `interrupted`. This does not establish a successful exit or completed
assignment. A live or unverifiable leftover becomes `stopUnconfirmed`, not
`running`. See `pact sessions show ID` for details (including any older
blocking execution). Pact blocks attach and resume while any execution of the
session remains unfinished. For a tracked container, restore access to the
original Docker engine, stop or remove any leftover container, then restart
Pact to recheck. Unfinished runs from before runtime tracking lack
engine/container evidence and cannot be cleared automatically on restart. Pact
does not adopt live sessions, clean up leftover resources at startup, or replay
prompts automatically.

## Daemon attachment

Start `pact daemon` before running sessions. `pact` or `pact start` provisions a
managed session and attaches the terminal; `pact -d` or `pact start -d` (also
`--detach`) only prints its ID. `pact attach [ID]` joins the same running native
TUI. Omitting the ID selects the session `pact resume` would choose; attach
never restores a stopped session, so a stopped selection reports an error
directing to `pact resume ID`. Ctrl-] detaches without cancelling the execution. All start, resume, and
setup requests use this supervisor; setup runs are ephemeral (no catalogue
record, workspace, or state volume) and cancel on client disconnect.

`internal/daemon` owns an in-memory registry, input pipes, a bounded raw output
history, and one client connection per session. Session-owned input delivery
keeps a stalled native stdin from hiding a client disconnect. Its Unix socket is
under `$XDG_RUNTIME_DIR/pact-UID/`, falling back to the host temporary directory.
Docker allocates the container PTY; `internal/docker` uses HTTP attach/resize requests over
`docker system dial-stdio`, retaining Docker's context/socket selection without
requiring a host PTY or a Docker SDK.

Daemon cancellation ends its executions and waits for cleanup. There is no
terminal screen model. Reattachment replays at most 1 MiB of raw output, so
restoration across different terminal sizes is experimental.
The daemon prevents a resume request from creating a second execution of an
already live session.

Only one daemon may own a catalogue, even across different runtime directories.
Ordinary CLI commands can still read and write the catalogue. On restart, the
daemon reconciles unfinished executions before recovering inbox items. Leftover
`running` inbox items without a linked execution, or whose execution never
started or is confirmed stopped, become `interrupted` so target schedulers can
advance. Leftover `running` items
whose execution becomes `stopUnconfirmed` remain `running` to keep their target
queue blocked until the container stop is confirmed. See the README for inbox
commands.

### Target-queued inbox and Chief of Staff triage

`inbox_items` stores a self-referencing DAG of work items (`parent_id` linking
delegations and replies to their parent item). Each row has a `target`
(`chief`, `human`, or a valid staff name), a `source` (`manual`,
`chief`, etc.), optional `harness`/`model`/`effort` overrides, a
`status` (`queued`, `running`, `completed`, `dismissed`, `failed`, or
`interrupted`), at most one linked `execution_id`, and `delivered_at`.
Ad-hoc starts, including `--staff NAME`, do not create or claim inbox items.

An interactive `pact start --chief` session also starts without an inbox item,
but its private `pact_chief` tools can write to the inbox. Each `dispatch` call
atomically queues a batch of standalone tasks and optional operator messages
using the reloaded staff roster and limits. `complete` and `needs_human_input`
queue standalone notes and questions, and `dismiss` acts on an explicit queued
item ID. Unlike inbox triage below, there is no parent item or required final
decision: writes are repeatable, and scheduling or cancelling a wakeup takes
effect immediately. A due wakeup waits for the Chief workspace to be free
before it starts a triage run.

The daemon runs independent per-target schedulers (at most one `running` item
per target). All
automated inbox sessions launched by these schedulers (`chief` and
named `staff`) use a 3-second detached idle shutdown window once their turn
settles so containers are removed and per-target queues advance promptly:

1. **Chief scheduler (`target = "chief"`)**: When `chief` is configured in
   `config.yaml` (reloaded only when a due wakeup or claimable `chief` item
   exists), atomically fires ready `time` and `inbox_end` wakeups from `chief_wakeups`
   into `queued` `chief` inbox items (`source = "event"`, `wakeup_hop = hop`)
   carrying a typed event (see below),
   claims the next `queued` `chief` item—`manual`, `chief` and `retry` items
   ahead of `event` items, oldest first within each tier—resolves `chief` defaults
   (`cfg.Chief` with `defaultHarness` fallback) and item overrides, and launches
   a fresh Chief session on the persistent Chief workspace
   (`<workspaceRoot>/chief` by default, or `chief.workspace`). Each run receives
   the appended Chief system prompt (`--append-system-prompt` for Pi or combined
   `GEMINI.md` for Antigravity), the item text plus wakeup metadata (when
   `chief_wakeups.fired_inbox_id` links the item to a wakeup, flagging late wakeups claimed more than 1 minute after
   `wake_at`), live staff roster (when `staff` is configured), and recent inbox
   context, and a private `pact_chief` MCP server on `/harness/pact_chief`. The
   Chief may call read-only inspection tools any number of times before or after
   committing (while the triage handler is open), may stage at most one wakeup
   (`schedule_wakeup`, `watch_event` or dispatch `watchNote`, all omitted at the final hop) and pending wakeup
   cancellations (`cancel_wakeup`) before its triage decision, and commits at
   most one write decision (persisting staged wakeup changes in the same
   transaction and dropping them if no decision commits):
   - `list_staff` (`{}`): reloads `config.yaml` and returns each configured
     staff member's live status (`idle`, `busy`, or `unconfirmed`), active
     context (`activeKind` in `inbox|resumed|manual|unconfirmed`, optional
     `activeItemId` and `activeItemStatus`, `activeSessionId`, and normalized
     truncated `activeBrief`, resolving the linked inbox item's brief for
     resumed sessions instead of opaque session titles), `queuedCount` plus
     bounded FIFO `queued` previews (up to 5 items with `id` and `brief`), and
     most recent terminal `lastItem` (`completed`, `failed`, `interrupted`, or
     `dismissed`, with `id`, `status`, `sessionId`, RFC3339 `timestamp`,
     `brief`, and optional `detail`). The same enriched staff roster is
     rendered in Chief's initial triage prompt (showing up to 3 queued previews
     per member).
   - `list_inbox` (optional `target`, `status` in
     `queued|running|completed|dismissed|failed|interrupted`, `parentId` >= 1,
     and `limit` in `1..50`, default `20`): returns newest-first matching inbox
     item summaries with truncated `textPreview` and `detail`.
   - `get_inbox_item` (required `id` >= 1): returns the full item (`text`,
     `detail`, metadata) and its direct `children` summaries.
   - `list_wakeups` (optional `status` in `pending|fired|cancelled|expired`, default
     `pending`, and optional `limit` in `1..50`, default `20`): returns matching
     `chief_wakeups` rows (pending watches then timers earliest-first, non-pending wakeups
     newest-first).
   - `schedule_wakeup` (either relative `delay` in `5m..7d` or future RFC3339
     timestamp `at` in `5m..7d` from now, plus required `note` <= 140
     characters): stages a one-shot `time` wakeup committed atomically with the
     triage decision (at most 1 per turn, 10 pending total, and chained
     auto-wakeups limited to 3 hops; omitted from `tools/list` at hop 3).
   - `watch_event` (required `source`, `kind`, `match` with 1–8 top-level
     payload fields of exact string, integer or boolean values, `expiresIn` in
     `5m..30d`, and `note` <= 140 characters): stages a one-shot `event`
     wakeup under the same per-turn, pending and hop limits as
     `schedule_wakeup`. Only listed when an event trigger names some source;
     `source` must be one of them.
   - `cancel_wakeup` (required `id` >= 1): stages cancellation of a pending
     wakeup by ID, applied atomically when the triage decision commits.
   - `complete` (required `summary`, optional `humanNote`): mutually exclusive
     with `dispatch`, `needs_human_input`, and `dismiss`; marks the `chief` item
     `completed`, stores the summary in `detail`, and when `humanNote` is
     provided atomically queues a `[note]` child item targeting `human`.
   - `dispatch`: takes `tasks` (`1..chief.maxDispatchesPerTurn`, default 3; each
     item has required `staff` and `brief`, plus optional
     `harness`/`model`/`effort`), optional
     `humanMessages` (`0..chief.maxHumanMessagesPerTurn`, default 1; each item
     has `text` and optional `kind`: `"note"` default or `"question"`), and
     optional `summary` (stored in `detail`). Omitted from triage `tools/list`
     when no `staff` are configured; interactive sessions still register
     `dispatch` and validate against freshly loaded config. Re-validates against
     freshly loaded `config.yaml` (requiring at least one configured staff
     member, forbidding `target = "chief"`, and dropping incompatible profile
     `model`/`effort` on `harness` override), atomically marks the `chief` item
     `completed` and inserts all `queued` child items (`target = "<staff>"` plus
     optional `target = "human"` `[note]`/`[question]` items, `parent_id =
     chiefItem.ID`, `source = "chief"`) via `CommitChiefDecision`, wakes the
     staff scheduler post-commit, and returns all created child IDs so Chief can
     record them in desk notes.

     To wake on completion, set `watchNote` (1–140 characters) on one task
     instead of scheduling a timer. This also works in interactive dispatch.
     The one-shot `inbox_end` watch is saved with the task and shares the
     pending and hop limits with timers. Use `list_wakeups` to find its
     `watchInboxId` and `cancel_wakeup` with the wakeup ID to cancel.
     Chief receives the note, task ID, target, terminal status, session ID
     if launched, bounded detail and any staff report. Failure before launch,
     interruption and dismissal also count. An unconfirmed stop waits for
     recovery; resuming the session cannot fire the watch again.

     Example `dispatch` arguments:

     ```json
     {
       "tasks": [
         {"staff": "bob", "brief": "Fix the auth token refresh race.", "effort": "high", "watchNote": "Check the fix before merging."},
         {"staff": "lexy", "brief": "Add regression tests for auth token refresh."}
       ],
       "humanMessages": [
         {"kind": "note", "text": "Split auth fix across bob and lexy."}
       ],
       "summary": "routed auth fix and regression tests"
     }
     ```

   - `needs_human_input` (required `reason`, optional `summary`): atomically
     marks the `chief` item `completed` with `detail` and inserts a `queued`
     `[question]` child item with `target = "human"`, `parent_id =
     chiefItem.ID`, and `source = "chief"`. No scheduler claims `human` items.
   - `dismiss` (required `reason`): mutually exclusive with `complete`,
     `dispatch`, and `needs_human_input`; marks the `chief` item `dismissed`
     and stores the reason in `detail`.
   - Chief triage uses a two-phase timeout: a 15-minute startup window covers
     environment preparation, image builds, initial OAuth refresh, and container
     `nix shell` bootstrapping until the harness reports ready, followed by a
     5-minute triage window once booted. Exiting or timing out without recording
     a decision marks the `chief` item `failed` (or `interrupted` on daemon
     shutdown) with zero partial children.
2. **Staff scheduler (`target = "<staff>"`)**: Polls `QueuedStaffTargets` before
   reloading `config.yaml` (skipping disk reads when idle). For each configured
   staff member with queued items, no live session on their canonical workspace,
   and no `stopUnconfirmed` execution on that workspace, claims one queued item
   under the daemon registry lock and launches it asynchronously in that staff
   member's persistent workspace (`<workspaceRoot>/staff/<name>` by default, or
   `staff.<name>.workspace`) with resolved `harness`/`model`/`effort` settings
   and `staff.<name>.prompt` as `SystemPrompt`. `CreateSession` links
   `inbox_items.execution_id` atomically before the container starts.
   `BindBackendRef` records `delivered_at` once when the harness confirms
   initial prompt delivery (for Pi, a durable conversation whose first user
   message matches the startup brief; for Antigravity, the first `PreInvocation`
   hook on the bound conversation); `FinishExecution` transitions the running
   item to `completed`, `interrupted`, or `failed` (or leaves it `running` with
   the error detail if container removal was `stopUnconfirmed`). Resuming a
   staff session creates a new execution and never rewrites the original item's
   `execution_id` or `delivered_at`. Distinct staff execute
   concurrently; items for the same staff member execute strictly FIFO one at a
   time, and queued items targeting an unconfigured staff name fail cleanly.
   The daemon's workspace guard (`checkProfileWorkspaceFree`)
   coordinates live in-memory sessions, `running` `inbox_items` rows, and
   `stopUnconfirmed` workspace executions under the registry lock so manual `-w`
   starts and cold `pact resume` calls cannot collide with a busy or unconfirmed
   staff workspace while live reattachment (`pact resume ID` for the already-live
   session) continues to work and any live or `stopUnconfirmed` session pauses
   inbox dispatch (and surfaces as busy in Chief's staff roster) until stopped
   and confirmed.

   Staff inbox runs expose a private `pact_staff.submit_report` tool.
   At the end of the run, use it **only** for liberties taken during
   development or questions you answered yourself. Keep `report` tweet-sized
   (1–280 characters). It is optional, not a routine summary. Keep human
   communication in PRs, issues, comments and interactive sessions.
   The latest submission replaces any earlier one for that run. It neither
   ends the session nor requests a wakeup.

`pact inbox dismiss ID [ID...]` transitions one or more `queued` items to `dismissed`.
`pact inbox add -p`/`--parent ID` (or `-r`/`--reply ID`) links a new item to an existing
parent item via `parent_id`, and `-f`/`--file PATH|-` reads prompt text from a file or
standard input instead of a positional argument. `pact inbox show -j`/`--json ID` exposes `id`,
`parentId`, `target`, `source`, `harness`, `model`, `effort`, `status`,
`detail`, `sessionId`, `createdAt`, `acceptedAt`, `launchedAt`, `deliveredAt`,
`event` (`kind`, `source`, `key`, `occurredAt`, `payload`, `triggerRef`) for fired
wakeups and events from `pact events publish`, and additive `children` when child items exist.
`get_inbox_item` exposes the payload as JSON text (`event.payloadJson`) to
preserve numbers exactly.

Automated chief items (published events, schedule occurrences and fired
wakeups) share one insertion path that fixes `target = "chief"` and, except for
wakeups, hop 0. Execution settings are the defaults unless a schedule sets
them. Optional event metadata lives in `inbox_items`
columns `event_kind`, `event_at`, `event_payload` and `trigger_ref`;
`event_kind = ''` means no event. A published event's identity is
`(event_source, event_key)`, unique when `event_source` is nonempty and kept
apart from the manual `request_key`; Pact's own events leave both empty.

Operator triggers (`triggers` in `config.yaml`) live only in config; Pact
stores no copy. `pact events publish` loads them and evaluates them in the
same transaction as the insert. It first returns an existing item for the
event's identity, so redelivery never depends on current triggers. Otherwise,
if a trigger names the source, a matching enabled subscription or pending
watch is required. Ignored events leave no row. These filters never apply
to Pact's own events.

Chief's event watches (`chief_wakeups` rows of kind `event`) match in the same
transaction. The source and kind must agree, and every `watch_match` field
must equal the payload's top-level field. The tool accepts integers up to
2^53-1 in magnitude; use strings for larger IDs. The observation must occur
at or after creation and before expiry, and arrive while the watch is still
pending. Expired watches free capacity without notifying Chief.

A single item preserves all matches: one `Watch #<id>: <note>` line per watch,
then `Trigger <name>[: <prompt>]` per subscription. `trigger_ref` names the first
match and counts any others. The item takes the oldest watch's parent and
the highest hop. Every matching watch becomes `fired` against that item.

The daemon checks schedules (`triggers` with `cron`) independently of Chief
triage. Every 15 seconds it reloads config and keeps the next deadline in
memory for each enabled schedule while Chief is configured. New or changed
cron expressions and timezones start from now, as do re-enabled schedules.
A due run queues once during its minute; missed minutes aren't replayed.
A restart discards deadlines, not queued items. `pact events triggers`
computes future times from config alone.

Each item has source `event`, kind `schedule.due` occurring at
the scheduled instant, payload `trigger`, `cron` and `timezone`,
`trigger_ref = "trigger <name>"`, no parent, hop 0 and the schedule's
`harness`, `model` and `effort`. `pact events publish` rejects Pact's own kinds
(`schedule.due`, `timer.due`, `staff.ended`), so their provenance is trusted;
`config.ReservedEventKind` lists them, and config rejects event triggers that
select them.

A firing wakeup records its event in the same transaction, with
`triggerRef = "wakeup #<id>"`. A timer yields `timer.due` occurring at
`wake_at`, without a payload. A watch yields `staff.ended` occurring when the
watched run finished (or at firing, for a task that never launched) and a
payload snapshot of the task outcome: `inboxId`, `target`, terminal `status`,
plus `sessionId`, `detail` (first 1000 characters) and staff `report` when
present. Resuming or retrying the task later does not change that snapshot.
Migration `0028` backfills events for wakeups fired before it from the
watched task's current outcome and moves their items from the retired
`wakeup` source to `event`. Triage finds an item's wakeup through
`chief_wakeups.fired_inbox_id`, not its source.

The chief queue claims `manual`, `chief` and `retry` items
before `event` items, oldest first within each group.

## Detached idle shutdown

The daemon stops manual and resumed executions after 30 continuous minutes both
detached and semantically idle (3 seconds for automated inbox executions:
`chief` and named `staff`). Attachment, new work, active MCP calls (`tools/call`,
`resources/read`, `prompts/get`, `completion/complete`, and mutating/blocking
`tasks/*` calls; excluding passive listeners such as `GET` event streams and
`POST` `subscriptions/listen`, notifications, keepalives, and discovery/list
requests), a busy Claude Code session, and unknown activity reset eligibility. A completed
answer waiting for ordinary input is idle, whether or not the operator has read
it. Terminal output and catalogue update times are not activity signals.

Each execution has its own private `/harness/activity` handler.
Ordered native reports carry a work revision, so a missed busy report still resets the interval
on the next idle report. A reporting gap longer than five seconds also resets it.
The next idle report after the deadline reserves shutdown under the same lock
that admits terminal attachments. The harness rechecks its current state before accepting;
new work declines the offer and starts a fresh idle period. During the reservation,
attach/resume reports stopping rather than admitting input or another execution.

Only acknowledged native shutdown permits escalation: the harness gets 20 seconds to exit,
then the daemon cancels the run and performs its existing bounded resource cleanup.
An unacknowledged offer is uncertain, not permission to kill potentially active
work. It is logged and exposed in attachment errors; a later native report can
clear it. Cleanup failures remain in the execution outcome and daemon diagnostics.
The latest execution records `stopReason: "detachedIdle"` and `stoppedAt` (Unix
milliseconds); resuming creates a new execution with neither field set.

Workspace files and private native state are retained. `attach ID` stays live-only
and directs a stopped session to `pact resume ID`. Resume cannot create another execution
until the old run's cleanup finishes; it does not replay input.
There is no automatic pruning or shared-Nix collection.

## Backend binding

Each session starts with an empty `BackendRef`. The adapter reports the first
native conversation reference; the catalogue saves it once. Later reports cannot
change the binding or choose another Pact session. The bridge handler is bound
to the host-selected session ID; the container supplies only an opaque reference.

For Pi, an invocation-specific extension reports the first durable session
file. Empty conversations do not become resume targets. Later native `/new`,
`/resume`, or `/reload` navigation leaves Pact's binding unchanged.
See [Pi integration](pi.md).

For `--harness agy`, Antigravity uses the session's private `~/.gemini` volume.
`pact-agent agy` stages `hooks.json`, `mcp_config.json`, `GEMINI.md`, and bundled
skills on every execution, and supervises `agy` over a local Unix socket.
`pact-agent agy-hook` forwards `SessionStart` (write-once binding once a
non-empty `.db` exists, and `"idle"` when no initial prompt is pending),
`PreInvocation` (first-turn binding fallback, prompt delivery confirmation, and
`"working"`), `PreToolUse` / `PostToolUse` (`"working"`), and `Stop` (`"idle"`
when `fullyIdle` is true).
Cold resume validates `conversations/<backendRef>.db` and passes the saved ID to
`agy --conversation`, never `--continue`. See [Antigravity integration](agy.md).

Claude Code binds the first native session UUID after it writes a transcript in
the private Claude state volume. Cold resume passes that UUID to `claude --resume`,
without replaying the initial prompt. See [Claude Code integration](claude.md).

`pact resume [ID]` resumes the stored reference. Omitting the ID selects the Pact
session with the most recently started execution across all workspaces, ordered
by execution ID rather than finish time. Reattachment does not change that
order. An empty catalogue reports an error.
An already live session reattaches to its native TUI; otherwise the daemon
restores it and starts a new execution. `--detach` resumes without attaching.
An empty reference starts the session's first conversation. A missing or
unavailable saved reference produces a backend error, rather than selecting
another native conversation.

`pact sessions list` shows Pact IDs, harnesses, execution outcomes, catalogue update times, and work summaries, defaulting to active (`starting`, `running`, `stopUnconfirmed`) sessions. Manual sessions display their normalized title; inbox-linked sessions resolve their direct inbox item and originating root item (walking `parent_id`) in batched queries and display `<target> (#<id>): <preview>` or `<target> (#<id> ← #<rootId>): <originating preview>` truncated to 80 runes. `show ID` also exposes the saved reference, linked inbox item and brief preview, and originating root item and preview when different. The JSON field for the harness is `backend`; `--json` on both `list` and `show` preserves all session fields and adds an optional `inbox` object (`id`, `parentId`, `target`, `source`, `status`, `text`, and optional `root` with the same item fields) when the session is linked to an inbox item.
Listing supports `-w`/`--workspace PATH`, `--status STATUS`, `-s`/`--since TIME`, `-a`/`--all`, and `-j`/`--json`. Native thread
listings, combined `ID:THREAD_ID` targeting, and native-title synchronization have
been removed.

## Package boundaries

- `internal/session`: lifecycle, workspace allocation, path and identity checks,
  explicit directory removal, persistent storage preparation, resource naming,
  agent container creation/execution/cleanup (for sessions, setup, and token
  refresh), Nix and DinD startup, host service wiring, and outcome recording.
- `internal/daemon`: execution ownership, start/resume/attach/setup requests,
  terminal input and output, and cleanup after execution or daemon cancellation.
- `internal/state`: SQLite connections, migrations, transactions, and record
  queries/updates for sessions, workspaces, storage, executions, and bindings.
  `state.Open` creates missing catalogue parent directories; it does not inspect
  or manage workspace directories.
- `internal/harness`: Pact-owned launch intent, binding and activity/control payloads.
  Native protocol shapes stay inside the backend adapter.
- `internal/agy`: host setup validation and auth container configuration,
  host-locked token refresh coordination (`HostAuth` on `/harness/agy-auth`),
  access-only/dummy-refresh login and settings projection, narrow container-local
  OAuth token-exchange proxy, per-execution MCP/skills/instructions/hooks
  staging, hook IPC (`agy-hook`), and activity supervisor. It does not invoke
  Docker directly.
- `internal/pi`: native state/configuration mounts, login projection, CLI
  invocation, MCP registration, and binding publication through a Pi extension.
  It does not import the catalogue.
- `internal/claude`: native launch and hook supervision, private state, and a
  host-side subscription refresh broker.
- `internal/hostbridge`: private HTTP transport, routing, access control, and
  listener lifetime. It does not interpret backend payloads.
- `internal/gitbroker` and `internal/httpproxy`: host credential services.
- `internal/docker` and `internal/images`: Docker operations and embedded image inputs.

The runtime holds one persisted session record, including its workspace, storage,
and current execution ID. There is no separate launch bundle or environment
entity/package. Storage properties live on sessions. The retained storage key identifies existing Docker labels and Nix
root paths; it has no independent lifecycle. Old physical root paths retain the
`environments` directory component for compatibility.

## Authentication and boundaries

For agy, `pact setup agy` runs through `pact daemon` (using the shared Nix and
agent container lifecycle without creating a catalogue session or workspace) to
store host-only OAuth credentials and optional `settings.json` under
`<harnessStateRoot>/agy/` (serialized by `auth.lock`). On each start or cold
resume, the daemon refreshes expiring tokens on the host using an isolated
`agy usage` container through `internal/session` with no workspace, Git, or MCP
mounts, then projects the access token, native expiry, token type, routing
fields, and a per-session dummy `refresh_token` read-only into the session
volume alongside mirrored settings. Real refresh tokens and OS keyrings never
enter worker containers. During execution, `pact-agent agy` intercepts only
`POST https://oauth2.googleapis.com/token` carrying that dummy `refresh_token`
via a container-local loopback `HTTPS_PROXY` (passing all other HTTPS hosts
through as raw TCP tunnels without TLS termination) and delegates renewal to
`agy.HostAuth` on `hostbridge` (`POST /harness/agy-auth`), which serializes
host refreshes under `auth.lock`. Cleanup closes the bridge, drains `HostAuth`,
and removes the private host snapshots. See [Antigravity integration](agy.md).

Host Pi authentication and model snapshots are mounted read-only over the
private native state volume. API keys and OAuth access tokens are projected;
OAuth refresh tokens stay on the host. Native expiry checks remain active, so
renew expiring credentials on the host and start another execution to load them.
Session cleanup removes the owner-only temporary snapshots.
Claude Code signs in through the native CLI in an isolated setup container. Workers get
the setup preferences, access token and a dummy refresh token. Under a shared lock, Pact reuses
a newer grant or runs native Claude Code in an isolated container to renew it. See [Claude Code integration](claude.md).
Git private keys and upstream MCP credentials remain on the host behind the
bridge. The Nix daemon has no workspace, private agent state, or credential mounts.
DinD shares only the workspace and its private socket volume.

The configured managed root cannot contain the catalogue, harness state root, or Pact config.
Explicit workspaces are chosen by the operator, but cannot overlap the Claude
host credential directory or contain `oauthDir` with OAuth MCP configured. Back up catalogue, workspace files, and private native volumes together. Missing established private
state requires restoration; a missing shared package cache can be rebuilt.
See [workspaces](workspaces.md) and [Nix storage](nix-storage.md).

## Migration and validation

Migrations retain session IDs, workspace paths, private state volumes, and root
keys. Shared Nix identities are removed from the catalogue; sessions use the
shared runtime service. Existing sessions receive their earliest
recorded native reference, falling back to the earliest non-internal cached thread when necessary. The old
thread catalogue and environment table are removed. Stored Docker/network flags
become `settings.capabilities.dind` and `settings.capabilities.hostNetwork`.
The obsolete environment repair/GC commands have been removed; session startup
prepares its retained resources. Orphaned resources require manual removal.

Codex sessions remain in the catalogue but cannot resume with Pi. Start a new
Pi session with `pact -w PATH` to reuse their workspace files.

Run `./shell p-ci` for formatting, vet, tests, and launcher builds. Native Pi
checks run as part of the suite using real subprocesses and a local completion
protocol endpoint without host credentials or a real model service.
The suite does not require a Docker daemon; container lifecycle and shared Nix
storage still require separate live validation.

Future backends implement the native startup, identity capture, and resume
mapping for this lifecycle. Additional backend interfaces or capabilities should
be added with actual consumers.
