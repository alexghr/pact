#!/usr/bin/env bash
set -euo pipefail

if [[ "$(id -u)" == "0" ]]; then
  # remap container uid/gid to host to avoid sudo issues on the host
  if [[ -n "${HOST_UID:-}" ]]; then
    host_gid="${HOST_GID:-$HOST_UID}"
    # the uid/gid might already be taken inside the container (ubuntu is uid 1000 inside the container)
    if ! getent group "$host_gid" >/dev/null; then
      groupmod --gid "$host_gid" pact
    fi
    # I'm taking on some risk here by having two users with the same uid
    usermod --non-unique --uid "$HOST_UID" --gid "$host_gid" pact
  fi

  {
    if [[ -n "${PACT_NIX_SUBSTITUTERS:-}" ]]; then
      printf 'extra-substituters = %s\n' "$PACT_NIX_SUBSTITUTERS"
    fi
  } > /etc/nix/pact.conf
  unset PACT_NIX_SUBSTITUTERS

  pact_group="$(id --group --name pact)"
  chown pact:"$pact_group" /home/pact /etc/pact /etc/pi
  if [[ -n "${PACT_AGENT_STATE_DIR:-}" ]]; then
    mkdir -p "$PACT_AGENT_STATE_DIR"
    if [[ -n "${PI_CODING_AGENT_DIR:-}" && ! -e "$PACT_AGENT_STATE_DIR/settings.json" ]]; then
      cp /opt/pact/pi-settings.json "$PACT_AGENT_STATE_DIR/settings.json"
    fi
    # Native auth and models may be read-only mounts nested in the state volume.
    # Skip symlinks because chown -h fails with EROFS on links into /nix/store.
    find "$PACT_AGENT_STATE_DIR" \
      \( -path "${PACT_AGENT_AUTH_FILE:-}" -o -path "${PACT_AGENT_MODELS_FILE:-}" \) -prune -o \
      ! -type l ! \( -user pact -group "$pact_group" \) -exec chown pact:"$pact_group" {} +
  fi

  exec gosu pact "$0" "$@"
fi

nix_args=(--no-update-lock-file)
installables=(path:/opt/pact/toolset#pact-tools)
if [[ -n "${PACT_PKGS:-}" ]]; then
  read -r -a extra_pkgs <<< "$PACT_PKGS"
  if (( ${#extra_pkgs[@]} > 0 )); then
    nix_args+=(--inputs-from path:/opt/pact/toolset)
    for pkg in "${extra_pkgs[@]}"; do
      installables+=("nixpkgs#$pkg")
    done
  fi
fi
unset PACT_PKGS

exec nix shell "${nix_args[@]}" "${installables[@]}" --command pact-start "$@"
