# Attention reads triage candidates and bosun's events from the note

[ADR 0014](0014-attention-is-read-from-rex.md)'s `attention` lists blocked panes, `question:`
items and *Decisions for you*. Issues needing triage, `stuck:` items and bosun's events also wait
on the developer, and reached no list. `attention` still reads only rex and the note; what it
needs from trackers and from bosun is written into the note first:

- **Triage.** `refresh` lists each project's triage candidates and keeps them as items of a new
  bucket, *Triage*: unlabeled open issues, `needs-triage`, a Linear issue in its team's `triage`
  workflow state, and a `needs-info` issue whose reporter commented after the last triage
  comment. A private task is a candidate by its labels alone (ADR 0017). `refresh` moves an item
  to `DONE` once its issue no longer qualifies.
- **Stuck.** Every `WAITING` item whose summary starts `stuck:` is listed, with its tier: an
  escalated one still waits on a human to start its dispatch (spec §9.2).
- **bosun's events.** A project's pass failing, a `max_in_review` hold and a failed triage
  dispatch become one item per kind and project in *Decisions for you*, upserted through the
  worklog CLI under a stable id, and moved to `DONE` by a later tick once the condition clears.

## Why

`refresh` already calls every tracker and is the reconcile-on-read step
([ADR 0003](0003-no-daemon-reconcile-on-read.md)); bosun is optional, so triage found only by
bosun would vanish for anyone not running it. Calling trackers from `attention` would make a
quick local read slow and fallible. A bucket of its own keeps many routine triage items from
burying real decisions.

## Considered options

- **`attention` calls the trackers.** Rejected for the reasons above.
- **Triage candidates in *Decisions for you*.** Rejected: they are many, and resolve by their
  labels rather than by the developer's word.
- **A Part per bosun event.** Rejected: one per tick grows the note without bound; a stable item
  id deduplicates.

## Consequences

- A *Triage* bucket joins the fixed buckets.
- Amends ADR 0014: `attention` gains the triage, stuck and event kinds.
- Amended by [#761](https://github.com/firefly-engineering/quartermaster/issues/761): a GitHub
  issue with sub-issues and no state label, an epic parent, is not a candidate.
- Amended by [ADR 0034](0034-jira-is-a-tracker-and-a-ticket-stays-in-its-project.md): a Jira ticket is a
  candidate only when it is labelled `needs-triage` or `needs-info`.
- Amended by [ADR 0019](0019-rituals-keep-agents-unblocked.md): `attention` also lists
  due rituals, from the note's *Rituals* section.
- Amended by [#802](https://github.com/firefly-engineering/quartermaster/issues/802): `attention` gains the
  kind `publish held`, a run whose publish the signing agent has held for longer than
  `[refresh] held_after`, and bosun one event for each such run, `publish-held-<id>`. Both read the
  record's `hold_overdue`, which `refresh` stores because a Bases view has no config to apply the
  threshold with ([ADR 0022](0022-the-dashboard-says-what-to-do-next.md)); the event closes once the
  record no longer says it.
- Amended by [ADR 0036](0036-bosun-prepares-what-runs-start-from-and-prunes-it.md): a project's `template` event may ask
  nothing of the developer. While bosun has the image prepared, it is listed all the same, so that the dashboard says why
  work is late.
