# A harness is a configured agent, and bosun paces each account's quota

[ADR 0011](0011-a-work-items-tier-routes-it-to-a-harness.md) routes a work item's **tier** to a
**harness**, and the config allowed one harness per kind, because `send` found and reused agents
by kind. So one Claude login could not serve a cheap tier and a strong one side by side, and the
classes of work differed by program (claude, omp on GLM) instead of by model and effort. Nor did
anything stop unattended dispatch from spending a plan's quota faster than it renews.

- **A harness is a named agent configuration**: a kind, a command, and its arguments, model and
  effort among them (`claude --model … --effort …`, `agy --model … --effort …`). Several
  harnesses may share a kind. `send` and dispatch match a running agent by **harness name**, so
  an agent started for one harness is never reused for another.
- **Antigravity is a harness kind** (`kind = "antigravity"`, `command = "agy"`): it reports
  OSC 7501 ([#193](https://github.com/firefly-engineering/quartermaster/issues/193)), its
  foreground process is `antigravity`, and it expands `/<skill>` itself. It asks whether to trust
  each new folder, so a harness may name agy's settings file as `trust_file`: a `fresh` dispatch
  trusts its checkout there before the agent starts, and `refresh` drops it with the checkout
  ([#365](https://github.com/firefly-engineering/quartermaster/issues/365)).
- **A task's tier comes from its issue.** Triage writes a `tier:<name>` label when it makes an
  issue `ready-for-agent`; bosun copies it onto the work item. No label, or one naming an
  unknown tier, gives no tier: the item goes to `[tiers] default`.
- **An account is the login a harness draws on**: `account` on a harness, its kind by default,
  so every claude harness shares one quota. An antigravity account has separate pools ("Gemini
  Models", "Claude and GPT models"); a harness may name the one it draws on as `pool`.
- **Pacing.** An account is on pace when, for every window its CLI reports,
  `used ≤ max(elapsed / length + pace_margin, grace)`, where `elapsed` is the time since the
  window's start (its reset minus its length). `pace_margin` is neutral (0) by default. `grace`
  (0.05 by default) is a floor, so that a window that has only just reset is not ahead of pace. A
  window with no reset time, unused or just reset, is on pace. While an account is ahead of pace,
  bosun picks nothing
  whose tier routes to it: one event in `## Bosun`, cleared once it is back on pace. Running
  agents are never stopped, and what the developer starts by hand is never held; `attention`
  shows the account as ahead of pace.
- **Reading usage.** agy reports it: `agy usage --json`, which makes no model call. Claude Code
  passes `rate_limits` only to a session's status line, so `worklog quota record` reads that JSON
  on stdin and keeps the latest reading per account, with its time, in the worklog's cache
  directory; the developer's status line pipes into it. A usage that cannot be read, or a
  reading older than a window's reset, is unknown: bosun dispatches, and says so once per tick.

Partly superseded by [ADR 0024](0024-a-tier-names-its-weakest-model-and-dispatch-picks-the-channel-with-headroom.md): a tier names its minimum model, dispatch picks a channel by quota slack, and a channel, not a harness, names its pool.

## Why

Effort and model are start flags of one program, so a harness with its own arguments expresses a
class of work without a new concept; what had to go was matching agents by kind. A label puts a
task's tier on the task, where triage already decides its shape, instead of on a project or in
whichever agent wrote the item. Quota belongs to a login, not a program, so the policy is per
account. "Use what the plan renews, no faster" is the pro-rated line the developer asked for;
holding picks, as the GitHub budget hold does, keeps the policy's effect visible and reversible.
A plan, a pool, a margin and a tier's harness are the developer's situation: they live in the
developer's config (the nix module's settings), never in quartermaster's defaults.

## Considered options

- **Tier → a `{harness, model, effort}` profile.** Rejected: a profile is a harness with
  arguments, and two layers name the same thing.
- **The tier set by bosun per project.** Rejected: a tier is a property of a task (#267 made the
  project's optional).
- **Reading Claude's usage from `/api/oauth/usage` with the Keychain token.** Rejected: an
  undocumented endpoint, and quartermaster never holds a credential
  ([ADR 0019](0019-rituals-keep-agents-unblocked.md)). That rejection stands for quartermaster
  itself; an optional `[account.<name>] usage_command` the developer names is the way in when no
  live session supplies a status line
  ([ADR 0025](0025-a-fresh-dispatch-can-run-inside-a-playpen-sandbox-and-publishing-stays-outside.md)).
- **Falling back to another account's harness when one is ahead of pace.** Deferred: it changes
  who does the work, a quality call; it can come later as an explicit per-tier fallback.
- **Holding when usage is unknown.** Rejected: one CLI that reports nothing would stop all
  dispatch.

## Consequences

- A status line reading is often missing when nothing runs, so an account may also set
  `token_command`, in place of `usage_command`: its standard output is the subscription's OAuth
  token, with which quartermaster reads `/api/oauth/usage`
  ([#393](https://github.com/firefly-engineering/quartermaster/issues/393)). This revisits the
  rejection above: quartermaster now holds the token for one request, but still reads no stored
  credential and keeps none. The endpoint is undocumented and may change: a response it does not
  understand is a failed read, never a hold.
- Supersedes ADR 0011's "one harness per kind" and its kind-based agent matching; its tier model
  stands.
- A Claude reading is as fresh as the last reply of a session on this machine whose status line
  records it; usage spent on other machines shows up only then.
- The glm routes in existing configs are replaced by hand.
