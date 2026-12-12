# Host MCP bridge integrations

Pact can expose host-accessible Streamable HTTP MCP servers to the agent while
keeping their credentials in the host process. This document describes the Go
API for adding an integration and how the bridge works.

## MCP configuration

Add named Streamable HTTP MCP endpoints to your Pact `config.yaml`:

```yaml
mcp:
  forgejo:
    url: http://127.0.0.1:3000/mcp
    tokenFile: forgejo-token
  linear:
    url: https://mcp.linear.app/mcp
    oauth: {}
```

`url` is the complete MCP endpoint, rather than a web or REST API URL.
Authentication selects `oauth`, `token` (a literal bearer token), or `tokenFile`
in that order; omitting all three forwards requests without an `Authorization`
header. Optional `headers` adds static HTTP headers to every upstream request
(for example, `X-MCP-Toolsets: default,actions`), and cannot set `Authorization`.
Relative file paths (`tokenFile`, `oauth.clientSecretFile`) resolve
against the config directory; `~/` resolves against the host user's home
directory. Whitespace around tokens and client secrets is trimmed, and line
breaks are rejected. `tokenFile` is checked at startup and read again on every
request to support token rotation. Credentials remain in the host proxy and are
not passed to the container. Keep the config, token files, and OAuth grant
directory outside the mounted workspace.

### OAuth MCP servers

Add an `oauth` block to configure host-side OAuth 2.1 authorization code + PKCE
(`S256`) for a remote Streamable HTTP MCP server:

```yaml
mcp:
  example:
    url: https://mcp.example.com/mcp
    oauth:
      clientId: my-client-id          # optional; omit for Dynamic Client Registration
      clientSecretFile: example-secret # optional; mutually exclusive with clientSecret
      callbackPort: 8766              # optional; redirect URI port (default 8766)
      scopes:                         # optional; overrides discovered scopes
        - read
      clientInfo:                     # optional; sent during discovery initialize probe
        name: pact
        version: 1.0.0
```

Sign in, inspect status, or remove a local grant on the host:

```sh
pact mcp login [--config PATH] example
pact mcp status [--config PATH] [example]
pact mcp logout [--config PATH] example
```

`pact mcp login` discovers Protected Resource Metadata (RFC 9728) and
Authorization Server Metadata (RFC 8414), performs Dynamic Client Registration
(RFC 7591) unless `clientId` is set, and prints the authorization URL. Open the
URL in any browser, approve consent, and paste the final `http://127.0.0.1:<port>/callback?...`
URL from the address bar into the terminal (no local HTTP port is opened, so the
flow works identically over SSH and on headless daemon hosts).

Grants are stored on the host at `<oauthDir>/<name>.json` (default
`~/.local/state/pact/mcp-oauth/<name>.json`, mode `0700` directory and `0600`
atomic temp-file writes, refusing symlinks via `O_NOFOLLOW`). Each grant binds
the server's `url`, configured `clientId`, and `scopes`: changing any of those
requires running `pact mcp login` again, while moving `config.yaml` or changing
`callbackPort`/`clientInfo` keeps the existing grant valid. File-backed
`clientSecretFile` secrets are read dynamically on login and refresh rather than
copied into the grant file.

Running sessions read the grant per request so `pact mcp login` and
`pact mcp logout` take effect immediately. Valid tokens are served without
taking an exclusive lock; expiring or expired tokens coalesce in memory and
serialize across processes on `<name>.json.lock` via `internal/oauth`,
preserving RFC 8707 `resource` parameters and existing refresh tokens when a
provider omits rotation. OAuth endpoints require HTTPS (HTTP is permitted on
loopback only), redirects are disabled, and provider error bodies and secrets
are never logged or returned to the container.

`config.Load` rejects `workspaceRoot` containing `oauthDir`, and session startup
additionally verifies that explicit `-w PATH` workspaces do not contain
`oauthDir` when any OAuth MCP server is configured.

