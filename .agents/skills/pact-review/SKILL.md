---
name: pact-review
description: Supply Pact-specific review patterns and examples learned from ag/pact PRs. These patterns do not govern other repositories running inside Pact.
---

# Pact review patterns

These patterns apply to `ag/pact` at `forge.alexghr.me`, the codebase whose Go module
is `github.com/alexghr/pact`. Resolve repository identity through the forge and
Git metadata; the checkout's directory name is insufficient. Do not apply them
to another repository just because Pact runs the session.

Use `review-pr` for the workflow; this skill supplies its policy. Read
`AGENTS.md` at the selected policy revision for current conventions.

| Concern | Pattern reference |
| --- | --- |
| Ownership, APIs, control flow, validation, approval contract | [Design](references/design.md) |
| Test behavior and use of real components | [Tests](references/tests.md) |
| Documentation audience and protocol examples | [Documentation](references/docs.md) |

Patterns focus investigations; they are not exhaustive. Cite the pattern ID in
a finding and its marker whenever a pattern informed it.

## Checks

Run `./shell p-ci --report FILE` with `PACT_CI_BASE` set to the recorded diff
base. `p-ci` covers dependencies, package layout, new cmd test files, config
YAML naming, direct Docker commands, formatting, build, and tests; report its
failures as check results, not findings. Optional real SSH, Docker, and agent
integrations have their documented prerequisites; report what actually ran.

## Maintaining patterns

When the operator raises a reusable concern that the agent review missed, add or
extend a pattern in a follow-up change, linking the comment as its source. Keep
PR-specific acceptance, rejection, and deferral in the PR discussion.
