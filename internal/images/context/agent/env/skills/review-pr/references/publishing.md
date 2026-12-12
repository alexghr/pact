# Publish a review

Publish only when the task or a standing instruction asks for it. Authorization
to post a review does not cover creating issues.

Before posting, refresh the PR head and target branch and reread reviews and
discussion. If the head or diff base moved, review the new delta first, or
withhold publication and report both revisions. Drop findings another reviewer
has already raised or resolved.

Mark each finding with a key that survives pushes:

```text
<!-- review-finding:OWNER/REPO#PR:SLUG -->
```

`SLUG` is a short kebab-case name for the affected symbol or behavior, prefixed
with the pattern ID when one applies, e.g.
`<!-- review-finding:ag/pact#249:PACT-TEST-001-wakeup-e2e-duplicate -->`. Match
earlier markers and equivalent comments; update an existing agent comment when
possible, otherwise mention its status in the summary rather than repeating it.

Post one comment-only review unless the task asks for approval or changes.
Label it with the short reviewed commit. Lead with findings, each with its
severity. Link sources at the full reviewed commit; for Forgejo use
`/src/commit/COMMIT/PATH#LSTART-LEND`. Use inline comments only if the tool
can bind them to that commit; the Forgejo MCP `create_pull_review` cannot, so
use its summary body.

With no new findings, post one or two sentences: the outcome, the short head,
and only material check failures or validation gaps.

> No new findings at `679fb72`. Dependency check failed on five added modules; live OAuth flow untested.

Leave out policy-file lists, pattern inventories, process narration, and
routine passing checks. On an unchanged rerun, reuse the earlier review.

After posting, read the review back and recheck the head. If a write times out
or is ambiguous, read the forge before retrying; if it still cannot be
confirmed, report publication as uncertain and stop. Finish with the review URL
without repeating its contents.

When follow-up issues are authorized, search for an existing one first. Include
the originating PR or comment, evidence, pattern if any, and suggested outcome.
