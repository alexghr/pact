# Claude Code integration

With the daemon running, sign in once using your Claude subscription.
Then start or queue a Claude Code session.

```sh
pact setup claude
pact start --harness claude --model sonnet --effort medium
pact start -d --harness claude -p 'Review the latest changes'
pact inbox add --target bob --harness claude 'Review the latest changes'
```

Set `defaultHarness`, `chief.harness`, or `staff.<name>.harness` to `claude`
to select it in config. `--model` takes a native model alias or ID. `--effort`
takes a native effort level (`low`, `medium`, `high`, `xhigh`, or `max` in the
packaged CLI); availability depends on the model. Omitting either uses Claude
Code's defaults. Pact uses the interactive CLI for attached and detached runs,
not Claude Code's `-p` print mode.

## Subscription login

Run `pact setup claude` to open Claude Code in an isolated container with
an empty workspace. Complete onboarding, sign in with your Claude subscription,
choose preferences with `/config`, then use `/exit`. Rerun setup to change
preferences. Exit promptly because setup holds the login lock used by workers.

Pact keeps this profile under `<harnessStateRoot>/claude/profile`. It never
reads your personal `~/.claude` or macOS Keychain. Setup and all workers must
use the same resolved `<harnessStateRoot>/claude` directory as the daemon.
Restart the daemon to change it. A workspace cannot include or be inside
this directory.

New and resumed workers receive the current access token and expiration with
an execution-specific dummy refresh token. When native Claude Code requests
a refresh, Pact intercepts only the matching exchange with the dummy token.
Inference stays on Claude Code's normal connection to Anthropic. A worker
can read and use its access token until expiration, but does not receive the
real refresh token.

The worker sends a SHA-256 digest of its locally saved access token to the host.
Under a shared lock, Pact reuses a newer grant even if an earlier renewal
response was lost. Otherwise it runs `claude auth status --text` in an isolated
auth container. Claude Code decides when to refresh and saves the replacement
credentials. After an early `401`, Claude Code may leave the grant unchanged.
In that case Pact returns a temporary failure and throttles retries.

If the underlying subscription login expires or refresh fails repeatedly, run
`pact setup claude` again and retry in the same session. Stop existing Claude
workers before switching accounts. See Anthropic's
[authentication docs](https://code.claude.com/docs/en/authentication.md) and
[credential-use policy](https://code.claude.com/docs/en/legal-and-compliance.md#authentication-and-credential-use)
before enabling subscription credentials. Pact does not use `setup-token`.

## Operator preferences

Pact copies the setup profile's `settings.json` into the private worker volume
on every start and resume. New sessions also inherit `.claude.json`, with
Pact setting the onboarding flags and replacing project state with trust for
the mounted workspace. Resumed sessions keep their own `.claude.json`.

Workers can read both snapshots, including account metadata. Use this profile
only for settings you trust in every worker. Hooks and environment values in
`settings.json` also apply to workers. Keep secrets out of both files.

To hide attribution, merge this into `<harnessStateRoot>/claude/profile/settings.json`:

```json
{"attribution": {"commit": "", "pr": ""}}
```

## Workspace and resume

Claude Code stores transcripts and CLI state in the session's private volume.
Pact excludes project and local settings files from the workspace. It
loads its configured MCP servers, bundled skills, and container instructions.
Host Git and MCP credentials remain behind their respective brokers.

With no `permissions.commands.ask` or `permissions.mcp.ask` rules, Claude Code
starts in native bypass mode inside the worker without a confirmation dialog.
This applies to new and resumed sessions.
With rules configured, the adapter asks for confirmation on
matching Bash and MCP calls. It also asks if it cannot identify the command
or MCP target. Pact explicitly allows other ordinary tool calls. Claude still
handles plan mode, interactive questions and mandatory native checks.
Attach to respond to approvals. This is a best-effort guardrail;
use host Git and MCP policy for hard restrictions.

Once the initial native conversation is saved, `pact resume ID` reopens it by
UUID. Native `/clear` and `/resume` do not change the Pact binding.

Another `Stop` hook can ask Claude to keep working. Before reporting idle and
again before accepting shutdown, Pact checks that Claude's own
`sessions/<pid>.json` reports the active conversation as idle. Missing or
unreadable status prevents automatic shutdown. An `Interrupt` ends only the
matching prompt. A `StopFailure` makes an idle exit fail unless a later turn
succeeds.
