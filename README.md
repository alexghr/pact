# Pact

Pact runs [Pi](https://pi.dev) (the default), [Antigravity CLI](https://antigravity.google/product/antigravity-cli), or [Claude Code](https://code.claude.com/) in isolated containers.

## Running sessions

Build with `./shell p-build`, then run `./pact daemon` in a separate terminal
(or as a background process). In another terminal:

```sh
./pact                      # Create and attach to an interactive session
# Enter a prompt, then press Ctrl-] to detach while it works.
./pact attach 42            # Reattach using the printed Pact session ID
./pact start --harness agy --model flash --effort low  # Start Antigravity instead of Pi
./pact -d                   # Create a session without attaching yet (--detach)
./pact start -d -p "Review PR <link>" # Start work before attaching
./pact start --staff bob    # Talk to Bob in his persistent workspace
./pact start --chief        # Work with the Chief at its persistent desk
```

`pact start` is an alias for starting a new session. Both accept `--harness agy|claude|pi`, workspace, model,
effort, config, DinD and host-network flags. `--model` and `--effort` use the
selected harness’s native values; omit them to use its defaults. Add `--prompt TEXT` (or `-p TEXT`)
to submit an initial task in the native TUI, with or without `--detach`.
Detached starts return the Pact ID without waiting for the model. Attach to the
same session to inspect startup errors or continue the conversation. The initial
task is not replayed on resume or native navigation. Prompt text is task input,
not a shell command. Ctrl-C reaches the harness. Ctrl-] only disconnects the terminal.

Use `--staff NAME` or `--chief` with either `pact` or `pact start` to open an
interactive session using a profile from the daemon's config. Staff names are
case-sensitive. These flags cannot be combined with each other or with
`-w`/`--workspace`. Pact creates the profile workspace if needed and uses its
role prompt and harness, model, and effort defaults. Override them with the
usual flags; switching harnesses drops the profile's model and effort defaults.
A busy profile workspace rejects new starts and cold resumes, and queued inbox
work waits for the live session to exit. If upgrading from a version without
these shortcuts, restart the daemon with the updated binary before using them.

Interactive Chief sessions can inspect staff, inbox items, and wakeups, dispatch
work, leave notes or questions in the human inbox, dismiss a specific queued
item by ID, and schedule or cancel wakeups. Actions take effect immediately:
there is no parent inbox item or required triage decision. Cold resume keeps
the workspace and conversation but does not re-inject the role prompt or the
private `pact_chief` tools.

Detached manual and resumed sessions shut down
gracefully after 30 continuous minutes of genuine idleness; automated inbox runs
(Chief of Staff triage and named `staff` sessions) shut
down after 3 seconds of idleness once their turn settles. Attached sessions,
active work, and live approvals/dialogs are exempt; terminal silence alone is
not idle. Workspace files and the saved conversation remain. Reopen a stopped
session with `pact resume 42`; `pact attach 42` is live-only and gives the
resume command if it has stopped. Opening never replays a prompt.
`pact sessions show 42` exposes the stop reason and time.

For Antigravity, with `./pact daemon` running, run `./pact setup agy` once to
sign in and complete onboarding inside an isolated daemon-managed container,
storing host-only credentials and onboarding state under
`<harnessStateRoot>/agy` (default `~/.local/state/pact/harness/agy`, separate
from personal `~/.gemini/` and OS keyrings). On each start or cold resume, Pact automatically refreshes expiring tokens on
the host and mounts only a short-lived access token (with a per-session dummy
refresh token), completed onboarding marker, and mirrored `settings.json`
read-only into the worker container; real refresh tokens never enter worker
containers. Running sessions renew expiring access tokens automatically on the
host as needed, including while detached, without stopping or resuming the
session. If renewal fails, run `./pact setup agy` on the host and retry in the
same conversation. Antigravity sessions receive configured MCP servers, bundled
skills, container instructions, and detached idle shutdown. See
[Antigravity integration](docs/agy.md).

For Claude Code, run `./pact setup claude`, sign in with your subscription,
configure your preferences, and exit Claude. Then run
`./pact start --harness claude --model sonnet --effort medium`.
Pact keeps the real refresh token out of worker containers. See
[Claude Code integration](docs/claude.md).

