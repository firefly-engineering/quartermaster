# Work items are records, the dashboard is a base, and the day's note is a journal

[ADR 0001](0001-the-worklog-note-is-the-canonical-format.md) made the daily note the canonical
store: every open work item lives in one day's note, in a project's *What remains* bucket, and
`day_open` copies the previous day's open items forward as *Carry-over* rows. Three problems
follow from it:

- **State is per day.** bosun's "is this issue already claimed" check reads today's note
  only, so an item left `IN_PROGRESS` overnight is pickable again the next morning, and work
  with no item in today's note is invisible.
- **Everything open is duplicated** into every day's note it survives, as an item or a
  carry-over row, so the same ticket appears in many notes in different states.
- **Nothing is a backlog.** What is next, what waits on the developer and what is queued exist
  only as sections of one day's note.

So:

- **A work item is a record**: one note per work item, `items/<id>.md` in the vault. Its
  state and everything a view shows live in YAML frontmatter: `state`, `title`, `repo`,
  `ref`, `tier`, `route`, `labels`, `summary`, `pr`, `next` (a rank, empty when not in
  *Next*), `run` (its ▶ URL), its dispatch marker (`pane`, `ws`), `created` and `closed`.
  Its body holds what no view shows: the `qm-prompt` block and free notes. Every kind is a
  record: tickets, decisions, triage, manual actions, sends to other repos, rituals, bosun's
  events.
- **A record's id comes from its ref**: `<repo>-<n>` for an issue (`quartermaster-268`),
  `<workspace>-<team>-<n>` for a Linear issue, a free slug for an item with no ref. One ref
  has one record, so "is this issue claimed" is a file lookup.
- **The state is the claim.** A record in any state but `TODO` is claimed, whatever the day:
  bosun never picks its issue. Creating a record is not a claim; `TODO` is the backlog.
  `task_dispatch` and `/implement` move a record to `IN_PROGRESS` before any work. Nothing is
  mirrored to the tracker.
- **The dashboard is a base.** A static `Dashboard.md` embeds the views of `Dashboard.base`:
  *Next* (records with a `next` rank, by rank), *Waiting on you* (decisions, triage,
  `question:`, `stuck:`, `stalled:`, rituals, events), *In progress*, *In review*,
  *Agent queue*, and *Backlog* grouped by project. *Next* is curated, as `next_set` curates
  it today, by writing ranks; every other view is a filter. A record's ▶ is its `run`
  property: a URL in a property renders as a link a click opens, so the button works in a view.
  Amended by [ADR 0022](0022-the-dashboard-says-what-to-do-next.md): *Next* is derived from the
  records' states and `next` is an optional pin; every open record has a `run`; *Waiting on you*
  splits into *Quick feedback* and *Design session*.
- **The day's note is a journal.** It keeps the status line, the day's objectives and the
  day's Parts, which link the records they concern. It holds no buckets, no *Next* and no
  carry-over: an open record is open on the dashboard until it closes. Tomorrow's note starts
  with the unmet objectives only.
  Amended ([#661](https://github.com/firefly-engineering/quartermaster/issues/661)): it also embeds
  views of the records that landed, opened and moved that day, read by its `date`, so the day's
  history needs no Part, and no agent writes a line per item. An earlier note gains them only
  when the developer runs `worklog note sections`.
- **Finished records stay** in `items/` with `state: DONE` or `DROPPED` and a `closed` date;
  views filter them out, and the Part of the day that closed one links it.
- **One write path.** A mutation takes one vault-wide lock and writes one or more files (a
  record and the day's journal, say) through the [ADR 0006](0006-mutations-lock-check-rename-commit.md)
  sequence, in one jj commit; a failed commit restores every file of the mutation (#290).
  Frontmatter is read and written with a YAML parser; a record's body and the journal are
  still spliced by source range ([ADR 0002](0002-structural-patching-by-source-range.md)).
- **Migration is one-off.** `worklog migrate` turns the open items and carry-over rows of the
  latest note into records, from a cutover day. Earlier notes are history and are not rewritten.

## Why

A record's state outlives the day, so a claim does too, and the overnight gap closes at its
root. Bases read only properties, so the frontmatter is the record's data and the dashboard is
a query over it, not a second copy. One record per work item removes the duplication: a day's
note says what happened that day by linking, and what is open is read in one place. Both
uncertain points were checked on 2026-12-19 in Obsidian 1.15.1 with a prototype: a click on a
base cell holding an `obsidian://shell-commands/` URL runs the command (as a `link()` formula or
the raw property alike), and a view updates live when another program edits a record's
frontmatter.

## Considered options

- **Keep the daily note canonical and widen bosun's lookback.** Kept only as an interim fix
  ([#310](https://github.com/firefly-engineering/quartermaster/issues/310)): it narrows the
  overnight gap without removing the duplication.
- **Records for tickets only, other kinds as dashboard lists.** Rejected: two shapes, and a
  dashboard that is no longer pure views.
- **State in the record's body, as icons.** Rejected: a base cannot read a note's body.
- **Mirroring the claim to the tracker** (a label or an assignee). Rejected by the developer:
  the claim is local.
- **Moving finished records to an archive folder.** Rejected: it breaks links and costs a
  rename per close.
- **Ids kept as today's (`a-quartermaster-268`).** Rejected: the prefix names a bucket, and
  buckets go.

## Consequences

- Supersedes ADR 0001's canonical note and its *Carry-over*; its manual-action checkbox becomes
  a record whose `state` the developer sets (a checkbox property).
- `day_open`, `carryover_verdict`, `next_set`, `item_upsert`, `item_transition`, `day_read`,
  `attention`, `refresh`, `task_dispatch`, `prompt_send`, `rituals` and bosun's worklog client
  move to records; the spec and the worklog skill are rewritten around them.
- Performance with thousands of records is unproven; Bases' limits are reported around 10k
  files.
- The interim lookback (#310) is removed once records ship.
