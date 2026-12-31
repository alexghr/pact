# Session Nix storage

Each session has a private agent-state volume. All sessions use the Docker volume
`pact-nix` and persistent daemon container `pact-nix` in the selected Docker
context. The shared store is a rebuildable package cache, separate from retained
conversation history and workspace files.

## Resource ownership and recovery

The catalogue records each session's private state volume and ownership key before
creating its resources. Shared Nix infrastructure has no catalogue entry or
per-session reference. The launcher prepares it and passes runtime access to
new and restored sessions.

Pact does not serialize provisioning or cleanup across launcher processes; run
these operations sequentially. Builds from different sessions can run
concurrently through the daemon. The daemon has an ownership label and Docker's
`unless-stopped` restart policy. Session shutdown leaves it running.
Agents mount all of `/nix` read-only and use `NIX_REMOTE=daemon` over its Unix socket.
On Docker Desktop for Mac, the socket and named volume stay inside Docker's Linux
VM; neither is a macOS bind mount. Only the daemon container changes the store
and its database, and the daemon coordinates client builds and downloads.

The daemon image extends pinned upstream `nixos/nix` with service configuration.
Its context hash identifies the compatible daemon revision, independently of
tools and skills. Upstream Nix supplies its unprivileged build accounts. Nix
build sandbox is disabled.

## Initial agent shell

The Ubuntu agent image includes a bootstrap Nix client from Ubuntu's `nix-bin`
package and the pinned `flake.nix` and `flake.lock` from
`internal/images/context/agent/env`. After mapping the host UID/GID and preparing
private state, the entrypoint runs:

```sh
nix shell path:/opt/pact/toolset#pact-tools --no-update-lock-file --command pact-start ...
```

The client evaluates the flake inside the agent container and asks the shared
daemon to build or substitute missing outputs. Existing outputs are reused.
There is no launcher-side tool build, source copy into the daemon, or shared tool
profile. Sessions using different toolsets can coexist; starting a session does
not change tools in running agents.

`pact-start` exposes that toolset's skills at `/etc/pact/skills` (linked at
`/etc/pi/skills` for Pi) and extension
manifest at `/etc/pi/extensions.json`, starts the host relay and Git integration,
and executes the requested agent command. These links are private to the
container. Tools, skills, and extension entrypoints are pinned together. Updating them
requires rebuilding the launcher and starting a new agent container, but does
not change the daemon image.

The agent inherits the initial shell's `PATH` and can use ordinary `nix shell`,
`nix develop`, and `nix build` commands for project dependencies. Pact does not
create session GC roots or redirect user profiles into the shared volume.

## Global packages

Operators can configure a top-level `pkgs` list in `config.yaml` with nixpkgs
attribute paths (such as `nodejs_24`, `corepack`, `kubernetes-helm`, `opentofu`,
or nested paths like `python3Packages.pytest`) to expose their `bin/` executables
on `PATH` in every agent session. Only `bin/` is added to `PATH`: library-only attributes
such as `python3Packages.requests` add nothing, and the container's language
runtimes cannot import libraries from `pkgs` (for example, the agent's `python3`
cannot import `python3Packages.pytest`, though its `pytest` CLI in `bin/` is on
`PATH`).

When `pkgs` is non-empty, `Session.StartTerminal` passes the space-separated
list to the agent container via `PACT_PKGS`. `entrypoint.sh` appends
`--inputs-from path:/opt/pact/toolset` and `nixpkgs#<pkg>` installables after
`path:/opt/pact/toolset#pact-tools` in its `nix shell
--no-update-lock-file` invocation, then unsets `PACT_PKGS`. This resolves
packages against the pinned `nixpkgs` revision in
`internal/images/context/agent/env/flake.lock` with pure evaluation
(`allowUnfree = false`) and no flake registry lookup or custom cache links.

The first session after enabling or changing `pkgs` (or after garbage
collection) downloads or builds missing closures through the shared daemon,
streaming Nix progress directly to the session terminal. Subsequent sessions
reuse the store outputs from the shared daemon without re-downloading. Because
`path:/opt/pact/toolset#pact-tools` precedes the `nixpkgs#<pkg>` installables
in the same `nix shell`, `PATH` is ordered as project shells (`devenv` /
`nix shell`) → `pact-tools` → global `pkgs` (in configured order) → base
container paths. Bundled tools in `pact-tools` (such as `git`, `jq`, `curl`,
`nix`, and `ripgrep`) cannot be shadowed by `pkgs`, and overlapping entries
within `pkgs` (such as `nodejs_24` and `corepack`) coexist with earlier entries
taking precedence. Ephemeral `pact setup` and auth-refresh containers do not
set `PACT_PKGS`. Changes to `pkgs` take effect on the next session launch or
cold resume without restarting `pact daemon`.

## Custom binary caches

Operators can configure additional Nix binary caches globally under `nix` in
`config.yaml`:

```yaml
nix:
  substituters:
    - https://cache.example.com/main
    - https://devenv.cachix.org
  trustedPublicKeys:
    - cache.example.com-1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=
    - devenv.cachix.org-1:w1cLUi8dv3hnoSPGAuibQv+f9TZLr6cv/Hm9XgU50cw=
  netrcFile: ~/.config/nix/netrc
```

