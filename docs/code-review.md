# Code review

Start `pact`, then enter a PR URL and the bundled `review-pr` skill in the native
TUI:

```text
Use the review-pr skill to review https://forge.alexghr.me/ag/pact/pulls/125
```

Add “publish findings” to authorize posting the review. Issue creation is a
separate requested action. Forge access uses the existing MCP connection and
Git broker; upstream credentials remain on the host. Rebuild the launcher with
`./shell p-build` and start a new container to use changed bundled skills.
Existing sessions keep their pinned toolsets.

## Layout

The bundled workflow lives in `internal/images/context/agent/env/skills/review-pr/`
and is exposed through `/etc/pact/skills` (with `/etc/pi/skills` symlinked for
Pi). Its `references/` hold the design, test, and documentation investigation
methods and the publication procedure. These apply to any repository.

Repository policy comes from the target's `AGENTS.md` and any review skill under
`.agents/skills/` that it points to, loaded from the trusted default branch or
an explicitly selected policy revision. Pact's own patterns are in
[`pact-review`](../.agents/skills/pact-review/SKILL.md); they come from Pact PR
discussions and do not apply to other repositories. Changes to patterns are
ordinary reviewed Git changes. Reviewing a PR that introduces rules does not
select those rules as policy; name their commit as the policy revision to try
them.

This is an agent workflow, not an enforcement mechanism. No event-triggered
review or CI gate is installed.

## Evaluating changes

Use fresh sessions and the same source/policy revisions when comparing changes.
Replay historical review snapshots, then their corrected revisions. Preserve the
original PR base/head: the live base field of a closed PR may name a later
target-branch commit, and pre-amend commits can disappear from the forge.

Useful cases are PR 28 for test behavior and README audience, PR 88 for concrete
APIs, PR 104 for approval parsing and cancellation, PR 124 for source scanner
behavior, and PR 249 for duplicated validation, unused schema, and write-path
classification. Test corrected revisions and no-finding outcomes as well as
detection. These are seeded examples, not held-out accuracy measurements.

For an effectiveness study, compare fresh reviews with and without the skills
on the same unseen Pact PR snapshots and unrelated repositories. Track useful
findings, false positives, missed bugs, time/token cost, and whether Pact
preferences leak into other projects.

| PR | Diff base | Reviewed head |
| --- | --- | --- |
| 88, original | `43ab11ff7ef95b53ef22a16f36d849627a3c9aff` | `2e953f582dccc28fcf3620437ebabb3cd029be46` |
| 88, corrected | `43ab11ff7ef95b53ef22a16f36d849627a3c9aff` | `29ac91d9ec510eaeb057f2b749414a7d708744d8` |
| 104, original | `0c7851ad36e9459736876c87522e5dce087cddb2` | `c35fe5469c6b1fb4bb8a4d3bdd439405aa373775` |
| 104, corrected | `2c18e096f3c69ffe48ca1d7e03ae43674108fdb2` | `2c344596924b1abae259d7060fce593580d97052` |
| 107, original | `ca5157c1c148e4efcf9766fe98cfd44ac1fe333e` | `fa2403851d8d4b6c8a51f196b88da5a3d21ec0a3` |
| 107, corrected | `ca5157c1c148e4efcf9766fe98cfd44ac1fe333e` | `6b2d3b1565e29b4031eeb2c76dfe8048c8618426` |
| 124, corrected | `1b8859e196924ed7b6faf425122b30c352b336a9` | `9ca9d355c6cee0ad268a761e3b1d8d538373174a` |
| 249, original | `43e7272d3d234c179599c54d6e97fa13f70d53c0` | `f41041a207f2981b539c9732b1881d107abdd403` |

Run evaluations without publishing. Give reviewers the skill, raw PR/source
artifacts, and scope, without the expected findings. Check missed patterns,
unsupported findings, duplicates, use of prior context, and repository scoping.
Passing `./shell p-ci` and building the bundled Nix package do not demonstrate
review quality.