`mcp` is a map of server names to configurations. Add any number of servers using
the same fields; names may contain letters, digits, underscores, or hyphens.
Pact registers each server under its map key. Omit an entry to disable it.

### Tool permissions and role scoping

MCP servers defined under `mcp` carry connection and authentication settings
only; access is controlled centrally under `permissions` in `config.yaml`:

```yaml
permissions:
  mcp:
    allow: &default_mcp
      forgejo: ['^(get|list)_.*$']
      linear:  ['^(list|create)_.*$']
    ask:
      linear:  ['^create_']
  commands:
    ask:
      - '\bgit\b.*\bpush\b'

chief:
  permissions:
    mcp:
      allow:
        alerts: ['^send_message$']

staff:
  bob:
    permissions:
      mcp:
        allow:
          <<: *default_mcp        # inherits linear, overrides only forgejo
          forgejo: ['.*']
  amy: {}                         # inherits top-level permissions
  lexy:
    permissions:
      mcp:
        allow: {}                 # no configured MCP servers
```

- **`permissions.mcp.allow`** is a deny-by-default map from configured server
  name to Go regular expressions matched against that server's upstream tool
  names (without a server or client prefix). Matching is case-sensitive and
  uses normal regex substring matching; anchor with `^` and `$` (for example,
  `^get_issue$` or `^(get|list)_.*$`) to match whole tool names. Omitting
  `allow` (or setting `{}`) exposes no configured servers; mapping a server to
  `[]` disables it (useful with YAML `<<` merges). To explicitly allow every
  tool on a server, map it to `['.*']`.
- Servers absent from `permissions.mcp.allow` (or mapped to `[]`) are neither
  registered in the harness nor reachable through the session's host bridge.
  On mounted servers, `mcpproxy` filters `tools/list` (both JSON and SSE
  responses, including event-stream replay) to hide disallowed tools and
  rejects disallowed `tools/call` requests on the host with HTTP 403 and a
  JSON-RPC error preserving the request ID.
