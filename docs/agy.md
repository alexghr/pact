# Antigravity (`agy`) integration

Pact runs unmodified [Antigravity CLI](https://antigravity.google/product/antigravity-cli)
inside its isolated `pact-agent` container alongside [Pi](pi.md). `internal/agy`
manages host-only OAuth credentials, access-only token projection, per-execution
configuration staging, lifecycle hook IPC, and semantic activity reporting.

## Host harness state and `pact setup agy`

Pact stores host-managed Antigravity credentials and defaults under
`<harnessStateRoot>/agy/` (mode `0700`), separate from `~/.gemini/antigravity-cli/`
and OS keyrings. `harnessStateRoot` defaults to `<stateDir>/harness`
(`~/.local/state/pact/harness` or `$XDG_STATE_HOME/pact/harness`) and is
validated so `workspaceRoot` cannot contain it. Set `defaultHarness` to `"agy"`
or `"pi"` in `config.yaml` to change the default harness when `--harness` is
omitted.

```text
<harnessStateRoot>/
└── agy/                          # mode 0700
    ├── auth.lock                 # host flock synchronizing setup and daemon refreshes
    ├── antigravity-oauth-token   # mode 0600, host-only (access + refresh token)
    ├── cache/
    │   └── onboarding.json       # mode 0600, completed onboarding marker mirrored into workers
    └── settings.json             # optional operator defaults mirrored into workers
```

`pact setup agy` runs through `pact daemon` using the same daemon terminal
attachment and `internal/session` container lifecycle as regular sessions,
without creating a catalogue session, managed workspace, or persistent state
volume:

1. `cmd/pact` validates the harness name and sends a `setup` request over
   `daemon.sock`.
2. `pact daemon` validates the requested config against its storage paths,
   prepares the shared Nix daemon (`session.NewSetup`), and attaches the client
   terminal over the daemon's PTY transport.
3. `Setup.StartTerminal` builds the `pact-agent` image and delegates to
   `agy.Setup`, which acquires the host lock (`auth.lock`) on
   `<harnessStateRoot>/agy/` and runs an isolated TTY container via
   `internal/session` (`docker.CreateContainer`, `docker.AttachTerminal`,
   `docker.RemoveContainer`) with no workspace mount (`tmpfs` at
   `/home/pact/workspace`), empty `tmpfs` at `/home/pact/.gemini/config`, no
   Git/MCP/hooks, `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1`, and
   `<harnessStateRoot>/agy/` mounted read-write at
   `/home/pact/.gemini/antigravity-cli`, executing
   `agy --settings '{"trustedWorkspaces":["/home/pact/workspace"]}'`. Client
   disconnect or daemon shutdown cancels and removes the container before
   releasing `auth.lock`.
4. After a clean exit and container removal, `agy.Setup` verifies
   `antigravity-oauth-token` contains a valid `"consumer"` or `"gcp"` (with
   `project_id` and `user_tier`) login with an access token, refresh token, and
   future expiry, enforces mode `0600`, verifies `cache/onboarding.json` marks
   onboarding complete for that auth method (enforcing `0700` on `cache/` and
   `0600` on `cache/onboarding.json`), and removes transient runtime artifacts
   (`log/`, `conversations/`, `brain/`, and other `cache/` files). If the
   operator exits after signing in but before finishing onboarding, `pact setup
   agy` returns an error while keeping the secured token so rerunning setup
   resumes at onboarding.

## Host-locked refresh and access-only projection

On every new or resumed `agy` execution, `agy.PrepareContainer`:

1. Acquires an OS `flock` on `<harnessStateRoot>/agy/auth.lock`, honoring context cancellation.
2. Reads `<harnessStateRoot>/agy/antigravity-oauth-token` and verifies
   `<harnessStateRoot>/agy/cache/onboarding.json` marks onboarding complete for
   that auth method, failing closed otherwise.
3. When the access token is missing or within 5 minutes of expiry (matching
   `agy`'s own refresh window), runs a 60-second non-interactive container
   through `internal/session`'s daemon-owned `CreateContainer` /
   `StartContainer` / `WaitContainer` / `RemoveContainer` lifecycle with no
   workspace, Git, or MCP mounts executing `agy usage`, then removes the
   container, cleans transient artifacts (preserving `cache/onboarding.json`),
   and verifies the refreshed token has a future expiry.
4. Projects only allowlisted fields into a private per-execution host
   directory (`pact-agy-*`, mode `0700`), excluding the real `refresh_token`
   and unknown fields (`project_id`, `user_tier`, and `region` are included
   when non-empty, such as for `"gcp"` logins). When the host login has a
   refresh token, Pact inserts a random per-session dummy `refresh_token`
   (`pact-refresh-*`) alongside the real `expiry` so `agy` runs its standard
   OAuth refresh flow without ever seeing the host refresh token:

   ```json
   {
     "auth_method": "consumer",
     "token": {
       "access_token": "...",
       "token_type": "Bearer",
       "refresh_token": "pact-refresh-...",
       "expiry": "2026-12-04T11:00:00Z"
     }
   }
   ```

5. Projects allowlisted onboarding flags from `<harnessStateRoot>/agy/cache/onboarding.json`
   into `onboarding.json` and mirrors `<harnessStateRoot>/agy/settings.json`
   (or `{}` when absent) with `"/home/pact/workspace"` ensured in
   `trustedWorkspaces` into the same snapshot directory, then releases `auth.lock`.
   When `permissions.commands.ask` or `permissions.mcp.ask` is non-empty for
   the session, Pact also sets `agentMode: "accept-edits"`,
   `allowNonWorkspaceAccess: true`, and `artifactReviewPolicy: "always-proceed"`
   (clearing any host `toolPermission` override) in the read-only settings
   snapshot; rule evaluation is handled solely by Pact's `PreToolUse` hook
   rather than projecting rules into `agy-settings.json`.
6. Mounts the session's persistent state volume read-write at `/home/pact/.gemini`,
   the projected token read-only at
   `/home/pact/.gemini/antigravity-cli/antigravity-oauth-token`, the projected
   onboarding state read-only at `/opt/pact/agy-onboarding.json`, and the mirrored
   settings read-only at `/opt/pact/agy-settings.json`, with
   `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1`, and returns a per-session `agy.HostAuth`
   handler that `internal/session` mounts on `hostbridge` at `/harness/agy-auth`
   (passed to the container as `PACT_AUTH_URL`). Session cleanup closes
   `hostbridge`, waits for any active `HostAuth` refresh via `HostAuth.Close()`,
   and removes the host snapshot directory.

### Live in-session OAuth token renewal

Because worker containers never receive the host `refresh_token`, long-running
sessions renew expiring access tokens transparently through two cooperating
components:

- **Container loopback OAuth proxy (`internal/agy/oauth_proxy.go`)**: When
  `PACT_AUTH_URL` and a projected dummy `refresh_token` are present,
  `pact-agent agy` starts a loopback proxy (`127.0.0.1:<ephemeral>`) with an
  ephemeral in-memory ECDSA CA appended to the container's system CA bundle in
  a private temp file, launching `agy` with `HTTPS_PROXY`, `SSL_CERT_FILE`, and
  `NO_PROXY` (`localhost,127.0.0.1,::1,host.docker.internal`).
  - For `CONNECT oauth2.googleapis.com:443`: terminates TLS with the ephemeral
    leaf cert and inspects HTTP requests. Only `POST /token` with
    `grant_type=refresh_token` matching the session's dummy `refresh_token` is
    intercepted and exchanged via `POST $PACT_AUTH_URL` on `hostbridge`,
    returning `{access_token, token_type, expires_in}` (never a real
    `refresh_token`). Any other request to `oauth2.googleapis.com` is forwarded
    over real TLS verified against the unmodified system CA bundle.
  - For all other `CONNECT <host>:<port>` targets: performs raw TCP pass-through
    tunneling inside the container's network namespace without TLS termination,
    keeping end-to-end TLS intact for `daily-cloudcode-pa.googleapis.com`,
    `cloudcode-pa.googleapis.com`, `www.googleapis.com`, and user tools.
- **Host coordinator (`internal/agy/host_auth.go`, backed by `internal/oauth`)**:
  `POST /harness/agy-auth` coalesces concurrent container requests in memory
  (including `agy`'s dual CLI and language-server token sources) and serializes
  host refreshes across all live sessions under `<harnessStateRoot>/agy/auth.lock`.
  - If `<harnessStateRoot>/agy/antigravity-oauth-token` already clears the
    5-minute refresh leeway (e.g., another session just refreshed or the
    operator ran `pact setup agy`), it returns the fresh access token
    immediately without spawning a refresh container.
  - Otherwise it runs the isolated `agy usage` refresh container once,
    verifies the rotated token clears the 5-minute leeway and preserves the
    session's `auth_method`, enforces a 30-second backoff on failures or
    unrotated exits to prevent container spin loops, and computes host-relative
    `expires_in` seconds so container/host clock drift does not trigger tight
    refresh loops. If host renewal fails (e.g., revoked refresh token), run
    `pact setup agy` on the host; the next renewal request recovers immediately.

## Per-execution container staging

Before launching `agy`, `pact-agent agy` validates and refreshes container-local
state under `/home/pact/.gemini/`:

- **Cold resume validation**: When `options.BackendRef` is set, verifies
  `/home/pact/.gemini/antigravity-cli/conversations/<backendRef>.db` is a
  non-empty regular file (rejecting path traversal) and fails closed otherwise.
- **`antigravity-cli/cache/onboarding.json`**: Copied on every execution from
  `/opt/pact/agy-onboarding.json` (mode `0600`) so `agy` skips first-run
  onboarding while keeping `cache/` writable.
- **`config/mcp_config.json`**: Written on every execution from `options.MCP` (or
  `{"mcpServers":{}}` when empty) using Antigravity's Streamable HTTP schema:

  ```json
  {
    "mcpServers": {
      "forge": {
        "url": "http://127.0.0.1:8765/mcp/forge"
      }
    }
  }
  ```

- **`config/GEMINI.md`**: Rewritten on every execution as a combined file
  appending `options.SystemPrompt` (which always includes Pact session metadata,
  including on cold resume) to `/opt/pact/agent-instructions.md`, or symlinked
  to `/opt/pact/agent-instructions.md` when `options.SystemPrompt` is empty.
- **`config/skills`**: Symlinked to `/etc/pact/skills` so bundled skills load alongside
  repository `.agents/skills/`.
- **`config/hooks.json`**: Generated per execution pointing all five lifecycle hooks
  (`SessionStart`, `PreInvocation`, `PreToolUse`, `PostToolUse`, `Stop`) at
  `pact-agent agy-hook <event> <socketPath>` (flat handler arrays for
  `SessionStart`, `PreInvocation`, and `Stop`; matcher-grouped arrays for
  `PreToolUse` and `PostToolUse`).

When no `ask` rules are configured, `agy` runs with `--dangerously-skip-permissions`.
When `ask` rules are configured, `--dangerously-skip-permissions` is omitted so
`agy`'s interactive confirmation cards apply. Both modes pass optional
`--model`, `--effort`, `--settings /opt/pact/agy-settings.json`, and either
`--conversation <backendRef>` (on resume) or `--prompt-interactive <prompt>`
(on fresh launch, never on resume).

## Hook IPC, binding, and detached idle shutdown

`pact-agent agy` supervises `agy` on the container PTY and listens on a private
Unix socket (`0600` in a `0700` temp directory). Each hook invocation runs
`pact-agent agy-hook <event> <socketPath>`, reads Antigravity's stdin JSON,
sends the normalized event as `POST http://pact/hook` over that Unix socket, and
writes the JSON reply (`{"decision":"auto_approve"}` or `{"decision":"ask",...}`
for `PreToolUse`, `{}` for all other events):

```json
{
  "event": "Stop",
  "conversationId": "ec33ebf9-0cba-4100-8142-c61503f6c587",
  "fullyIdle": true,
  "terminationReason": "NO_TOOL_CALL"
}
```

Key supervisor invariants:

- **Root conversation filtering**: Hooks belonging to child subagents
  (`rootConversationId` set and differing from `conversationId`) or to a
  different conversation than the bound `backendRef` are acknowledged without
  mutating root binding, state, or revision (`PreToolUse` still evaluates
  configured `ask` rules and replies with `ask` or `auto_approve`).
- **Write-once binding**: `SessionStart` posts `{backendRef, initialPrompt: false}`
  to `/harness/binding` once a non-empty `conversations/<conversationId>.db`
  file exists; otherwise `PreInvocation` binds on the first turn so empty
  sessions never become unresumable targets. Later `/new` or `/resume`
  navigation does not rebind the Pact session.
- **Prompt delivery confirmation**: When launched with an initial prompt, the
  first `PreInvocation` for the bound conversation ID posts
  `{backendRef, initialPrompt: true}` once, marking `inbox_items.delivered_at`.
- **Semantic activity and idle shutdown**:
  - Starts in `"unknown"` and heartbeats `/harness/activity` every second with
    serialized monotonic `sequence` numbers and concise transition `detail`
    metadata (such as `Stop(fullyIdle=false, reason=...)`).
  - `SessionStart` transitions `"unknown"` to `"idle"` when no initial prompt
    is pending (promptless starts and cold resumes) so detached idle shutdown
    applies.
  - `PreInvocation` and `PostToolUse` bump `revision` and report `"working"`.
  - `PreToolUse` evaluates `options.Permissions` (`permissions.commands.ask`
    and `permissions.mcp.ask` Go regexes) against `run_command` (`CommandLine`)
    and `call_mcp_tool` (`ServerName` + `ToolName`):
    - Matching `ask` replies `{"decision":"ask",...}` and transitions activity
      to `"blocked"` (tracked by `toolCall.id` so concurrent auto-approved tool
      calls do not clear it), keeping detached sessions alive and recording the
      transition in daemon activity logs until the matching `PostToolUse`,
      `PreInvocation`, or `Stop` clears the state.
    - Unmatched calls reply `{"decision":"auto_approve"}` and report `"working"`.
  - `Stop` bumps `revision` and transitions to `"idle"` only when
    `fullyIdle == true`; otherwise it remains `"working"`.
  - On `Control{Shutdown: true}`, the supervisor rechecks under its mutex that
    `state == "idle"` and `revision` has not advanced. If work raced the reply,
    it declines the offer with a fresh report; otherwise it acknowledges
    `state: "stopping"` and sends `SIGTERM` to `agy` (leaving the 20-second
    forced escalation window to the daemon), returning cleanly when `agy` exits
    0, exits 143, or terminates from `SIGTERM` while the parent context is
    active.
  - On non-idle exit, the supervisor sends a final `"unknown"` report so a manual
    quit racing a daemon offer is not mistaken for an unacknowledged idle stop.

## Validation

Run `./shell p-ci` (`CI=1`) for deterministic checks without Docker or real
Google credentials. `internal/oauth` covers POSIX `flock` + `O_NOFOLLOW`
locking, refresh coalescing / backoff / `Close()` draining, `Refresher.Handler`,
and `oauth.Refresh` no-redirect / TLS / redaction behavior. `internal/agy` covers
access-only and dummy-refresh projection, `HostAuth` integration (`auth_method`
pinning, `pact setup agy` recovery, `Close()` draining), narrow OAuth proxy
dummy-refresh interception, non-dummy pass-through (including `Connection: close`,
redirect pass-through, and untrusted-upstream `502`), raw TCP `CONNECT`
tunneling, `runWithPaths` proxy env wiring and CA cleanup, onboarding validation
and staging, `settings.json` mirroring and workspace trust, transient artifact
cleanup, cross-FD `flock` + concurrent refresh serialization, `mcp_config.json`
/ `GEMINI.md` / `skills` / `hooks.json` staging, cold resume `.db` validation,
and full `RunHook` -> Unix socket -> supervisor -> `httptest.Server` binding,
activity, revision-race, and `SIGTERM` idle-shutdown flows using a real child
subprocess.

Live Docker, `pact setup agy` OAuth login on macOS and Linux, concurrent host
`agy usage` refresh, Git broker operations, and interactive `agy` permission
prompts require separate manual validation.