Entries append to Nix's built-in `https://cache.nixos.org/` defaults via
`extra-substituters` and `extra-trusted-public-keys` in `/etc/nix/pact.conf`
(loaded from `/etc/nix/nix.conf` with `!include /etc/nix/pact.conf`).
Substituters must be absolute `http://` or `https://` URLs without whitespace,
control characters, URL userinfo, or `#` fragments (optional Nix store query
parameters such as `?priority=30` are accepted). Trusted public keys must have
the `<name>:<base64>` format encoding a 32-byte Ed25519 key. Key names (the
prefix before `:`) must be unique: Nix indexes trusted public keys by name, so
key rotation requires distinct names (for example, `cache.example.com-1` and
`cache.example.com-2`). Validation errors report only the field index and
reason without echoing rejected values.

`netrcFile` is optional and points to a host regular file (symlinks are
followed; relative paths resolve against the config directory and `~/` expands
to the host user's home; the file must not be inside `workspaceRoot` and must
not exceed 1 MiB) containing credentials for authenticated private caches
(such as a private Attic cache).

Because all sessions share one `pact-nix` daemon and `/nix/store`, binary cache
trust and pull credentials are global rather than per-profile or per-session:

- `pact-nix` receives `PACT_NIX_SUBSTITUTERS`, `PACT_NIX_TRUSTED_PUBLIC_KEYS`,
  and (when `netrcFile` is set) `PACT_NIX_NETRC_FILE=/etc/nix/netrc`. Before
  starting the container, Pact copies the host file's contents directly into
  `pact-nix` at `/etc/nix/netrc` (`root:root`, mode `0400`) via an in-memory
  `docker cp` tar stream (avoiding host bind mounts, temp files, and env-var
  exposure). The daemon entrypoint writes `extra-substituters`,
  `extra-trusted-public-keys`, and `netrc-file` into `/etc/nix/pact.conf`
  before starting `nix-daemon` (then unsets the variables).
- Agent containers (including `pact setup` and auth-refresh runs) receive only
  `PACT_NIX_SUBSTITUTERS`, written by the root entrypoint to
  `/etc/nix/pact.conf` before dropping privileges to `pact`. Keeping
  `extra-trusted-public-keys` and `netrc-file` daemon-only avoids `nix-daemon`
  warnings for untrusted clients and ensures private cache pull tokens never
  enter agent containers, while mirroring `extra-substituters` keeps
  `nix config show` accurate and prevents client `--option extra-substituters`
  calls (such as `devenv`) from dropping globally configured caches.

`pact-nix` records a SHA-256 fingerprint of `nix` (including the contents of
`netrcFile`, when configured) in its `me.alexghr.pact.nix-config` container
label. Daemon reconciliation is serialized across session launches, cold
resumes, and `pact setup`, and each run reserves the prepared Nix configuration
until its agent/setup container and any auth-refresh containers have been
removed. When `nix` or the contents of `netrcFile` change, the next session
launch, cold resume, or `pact setup` verifies that no in-process session or
setup reservation is active and no other container uses the `pact-nix` volume
(re-checking after ensuring the Nix image is built). If idle, Pact removes only
the inspected `pact-nix` container ID (preserving the `pact-nix` volume) and
recreates it with the updated cache settings without restarting `pact daemon`.
If another run or container is active, launch stops with an error instead of
interrupting active sessions.

## Garbage collection

Pact does not run or schedule Nix garbage collection. The daemon sets
`min-free = 0` to disable space-pressure collection. Do not run manual GC while
agents are active: the daemon's PID namespace cannot see agent processes, and
Pact does not root their dependencies. If space runs out, free space outside the
store or stop all agents before collecting it.

Private agent state and workspace files survive collection, but package
dependencies may need downloading or rebuilding on resume.

## Recovery and upgrades

Private state provisioning flags distinguish interrupted setup from established
session storage. Missing established private state volumes require restoration
from backup. Keep the catalogue and private-volume backups together, and use
the same Docker context when restarting a session.

If the shared Nix volume is absent, startup recreates it from upstream Nix's
initial store. The agent's first shell rebuilds or downloads its tools and project
dependencies as needed. This does not replace private conversation history.
Docker ownership labels identify Pact resources: the shared volume's label is
its name; a private volume's label is its session storage key.

If the daemon container's image hash differs from this Pact's expected revision,
launch stops with both image references and leaves the existing daemon alone.
Use a matching Pact or finish active sessions before a controlled daemon upgrade.
For configuration changes using the same upstream Nix base, remove **only the
daemon container** and retry with its volume. Changing the pinned upstream Nix
base additionally requires a checked store bootstrap update, since an existing
volume does not receive Docker's initial image copy again.

Older Pact releases used shared tool profiles, skill links, and session roots.
This version no longer uses them; existing links remain in an upgraded cache.
Randomly named legacy Nix containers and volumes are not adopted or removed.
Retire old resources manually after the sessions using them have stopped.

## Validation

The CI suite does not run Docker/Nix storage integration checks. Validate live
storage changes with disposable Docker volumes: check initial and nested Nix
shells, source builds through the daemon, shared package reuse, global `pkgs`
resolution and post-GC rebuild, custom `nix` binary cache substitution and
idle-only daemon reconfiguration, private state, read-only store mounts, daemon
compatibility, and rebuilding a deleted package cache. Remove only the
disposable resources created for validation.
