# The dashboard says what to do next

[ADR 0021](0021-work-items-are-records-and-the-day-is-a-journal.md) made the dashboard a base over
the records. A glance at it should answer one question: can the developer step out, do they owe
quick feedback to unblock agents, or do they need a design session? It does not:

- **Many open records have no action.** A record's ▶ is its `run`, set only when it gets a
  prompt, so a decision, a triage, an event or a `WAITING` record has nothing to click, though
  each waits on the developer.
- **Next misses what waits.** *Next* holds only the records ranked by hand, so a green PR waiting
  on review never shows in it unless someone ranks it.
- **No view but *Backlog* shows the project**, and nothing shows how full the pipeline is or how
  much of each account's quota is left
  ([ADR 0020](0020-harnesses-are-configured-agents-and-accounts-are-paced.md)).
- **Every opted-in project is always on.** Working on one project for a day means editing
  `bosun.toml`.

So (settled with the developer on 2026-12-20, epic
[#349](https://github.com/firefly-engineering/quartermaster/issues/349)):

- **Every open record has an action.** `worklog send <vault> <date> <id>` dispatches by the
  record as it is at click time: an `IN_REVIEW` record opens the review flow (below); a record
  with a prompt sends it, as before; any other opens an agent of the `design` tier's harness in
  the project's workspace, primed with the record (title, summary, ref, body) and told to start
  a discussion. Every open record gets a `run` URL. The dashboard shows it through a formula
  column with an arrow-style label (`🔍 review`, `▶ <route>`, `💬 discuss`), never the raw URL.
- **Next is derived**, ranked: PRs waiting on review (`IN_REVIEW`), then `question:` and
  `stuck:` records, then decisions and triage, then the records ranked by hand. `next: N`
  stays, as an optional pin.
- **The review action** opens `tuicr pr <url>` in a rex pane: in the worker's tab when its agent
  is alive, else in the project's workspace. Once tuicr exits, comments go back to the worker
  (re-dispatched `fresh` on the same checkout when it is gone) and the record returns to
  `IN_PROGRESS`; no comments asks `merge? [y/N]` in the pane, and only `y` merges (`merge-async`
  on a stack's top PR). `refresh` then moves the record to `DONE`.
- **The pulse.** bosun rewrites a generated callout at the top of `Dashboard.md` each tick: the
  pipeline (agents running against the cap, queue depth, PRs in review), what is on the developer
  (quick and deep), the budgets (per account: each window's use against its elapsed time, and its
  reset), and a verdict, `AFK ok`, `quick unblock` or `design session`. A CSS snippet styles the
  state badges and tables. *Waiting on you* splits into **Quick feedback** and **Design
  session**; a record is deep when its tier is `design` or `architecture`, or its summary is
  `stuck:`.
- **Active projects are set from the dashboard.** A generated `Projects.md` holds one boolean
  property per project, named `owner/repo` (`true` or `false`; a missing key means active). bosun skips an inactive project, dispatching and merging
  nothing for it, and the views filter its records out. `bosun.toml` stays the allow-list: the
  checkbox only narrows it.
- **Every view shows the record's `repo`.**

## Why

The developer's question is about the whole pipeline, so the answer is computed where the
whole pipeline is known, by bosun each tick, and put first on the page. A record that waits on
the developer and has no action is a dead end: the cheapest next step, an agent primed with the
record and told to discuss it, is always available, so every record gets one. Dispatching at
click time, from the record's state and body, keeps one URL per record that stays right as the
record moves, and lets a view label it from properties alone. A PR waiting on review is the most
common thing that blocks an agent, so it leads *Next* without anyone ranking it; ranking by hand
remains for what the derived order cannot know. Quick and deep feedback need different blocks
of time, so they are different views. A project's switch belongs where the developer looks
during the day; the config file stays the bound of what bosun may ever touch.

## Considered options

- **Next ranked by hand, with bosun ranking it.** Rejected: a second writer of `next`, racing
  the developer's ranks, for an order that a formula over the state and summary gives.
- **A `run` only on records with a prompt.** Rejected: it is today's behaviour, and the records
  without one are the ones waiting on the developer.
- **A gauge plugin instead of a generated callout.** Rejected: a plugin to install and keep
  working, and it would read the vault, not bosun's caps and the accounts' quota, which only
  bosun knows each tick.

## Consequences

- Amends [ADR 0021](0021-work-items-are-records-and-the-day-is-a-journal.md): *Next* is derived
  and `next` is a pin; `run` is on every open record, not only a prompted one; *Waiting on you*
  is two views; `Dashboard.md` has a generated pulse block, and `Projects.md` is generated
  beside it.
- `worklog send` needs no prompt: it dispatches by state, and a record with no prompt costs a
  `design`-tier agent when clicked.
- The review flow merges on the developer's `y` alone, beside bosun's auto-merge policy
  ([ADR 0016](0016-auto-merge-is-a-per-project-policy.md)), which is unchanged.
- The CSS snippet works once the developer enables it in Obsidian.
- Implemented by [#351](https://github.com/firefly-engineering/quartermaster/issues/351) (the
  action), [#352](https://github.com/firefly-engineering/quartermaster/issues/352) (the views),
  [#353](https://github.com/firefly-engineering/quartermaster/issues/353) (the review),
  [#354](https://github.com/firefly-engineering/quartermaster/issues/354) (the pulse) and
  [#355](https://github.com/firefly-engineering/quartermaster/issues/355) (active projects).
- Amended by [#491](https://github.com/firefly-engineering/quartermaster/issues/491): *Waiting on
  you* comes first on the page, one row per agent or publish waiting on the developer; the pulse
  counts its rows; and a ▶ on a record that waits in its pane jumps there.
- Amended by [#660](https://github.com/firefly-engineering/quartermaster/issues/660): a ▶ jumps
  only to a blocked agent's pane. A run the publisher refused waits on a choice, not in a pane, so
  its row has no jump and links the two choices instead: `↩ send back`, a new run in the same
  checkout, and `⏫ publish anyway`, only at a gate `--force` passes, which asks before it
  publishes.
- Amended by [#717](https://github.com/firefly-engineering/quartermaster/issues/717): the ask of a
  refused run is a question made of what its record keeps of the refusal, no longer the publisher's reason.
- Amended by [#791](https://github.com/firefly-engineering/quartermaster/issues/791): a run stopped at a
  gate `--force` passes is one to review before it is published, not a refused one. Its ▶ opens
  `🔍 review` on its whole change, as a PR's does, and that review's one question replaces `⏫ publish anyway`;
  `↩ send back` stays beside it.
- Amended by [#812](https://github.com/firefly-engineering/quartermaster/issues/812): a run stopped again after
  such a review says so, and the next review shows the worker's answers and opens on what changed since, not on
  the whole change again. A review with comments is still no approval.
- Amended by [#782](https://github.com/firefly-engineering/quartermaster/issues/782): the dashboard also
  says which profile bosun works on first, or that it is off, and lets the developer switch it
  ([bosun.md](../bosun.md#profiles)).
- Amended by [#802](https://github.com/firefly-engineering/quartermaster/issues/802): *Waiting on
  you* also lists a run that is neither in a phase that asks nor in a blocked pane: an `IN_PROGRESS` one
  whose publish the signing agent has held for longer than `[refresh] held_after`. `refresh` stores that
  on the record, as `hold_overdue`, since a Bases view can read neither the config nor what the refresh
  saw to apply the threshold itself, and so every surface says the same. A run held for less is only shown as held.