- **`permissions.mcp.ask`** (keyed by server name) and
  **`permissions.commands.ask`** configure best-effort interactive confirmation
  prompts enforced inside the harness (see
  [`README.md#permissions`](../README.md#permissions)). Host `allow` rules are
  never sent to the container and do not disable harness bypass mode when `ask`
  is empty.
- **Role overrides**: Top-level `permissions` applies to ephemeral sessions and
  as the default for `chief` and `staff`. `chief.permissions` and
  `staff.<name>.permissions` override `mcp.allow`, `mcp.ask`, and `commands.ask`
  independently: an omitted field inherits the top-level default, while `{}` or
  `[]` explicitly clears it for that role. Use YAML anchors and `<<` merge keys
  when a role should inherit the default server map and add, override, or
  disable (`[]`) individual servers. All harnesses (Pi, Antigravity, and Claude
  Code) use the same policy. It applies to inbox runs and interactive starts on
  Chief and staff workspaces, and is reapplied from the daemon's profile config
  on cold resume based on the saved workspace. A live execution keeps its
  existing policy; restart the run to apply config edits. Token files continue
  to be read on every forwarded request.
- The Chief's private `pact_chief` tools are unaffected by `permissions.mcp.allow`
  wherever Pact supplies them. Because a restricted Chief can still dispatch
  work to configured staff, it can reach any server exposed to those staff
  members; restrict staff permissions as well when limiting what Chief triage
  can reach indirectly.

Invalid regexes fail config loading and identify the field and index.
Host filtering covers Pact-bridged servers and their tools, not resources or
prompts on a mounted server, tool arguments, or connections the harness or
agent makes independently. Scope upstream credentials when arguments or
non-tool MCP methods must be restricted.

POST bodies must be single, uncompressed JSON message objects, limited to 1 MiB.
The proxy matches JSON field names case-sensitively when inspecting the method,
tool name, and arguments. Invalid JSON, duplicate object names, invalid UTF-8,
JSON-RPC batches, and HTTP upgrade requests are rejected before forwarding.
Other HTTP methods pass through unchanged, including GET for streaming and
DELETE for session cleanup.

## HTTP infrastructure

`internal/hostbridge` owns the private host/container HTTP listener, access
control, path routing, and cleanup. Register handlers with
`hostbridge.Server`. `internal/httpproxy` provides `NewHTTP` to forward requests
to a fixed upstream endpoint and apply host-held credentials via an
`Authenticator` callback. Neither package interprets MCP. `internal/mcpoauth`
implements host-side OAuth discovery, copy-paste login, grant persistence, and
serialized refresh on top of `internal/oauth` and the MCP Go SDK.
`internal/mcpproxy` selects `oauth` → `token` → `tokenFile` authentication via
`NewAuthenticator`, inspects client messages, and enforces tool permissions
before delegating to the HTTP proxy. `internal/session/mcp.go` checks the
explicit workspace boundary for OAuth storage and adapts MCP configuration into
these handlers; `Session.Cleanup` drains and closes OAuth refreshers after
stopping the bridge. The Git broker uses the same bridge as an ordinary HTTP
handler.

Configured MCP servers use `/mcp/<name>`. Container helpers use `/harness/git`
for Git brokering and `/harness/binding` for the initial backend reference. The wrapper
publishes this binding automatically; they are not agent MCP tools. Both route
namespaces share the same listener, authentication, and lifetime.

The container socket path `/opt/pact/mcp.sock` and `PACT_MCP_SOCKET` retain their
historical names but carry all bridge HTTP traffic. `PACT_GIT_URL` and
`PACT_BINDING_URL` supply the helper endpoints; `/_pact/health` remains the health
route. The internal relay script is `host-relay.sh`.

## Transport and lifetime

On Linux, each run creates a private Unix socket under `/tmp/pact-mcp-*` and mounts only
that socket into the container, read-only. A `socat` relay runs as the agent user
on container loopback port 8765. Pact's invocation-specific Pi extension registers
the MCP URLs without writing persistent Pi configuration.
The host listener and active requests close when the run ends, and the container
owns the relay's lifetime.

On macOS with Docker Desktop, Pact instead listens on host loopback and connects
through `host.docker.internal` on a random host port. A random per-session token
in the URL path protects the bridge; only this bridge URL enters the container,
never upstream credentials. The bridge strips the token before forwarding.
The Git broker is always registered, even with no configured MCP servers.

The proxy sends requests to the exact registered endpoint, including its path
and query. It discards client authorization and cookies, applies host headers,
and forwards permitted MCP traffic. Response bodies, including tool discovery,
are passed through unchanged. Streaming, session headers, and request
cancellation are preserved. Upstream credentials are never included in generated
container configuration or proxy error messages. Upstream servers must not echo
credentials in their responses.

## Supported environment

Local Linux Docker daemons use the Unix socket bridge; macOS Docker Desktop uses
the TCP bridge. Remote daemons, Docker Desktop on Linux, stdio upstreams, and
legacy HTTP+SSE transport translation are not supported. OAuth grants and
credentials remain strictly on the host; do not put credentials, token files, or
`oauthDir` inside the mounted workspace.

## Checking an integration

Run `./shell p-ci` for the checks, including a real Unix-socket/relay streaming
test. For a container smoke test on a Linux Docker host, register a test MCP,
rebuild, and verify its tools appear with `/mcp` in an interactive Pact session.
Then run `./pact -w /path/to/workspace -p 'Use example to perform a read-only operation'`
with an appropriate tool request. After each run, check that its container has
exited and its `/tmp/pact-mcp-*` socket directory has been removed.

The suite checks TCP bridge authentication and shutdown over host loopback.
Container-to-host TCP connectivity through Docker Desktop requires separate live
validation.
