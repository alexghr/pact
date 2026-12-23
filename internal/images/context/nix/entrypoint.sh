#!/usr/bin/env bash
set -euo pipefail

# Nix resolves the Unix peer's UID/GID in the daemon's own user database.
if ! grep -q "^[^:]*:[^:]*:$HOST_GID:" /etc/group; then
  printf 'pact-client:x:%s:\n' "$HOST_GID" >> /etc/group
fi
if ! id "$HOST_UID" >/dev/null 2>&1; then
  printf 'pact-client:x:%s:%s:Pact client:/tmp:/bin/sh\n' "$HOST_UID" "$HOST_GID" >> /etc/passwd
fi

{
  if [[ -n "${PACT_NIX_SUBSTITUTERS:-}" ]]; then
    printf 'extra-substituters = %s\n' "$PACT_NIX_SUBSTITUTERS"
  fi
  if [[ -n "${PACT_NIX_TRUSTED_PUBLIC_KEYS:-}" ]]; then
    printf 'extra-trusted-public-keys = %s\n' "$PACT_NIX_TRUSTED_PUBLIC_KEYS"
  fi
} > /etc/nix/pact.conf
unset PACT_NIX_SUBSTITUTERS PACT_NIX_TRUSTED_PUBLIC_KEYS

exec nix-daemon
