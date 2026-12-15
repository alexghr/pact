#!/usr/bin/env bash
set -euo pipefail

base=${PACT_CI_BASE:-origin/main}
if ! base=$(git merge-base HEAD "$base"); then
  printf 'Cannot find README.md baseline. Fetch origin/main or set PACT_CI_BASE.\n' >&2
  exit 1
fi

if ! git diff --quiet --no-renames "$base" HEAD -- ':(top)README.md'; then
  printf 'CI blocks README.md changes to protect human-operator documentation. These changes require explicit operator attention.\n' >&2
  exit 1
fi