For Pi, configure providers on the host in `~/.pi/agent/auth.json` and
`~/.pi/agent/models.json`. Pact snapshots these files for every new execution;
host Pi settings, extensions, and packages are not copied. API keys and ChatGPT
OAuth access tokens are supported. OpenAI renewal requires Pi 1.5 or newer
available as `pi` on the daemon's host PATH. ChatGPT credentials renew as
needed, including while detached; refresh tokens never enter the container.
If renewal fails, check the host network and `pi auth check --provider openai`,
reconnect ChatGPT using host Pi `/login` if needed, then retry in the same
conversation. No stop/resume is required for routine OpenAI renewal.

`--model` passes its value directly to Pi. For a custom provider named
`local-llama` with a model named `gpt-oss-20b`:

```sh
./pact --model local-llama/gpt-oss-20b --hostnet
```

`--hostnet` lets Pi reach a model server bound to host loopback, such as
`http://127.0.0.1:8080/v1`. Docker Desktop requires host networking to be enabled.
Omit `--model` to use Pi's model selection. See [Pi integration](docs/pi.md)
for configuration and credential lifetime details.

The daemon keeps live sessions in memory and replays up to 1 MiB of raw
terminal output on attachment. Screen restoration, especially after a resize,
is experimental. One terminal can attach to each session. Build and startup
diagnostics appear in the daemon terminal; daemon logs write timestamped
structured records to stderr (default `text` format at `info` level; pass
`--log-level debug|info|warn|error` or `--log-format text|json` to `pact daemon`
to adjust). Stopping the daemon stops its agent
containers; workspace files and saved conversations remain. A daemon restart
does not recover live sessions. All session and setup execution runs through the daemon.

## Inbox

An inbox item can be an observation, an instruction, or a question for the
operator. Submit items from any directory, even without a running daemon.

```sh
pact inbox add "The build took 40 minutes."
pact inbox add --target bob "Fix the backend API timeout."
pact inbox add --reply 1 "Yes, go ahead."
pact inbox list
pact inbox list --target human
pact inbox list --parent 1
pact inbox list --since today
pact inbox list --status interrupted
pact inbox list -a
pact inbox show 1
pact inbox dismiss 1
```

`add` prints the saved item ID. Submissions default to `--target chief` and
`source = "manual"` (optional `--target chief|human|<staff>`, `--parent ID`
or `--reply ID` to link to a parent item, `--harness`, `--model`, and `--effort`
override the target and execution settings). To retry a submission idempotently,
pass `--request-key KEY` before the text. The same key, target and text return
the original ID; changing the target or text is an error. `list` shows active
(`queued`, `running`) items by default; pass `-a`/`--all` for all statuses,
`--parent ID` to list all direct children of an inbox item, `--status STATUS`
(repeatable or comma-separated) to filter by status, or `-s`/`--since TIME`
(`today`, `yesterday`, durations like `2h` or `7d`, `YYYY-MM-DD`, or RFC3339) to
show items created since that time across all statuses. `dismiss ID` marks a
`queued` inbox item `dismissed`. All inbox commands accept `--config PATH`;
`list` and `show` also accept `--json`.

### Events

