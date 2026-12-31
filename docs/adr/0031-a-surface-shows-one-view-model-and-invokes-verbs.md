# A surface shows one view model and invokes verbs

The **dashboard** was Obsidian files generated from the **records**
([ADR 0021](0021-work-items-are-records-and-the-day-note-is-a-journal.md),
[ADR 0022](0022-the-dashboard-says-what-to-do-next.md)). The rules of what a row is (which record
waits on the developer, which action it offers) were written twice, in Go and as Obsidian
formulas, and a second way to look at the work, a terminal dashboard in rex that also serves a
remote controller, would have written them a third time. So (decided with the developer,
2026-12-27):

- **The view model is the truth, in Go.** One pure function turns the records into sections (what
  waits on the developer, next, in progress, in review, the queue, what landed, the pulse), each
  row with its fields and the actions it offers. Nothing else decides where a record shows.
- **A surface shows that view and invokes verbs.** An action is a worklog verb and a record (send,
  review, send back, jump, answer). A surface writes no record and holds no rule.
- **Obsidian is one surface.** Its formulas cannot be generated from Go, so they stay, as a derived
  copy: a table of records covering every state and phase gives the section each belongs to, and
  both the view model and the formulas are checked against it.
- **A terminal dashboard is the second**, `worklog dash`: a program in a rex tab on the machine
  that holds the vault, so it reaches a remote controller with nothing added. It watches the
  records and re-reads on a change. It shows the dashboard's views, the pulse and a record's
  detail, and takes a short text where a verb needs one. It does not edit the journal.
- **`attention` reads the same view model.**
- **No surface is a default.** The vault stays the store; each surface is turned on in the config.

## Considered options

- **Generate Obsidian's formulas from the Go rules.** It needs a compiler from Go predicates to the
  Bases language, for one consumer.
- **Render static markdown for Obsidian.** No second copy of the rules, but the views would stop
  refreshing as records change, and the developer's own layout would be overwritten.
- **A server the surfaces subscribe to.** The vault is already the shared state and bosun writes
  it every minute; a watch on the directory is enough.
- **Watch the directory through the system** (FSEvents, kqueue, inotify), in `worklog dash`. It looks
  at the records' sizes and modification times every second instead, and reads them again when one
  differs, with a full read every 30 seconds as the net. A record is written in two ways, renamed into
  place by the engine and in place by Obsidian, and a look sees both alike on macOS and Linux; a watch
  through kqueue, as Go's common library does on macOS, holds every record open, and it is one more
  dependency. The price is one stat per record per second, finished records included: under 10 ms for
  2000 files.

## Consequences

- ADR 0021's "the dashboard is generated files" becomes "Obsidian's surface is generated files".
- A terminal library is a new dependency, of the `worklog` binary only.
- `[dashboard] surfaces` turns the surfaces on. "No surface is a default" has one exception, for
  compatibility: a config without the key keeps both, so none written before it changes meaning,
  and `worklog config check` says that the key can state it.
- `Projects.md`, which bosun reads, is the store's and not Obsidian's: it is kept whatever is on.
- A rule changed in the view model and not in the formulas fails a test, not a morning.
- Amended by [#782](https://github.com/firefly-engineering/quartermaster/issues/782): an action may also
  be a worklog verb on bosun itself, with no record: the choice of the [profile](../bosun.md#profiles) it
  works on. It is in no section, and each surface shows it with the pulse.
- Amended by [#801](https://github.com/firefly-engineering/quartermaster/issues/801): the view model also
  takes a view filter, the profile whose projects the page's sections show, chosen apart from bosun's.
  `attention` and a day's sections are not filtered. Obsidian's copy of it is one formula, `in_view`.
