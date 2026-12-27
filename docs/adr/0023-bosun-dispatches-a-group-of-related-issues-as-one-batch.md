# bosun dispatches a group of related issues as one batch

bosun's dispatch pass ([ADR 0015](0015-bosun-dispatches-and-merges-on-a-timer.md)) picks one
`ready-for-agent` issue at a time, and skips any issue with an open blocker. A graph of related
issues therefore moves one link per merge: `#2`, blocked by `#1`, waits for `#1`'s PR to be
reviewed and merged before an agent even starts on it. Each link costs a separate agent, a
separate review round and a separate cold start on the same context. `/mass-implement` already
does better. One agent implements a DAG of tickets in dependency order, runs independent
siblings in parallel sub-agents, and ships one linear stack. And `task_dispatch` already
dispatches a **batch**: a record with no ref and its own prompt (spec §9.2). Nothing forms the
batch unattended.

So (settled with the developer on 2026-12-20):

- **A group** is a set of `ready-for-agent` issues of one repo, joined by either link:
  - a native "blocked by" between two of them;
  - the same **direct** parent epic. A sub-epic's issues group under the sub-epic, not under its
    ancestors. Blocker links still join issues across sub-epics.

  An epic that spans repos gives one group per repo, because a batch runs in one checkout and
  ships one stack.
- **Membership.** An issue joins only if every open blocker is in the group. An issue blocked by
  an open issue outside it is left out, along with everything that depends on it. The cause can
  be an issue not `ready-for-agent`, in another repo, or untriaged. Each left-out issue waits as
  it does today, and is picked once its blocker closes. This is `/mass-implement`'s own batch
  rule.
- **Size.** A group of two or more issues is dispatched as a batch. A single issue is
  dispatched as today, with `/implement`. `[dispatch] batch_max` caps a batch's members. It is
  optional and has no default: unset means no cap. A larger group sends its first
  `batch_max` issues in dependency order, and the rest form a later batch.
- **Tier.** A batch runs on one harness. If all members share one tier, the batch takes it;
  otherwise the batch takes `complex-implementation`, the tier escalation raises a stuck item
  to ([ADR 0011](0011-a-work-items-tier-routes-it-to-a-harness.md)).
- **Caps.** A batch counts as one agent against `[dispatch] max` and, once in review, as one
  item against `max_in_review`: one agent and one stack, reviewed and merged as one unit.
- **Records.**
  - **The batch record.** It has kind `batch`, no ref, and the repo's `repo`. Its prompt is
    `/mass-implement <owner/repo> #a #b …`, plus a global-context line naming each distinct
    parent epic's URL. A group joined by blockers alone has no such line.
  - **Member records.** Each member keeps its own record, which gains `batch: <id>` and moves to
    `IN_PROGRESS` with the batch.
  - **On the dashboard.** It still lists every ticket, and `refresh` closes each one as its PR
    merges.
- **A group whose member is already running alone** forms no batch around it. Its dependents
  wait until it is in review or merged, then group among themselves.
- **Both trackers.** GitHub's and Linear's listings already carry each issue's blockers, so
  grouping by blocker applies to both. Grouping by parent needs each tracker to read the
  parent, which neither does yet.

## Why

The expensive part of an agent's run is loading the context: the spec, the epic, the code the
tickets touch. Related tickets share most of it. One agent on the whole group loads it once,
and can implement a dependent while its blocker's PR waits on review. The developer reviews one
stack instead of a chain of PRs that trickle in over several days. A shared epic is grouping
enough even without blocker links: `/mass-implement` runs independent siblings in parallel
sub-agents, so a group loses no parallelism, and the shared context is the reason to group.
A ticket that depends on work outside the group cannot be finished in it, so it waits, as it
would have. The batch's tier, caps and records reuse what escalation, `task_dispatch` and the
caps already define, so the batch adds no new state machine.

## Considered options

- **Blocker links only.** Rejected: issues under one epic often have no links between them yet
  share the epic's context, and `/mass-implement` parallelises them anyway.
- **The top-level epic as the group.** Rejected: it would join everything under a large epic
  into one batch, which `batch_max` would then cut up arbitrarily. A sub-epic is a split someone
  made on purpose.
- **Hold the whole group while any member waits on an outside blocker.** Rejected: it stalls
  ready work behind work that cannot start.
- **Split a group by harness when members' tiers differ.** Rejected: it brings back
  one-at-a-time dispatch across the split, for a group whose span of modules is already what
  `complex-implementation` means.
- **A built-in batch size.** Rejected: how much work one agent should take is the developer's
  call, so it lives in their config.
- **Hand the dependents of a running issue to its agent.** Rejected: it needs a way to extend
  a running agent's work, for a case that ends once the lone issue lands.

## Consequences

- Amends [ADR 0015](0015-bosun-dispatches-and-merges-on-a-timer.md): the dispatch pass's pick
  works on groups. A blocked issue is no longer always skipped: it is picked with its blockers
  when they are in its group.
- The tracker interface gains each issue's parent. GitHub's listing reads it from sub-issues,
  and Linear's from the issue's parent.
- `[dispatch] batch_max` is a new, optional setting.
- Records gain the `batch` key, and the record kind `batch` is dispatched unattended for the
  first time.
- A batch's stack goes through the merge pass's policy
  ([ADR 0016](0016-auto-merge-is-a-per-project-policy.md)) like any dispatched stack, since its
  branches name the batch's checkout.

## Amendment: opting out (2026-12-27)

The group is the default, and an issue or a project can refuse it: an issue carrying
`[dispatch] solo_label` (`no-batch` by default; `""` is none) or a project (or owner) with
`dispatch.batch = false` joins no group. A solo issue is picked alone once its blockers close, the
rest of its group forms without it, and its dependents wait until it closes
([#701](https://github.com/firefly-engineering/quartermaster/issues/701)).
