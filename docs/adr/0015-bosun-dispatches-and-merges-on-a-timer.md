# bosun, a second tool, feeds agents and merges on a timer, one pass at a time

Every dispatch so far starts with a human. The developer wants agents kept fed across
projects without that. This is the suite's second tool
([ADR 0009](0009-quartermaster-is-the-suite.md)), **bosun**: its own binary, `bosun.toml`
and `programs.quartermaster.bosun`. It is off unless installed and enabled.

`bosun tick` is one pass, run by a launchd agent or a systemd user timer the home-manager
module installs, every few minutes. A pass:

0. **Refreshes** the note first (`worklog note refresh`): merged work is `DONE`, finished
   tabs closed, their slots free.
1. **Merges** what [ADR 0016](0016-auto-merge-is-a-per-project-policy.md) allows.
2. **Unblocks** before it adds: an `IN_REVIEW` item whose PR has failing CI or new review
   comments is re-dispatched to its checkout first.
3. **Dispatches** new work while slots are free: `ready-for-agent` issues from each
   configured project's tracker ([ADR 0013](0013-linear-is-a-second-tracker.md)), in this
   order: issues an objective of today's note names, then tracker priority, then the
   project's configured weight. It never picks `ready-for-human`: that label is the
   supervised mode. Each pick becomes a work item in *Agent queue*, then a `fresh` dispatch.
4. **Holds back**: global and per-project caps count the live `fresh` dispatch markers in
   today's note. When the human-gated `IN_REVIEW` items reach a threshold, the pass
   dispatches nothing new.

bosun writes the note only through `worklog note` (`upsert`, `dispatch`, `refresh`, …): the
CLI is the interface between the two tools, as `gh` and `rex` are for the worklog.

## Why

A timer running a one-shot pass keeps [ADR 0003](0003-no-daemon-reconcile-on-read.md)'s
shape: no socket, no lifecycle, no state outside the note, the trackers and rex. ADR 0003
already allowed "a separate process that calls the same engine". A second binary keeps the
worklog usable alone, with nothing running in the background, and keeps automation the
developer opts into out of a tool every agent calls.

Driving the worklog through its CLI means every note write bosun makes is one the worklog
already checks, through the lock, check, rename and commit of
[ADR 0006](0006-mutations-lock-check-rename-commit.md).

## Considered options

- **A `worklog` subcommand.** Rejected by the developer: it puts background automation in
  the tool every harness loads.
- **A daemon with its own store.** Rejected: a second source of truth (ADR 0003).
- **Importing the worklog's packages.** Rejected: it couples two tools' internals; the CLI
  is already the stable surface.

## Consequences

- ADR 0009's deferred move is owed now: packages one tool uses move under that tool
  (`worklog/`, `bosun/`); a package both use, such as the tracker clients and the rex
  client, stays in `internal/`.
- A pass that finds a dispatch still running does nothing to it. Two passes overlapping
  are serialized by a lock file under bosun's state directory.
- Every action a pass takes lands in the note, so the day's jj history shows what bosun did
  and when.
- Amends ADR 0003: a scheduled process acts without a human asking.
- Amended by [#782](https://github.com/firefly-engineering/quartermaster/issues/782): the issues of the
  profile the developer has in force rank between those an objective names and the tracker's priority,
  and the developer may switch new dispatches off ([bosun.md](../bosun.md#profiles)).
- Amended by [#790](https://github.com/firefly-engineering/quartermaster/issues/790): a failed
  implement pick is backed off per issue (and a project's picks after two consecutive failures on
  distinct issues, probing one pick per wait); a first retry keeps its rank, and a due retry that
  has failed repeatedly ranks below untried and first-retry work, while unsettled objectives keep
  their place above non-objectives ([bosun.md](../bosun.md#order), [bosun.md](../bosun.md#caps)).
- [ADR 0035](0035-trunk-is-fetched-where-it-is-used-when-the-developer-asks.md) keeps fetching trunk out of a
  pass: the dispatches that it starts do so, when the developer asks for it.