Local scripts and other connectors report what happened with
`pact events publish`. An event becomes a signal for Chief, unless
[triggers](#triggers) filter its source, and Chief decides whether to dismiss
it, handle it, dispatch staff or ask the operator.
It writes to Pact's state directly, so the daemon need not be running; queued
events are triaged once it is.

For example, a nightly cron job that reports a failing test run:

```sh
#!/usr/bin/env bash
set -euo pipefail
log=$(mktemp)
trap 'rm -f "$log"' EXIT
if ! make -C ~/src/app test >"$log" 2>&1; then
  jq -n --rawfile log "$log" '{repo: "~/src/app", command: "make test", logTail: ($log | .[-4000:])}' |
    pact events publish --kind ci.failed --source home-ci \
      --key "nightly-$(date -u +%F)" --payload-file -
fi
```

`publish` prints the saved inbox item ID; inspect it with
`pact inbox show ID` (or `--json`), and follow Chief's decision with
`pact inbox list --all` or `pact inbox list --parent ID`.

`--kind` and `--source` are required names (lowercase letters, digits, `.`,
`_` or `-`, at most 64 characters). `--key` is required and identifies the
event within its source (single line, at most 128 characters):
republishing the same source and key returns the original ID without queueing
anything, even after Chief has handled it, while a new key is a new signal.
Republishing a key with a different kind or payload is an error. Payloads are
compared as compacted JSON bytes: whitespace outside strings is ignored, but
member order matters, so serialize retries the same way.
`--occurred-at` (RFC3339) defaults to now; the first delivery's time is kept.
`--payload-file` reads a JSON object (or `-` for standard input) of at most
16 KiB and 16 levels of nesting, stored compacted. Chief treats the payload as
observed data, not instructions. Invalid input, including an explicitly empty
flag value, is rejected without queueing anything.

Events have `source = "event"`, always target `chief` with Chief's default
execution settings, and wait behind operator items in the `chief` queue. No
target, execution setting or parent can be supplied, and payload fields never
select one.

#### Triggers

To hear only about selected events from a noisy source, name them under
`triggers` in `config.yaml`:

```yaml
triggers:
  pactReviews:
    source: private-forge
    kind: review.changes_requested
    match:
      repository: ag/pact
    prompt: Decide whether the review needs follow-up.
```

Once any trigger names a source, that source's events are queued for Chief only
when a trigger, or a watch Chief set (see below), matches. `publish` prints the item ID for a match; for a miss it
prints nothing on stdout and reports the event as ignored on stderr. Events from
sources without triggers are delivered as above. An event matches when its
source and kind are equal and every `match` field equals the payload's
top-level field of that name (string, integer or boolean; exact match, so
`12` matches the number `12` but not the string `"12"` or `12.0`). Publish
numeric IDs above 2^53-1 as strings, since Chief cannot watch larger numbers
exactly. The signal text lists each matching trigger (with its prompt) and watch (with its note),
so overlapping matches still yield one item. Trigger names use ASCII letters,
digits, `-` or `_` (at most 32 characters); prompts are at most 500 characters.
Unknown fields and invalid values are rejected when the config loads.

`publish` reads the config each time, so trigger edits apply to the next
publish, whatever the event's `--occurred-at`. Already queued items are
unaffected, and republishing a delivered event returns its original ID whatever
the triggers are now. An ignored event leaves no record, so republishing it
after a trigger change can deliver it.

A trigger with `cron` instead of `source` and `kind` is a schedule: the daemon
queues its `prompt` as Chief's instruction at the times the cron expression
selects in `timezone`. Each occurrence is a fresh Chief turn of kind `schedule.due`, behind operator
items like other signals. `harness`, `model` and `effort` optionally override
the Chief settings for it, as `pact inbox add` would:

```yaml
triggers:
  deskMaintenance:
    cron: "30 7 * * 1-5"   # 07:30 on weekdays
    timezone: Europe/London
    prompt: Tidy the desk notes and archive finished work.
    effort: low
```

`cron` has five fields: minute, hour, day of month, month and day of week
(0-6 from Sunday, or `SUN`-`SAT`). Each is `*`, a number, a range `1-5`, a step
`*/15` or `1-30/5`, or a comma-separated list of these; for example
`0 9 * * 1,5` runs at 09:00 on Mondays and Fridays and `0 8 1 * *` on the first
of each month. As in standard cron, when both day fields are restricted, a day
matching either runs. `timezone` is an IANA name such as `Europe/London` or
`UTC`; `cron`, `timezone` and `prompt` are required. Daylight-saving changes can
skip a run or repeat a local time.

Schedules are best-effort reminders. With Chief configured, the daemon checks
the config about every 15 seconds. New or changed schedules start from the
next occurrence. Pact doesn't catch up after downtime or guarantee exactly
one run across restarts or clock changes. Once queued, the item waits for
Chief like any other inbox item, even across a restart.

Set `disabled: true` on any trigger to stop it without deleting it. A disabled
event trigger still filters its source. `pact events triggers` lists configured
triggers and the next scheduled times, calculated from the config without a
running daemon. Use `--json` for scripts.

The daemon runs independent per-target schedulers (`chief` and configured
`staff` targets, at most one running execution per target).
Starting a manual session does not create an inbox item, but an interactive
Chief can queue items using its tools.

To enable Chief of Staff triage for `target = "chief"` items, add a `chief`
block to `config.yaml`:

```yaml
chief:
  harness: agy
  model: gemini-...
  effort: low
  maxDispatchesPerTurn: 3     # default 3
  maxHumanMessagesPerTurn: 1  # default 1
  prompt: |-
    Prefer drafting a design doc or draft PR for actionable tasks;
    dismiss noisy alerts.
```

When `chief` is configured, the `chief` scheduler claims the next queued
`chief` item (operator items first, then signals such as fired wakeups, oldest first
within each group) and runs a fresh Chief session in a persistent workspace
(`<workspaceRoot>/chief` by default, or `chief.workspace`) with a private
`pact_chief` MCP server (`mcp.pact_chief` is reserved). On each turn, Chief may
inspect live staff and inbox state and records one outcome:

- **Complete directly**: marks the `chief` item `completed` with a summary in
  `detail` after Chief handles a small, non-code task directly without queueing
  follow-up.
- **Dispatch**: atomically completes the `chief` item and inserts
  `1..maxDispatchesPerTurn` queued child items (`parent_id` set to the `chief`
  item, `source = "chief"`) for configured `staff` names
  (with optional `harness`, `model`, and `effort` overrides), plus up to
  `maxHumanMessagesPerTurn` optional `[note]` or `[question]` items in the
  operator's `human` inbox (`pact inbox list --target human`).
- **Request human input**: atomically completes the `chief` item and inserts a
  queued blocking `[question]` child item for `target = "human"`
  (`source = "chief"`) waiting in the operator's human inbox
  (`pact inbox list --target human`).
- **Dismiss**: marks the `chief` item `dismissed` with the reason in `detail`.

Use `pact inbox show ID` to inspect lineage (`Parent` and `Children`), target,
source, status, linked session ID, launch and delivery confirmation, and
`Detail`, and `pact resume SESSION_ID` to attach or reopen an inbox session.

To route Chief dispatches (or direct `pact inbox add --target <name>` items) to
named persistent staff profiles, configure a `staff` map in `config.yaml`:

```yaml
chief:
  harness: agy
  model: gemini-...
  effort: low

staff:
  bob:
    description: Owns project Foo backend and API changes
    harness: pi
    model: gpt-...
    effort: high
    prompt: |-
      Keep changes small and include targeted tests.
  lexy:
    description: Owns QA, test suites, and release verification
    harness: agy
    workspace: ~/workspaces/lexy
```

Each staff entry supports `description`, optional `harness` (`"pi"`, `"agy"`, or `"claude"`,
falling back to `defaultHarness` then `"pi"`), `model`, `effort`, `prompt`
(appended to that member's system prompt), and `workspace` (defaulting to
`<workspaceRoot>/staff/<name>`). Staff names must start with an ASCII letter or
digit, contain only ASCII letters, digits, `-`, or `_`, and cannot match
reserved target names (`chief`, `human`) or another staff name
case-insensitively. Each staff member must have a distinct canonical workspace
path (and cannot share `chief.workspace`).

When `staff` is configured:
- The Chief receives the staff roster with each member's description, defaults,
  and live availability (idle, busy, or unconfirmed, active task/session brief,
  queued previews and count, and most recent terminal outcome) and routes each
  dispatched child item to a named staff member (`target = "<name>"`),
  optionally overriding `harness`, `model`, or `effort`.
- Different staff members execute concurrently, while items for the same staff
  member run strictly FIFO one at a time in their persistent workspace; each
  automated run shuts down after 3 seconds of idleness once its turn settles,
  freeing its container and unblocking queued items for that staff member.
- Dispatches create ordinary resumable Pact sessions so `pact attach ID` and
  `pact resume ID` work as usual. Starting `pact -w` or resuming a different
  stopped session on a busy staff workspace is rejected, and any live manual or
  resumed session on a staff workspace pauses inbox dispatch for that staff
  member until it stops.

Chief `dispatch` requires at least one configured staff member; when `staff` is
omitted or empty, Chief can still handle items directly (`complete`), request
human input (`needs_human_input`), or `dismiss` them.

Chief can request a one-shot wakeup when a dispatched task ends by setting
`watchNote` on that task. For sources named by an event trigger in
`config.yaml`, Chief can also watch for one future event from that source, such
as a particular pull request merging, instead of polling. A watch can select
any kind published by such a source, not only the kinds its triggers name; the event it
matches is delivered as a follow-up to the item that set the watch, once,
even if triggers also match it. Staff inbox runs can optionally leave a short report
about liberties taken or questions they resolved themselves. Inspect it with
`pact inbox show ID` or filter on `report` in `pact inbox list -a --json`.
Reports supplement PRs, issues, comments and interactive sessions. They only
reach Chief on a requested wakeup. The private MCP name `pact_staff` is reserved.
See [session management](docs/session-management.md) for details.

Items interrupted by a daemon stop or crash become `interrupted` on restart.

## Sessions

Run `pact` for an interactive session in a fresh managed workspace. Use
`pact -w PATH` to supply an existing directory. Pact retains workspace files,
private agent state, and launch settings between runs. Pact uses Nix shells
behind the scense to give agents access to all the tools they need to achieve
their tasks. The Nix store is shared between all Pact sessions so that storage
space is used efficiently.

Each new session prints its Pact ID. Find sessions from any directory with
`pact sessions list`, or inspect one with `pact sessions show 42`. Both show the session’s harness (`backend` in JSON) and accept
`--config PATH` and `--json`. For inbox-driven sessions, `sessions list` summarizes the target, inbox item lineage (e.g. `cleo (#87 ← #85)`), and a bounded preview of the originating request instead of the raw session title; `sessions show` displays both the linked inbox item and originating root item when present (and `--json` exposes them under an additive `inbox` object). `sessions list` shows active (`starting`, `running`, `stopUnconfirmed`) sessions by default; pass `-a`/`--all`
for all sessions, `--status STATUS` (repeatable or comma-separated) to filter by status, `-s`/`--since TIME` (`today`, `yesterday`, durations like `2h` or `7d`, `YYYY-MM-DD`, or RFC3339) to show sessions updated since that time across all statuses, and `--workspace PATH` to filter by workspace.
The catalogue defaults to `~/.local/state/pact/store.sqlite`; managed workspaces
default to `~/.local/state/pact/workspaces/`. `XDG_STATE_HOME` overrides
`~/.local/state`.
Set `databasePath`, `workspaceRoot`, `harnessStateRoot`, `oauthDir`, and optional
`defaultHarness` (`"pi"`, `"agy"`, or `"claude"`) in `~/.config/pact/config.yaml`
(or the file selected by `pact --config PATH daemon`) to choose other locations
and defaults:

```yaml
databasePath: ~/.local/state/pact/store.sqlite
workspaceRoot: ~/.local/state/pact/workspaces
harnessStateRoot: ~/.local/state/pact/harness
oauthDir: ~/.local/state/pact/mcp-oauth
defaultHarness: pi
```

Relative paths resolve against the config directory. The managed workspace root
must not contain the database, harness state root, OAuth grant directory, or
Pact config. For `-w PATH`, you choose everything exposed to the agent, except
that workspaces must not overlap the Claude host credential directory, and
may not contain `oauthDir` when OAuth MCP servers are configured.

The daemon selects storage locations at startup. Other client configs must use
the same `databasePath` and `workspaceRoot`, and `<harnessStateRoot>/claude` must
resolve to the same directory. Restart the daemon to change these locations.

Existing catalogues are not moved automatically. To keep an older installation,
set `databasePath` to its existing `sessions.db` and `workspaceRoot` to its existing
workspace directory. Saved sessions retain their recorded workspace locations.

A Pact session binds once to the agent's initial native conversation. Run
`pact resume` to resume the Pact session with the most recently started execution
from any directory, or `pact resume 42` to select a session. If it is still running, resume reattaches
to its native TUI. Otherwise, it starts a new execution using its saved harness, model,
reasoning effort, Docker-in-Docker and host-network capabilities, workspace, and
private state. New executions use current host configuration for Pi, Git and MCP;
`--config PATH` selects another config file with matching storage locations.
Live reattachment keeps the execution's existing configuration. Use `pact resume 42 -d` to resume
without attaching, then enter follow-up prompts after attaching.

Native `/new` and `/resume` navigation
does not change the Pact session's saved backend reference. Pact does not list
native threads or select the most recently used native conversation. A session
with no backend reference starts its first conversation on its next run. An
unavailable saved conversation causes a native resume error.

Sessions created with Codex cannot resume through Pi. Start a new session with
`pact -w PATH` to reuse their workspace files.

The daemon records execution outcomes and removes temporary agent/DinD
containers and socket volumes on exit or handled cancellation. Shared Nix
storage and private session state remain. A hard crash can leave running
containers and unfinished records: stop/remove stray resources manually with
`docker rm -f` and `docker volume rm` before resuming. Pact does not lock writers
or recover previous executions; interrupted prompts are not replayed.

## Bundled skills and extensions

The container includes [Graphene](https://github.com/alexghr/graphene) and its
`graphene-stacked-prs` skill. Nix pins the CLI and skill to the same source revision
in `internal/images/context/agent/env/flake.lock`.

Bundled skills are listed in `internal/images/context/agent/env/flake.nix` and exposed through
`/etc/pact/skills` (linked at `/etc/pi/skills` for Pi). To add or remove one, edit the `skills` list (and add any
required tools to `pact-tools`), then rebuild the launcher with `./shell p-build`.
Bundled Pi extension entrypoints are declared in the adjacent `extensions` list
and loaded from immutable Nix store paths. Host extensions, settings, and packages
are not copied. Project extensions in `.pi/extensions` retain Pi's native discovery
and project-trust checks.

Each agent starts in a Nix shell using its pinned toolset. Sessions share cached
package outputs, while each container keeps its own tools and skills. Tool updates
apply to newly started containers and do not change the daemon image.

Project skills in `.agents/skills` inside the Git clone remain available through
Pi's normal skill discovery.

To review a PR, start `pact` and enter
`Use the review-pr skill to review https://forge.example.com/team/project/pulls/123`.
The bundled review skills use the target repository's review policy. Include
“publish findings” to post a review through your configured forge connection.
See [code review](docs/code-review.md) for policy setup and review behavior.

## Git

Configure a Git identity in `~/.config/pact/config.yaml`. Pact keeps the private
SSH key on the host and brokers Git transport and signing; the agent uses normal
`git clone`, `git commit`, `git fetch`, and `git push` commands.

```yaml
git:
  name: Pact Agent
  email: agent@example.com
  sshKey: ~/.ssh/pact_ed25519
  allowedRemotes:
    - ssh://forgejo@forge.example.com/team/project
```

Add the server's verified host key to the host's `~/.ssh/known_hosts` before use.
The Git broker always starts but only works when properly configured. Only the
listed repositories can use the host key. Edit `git.allowedRemotes` on the host
during a session to change access for the next Git operation. The config is
refreshed from disk on every request.

After adding or changing the Git identity, the agent can run
`pact-git-sign --refresh` inside the container, then use Git normally. The command
is safe to repeat and requires no restart.

## MCP

Configure MCP forwarding with named entries under `mcp` in your Pact config. See
[the MCP bridge documentation](docs/mcp-bridge.md) for endpoints, credentials
(`oauth`, `token`, or `tokenFile`), and tool permission regexes. For OAuth MCP
servers, run `pact mcp login [--config PATH] NAME` on the host (and
`pact mcp status` or `pact mcp logout NAME` to inspect or remove local grants):
grants are stored host-only under `oauthDir` (default `~/.local/state/pact/mcp-oauth`),
refresh automatically on the host, and take effect immediately in running
sessions without entering containers. Use `allowedTools` to allow specific
upstream tool names; other tool calls are denied on the host.

## Permissions

Optionally configure top-level `permissions.ask` in `config.yaml` with Go
regular expressions to pause for confirmation before matching agent shell
commands or MCP tool calls (`<server>/<tool>`):

```yaml
permissions:
  ask:
    commands:
      - '\bgit\b.*\bpush\b'
    mcp:
      - '^linear/create_'
```

Detached idle shutdown does not interrupt pending approvals. Run
`pact attach <id>` to answer the native approval prompt. Pact allows unmatched
calls across all three harnesses. Claude can still request user input or
enforce native restrictions. With no rules, Pi adds no approval
prompts and Antigravity and Claude Code start in bypass mode. See
[Pi integration](docs/pi.md#tool-approvals) and [Claude Code integration](docs/claude.md).

These prompts are a best-effort guardrail, not a security boundary. Keep hard
limits on the host with `mcp.<name>.allowedTools`, `git.allowedRemotes`, and
upstream IAM/RBAC.
