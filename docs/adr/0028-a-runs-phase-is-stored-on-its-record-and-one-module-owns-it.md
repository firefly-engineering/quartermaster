# A run's phase is stored on its record, and one module owns it

How far a worker's **run** had got was read from the start of the record's summary (`question:`,
`stuck:`, `stalled:`, the refused report's prefix), from the `publish` key and from which fields
were set, at about ten sites that each kept their own list. Three bugs in two days were one site
missing a case: a refused report read as a stall
([#521](https://github.com/firefly-engineering/quartermaster/issues/521)), an answered worker's
report never read ([#548](https://github.com/firefly-engineering/quartermaster/issues/548)), a
follow-up filed twice ([#544](https://github.com/firefly-engineering/quartermaster/issues/544)).
The reconciler of [ADR 0003](0003-reconcile-on-read.md) also carried the whole path from a
report to its PRs. So (decided with the developer, 2026-12-25):

- **The phase is a record key, `phase`**, with one value per phase: `working`, `question`, `stuck`,
  `stalled`, `exited`, `refused-report`, `awaiting`, `review`, `refused`, `published`. It replaces
  `publish`. A record with neither key reads as it did; an old one is rewritten on its next write.
  Not `run`, which is already the record's action link.
- **One module, the run module, is its only writer**, and owns a sandboxed run end to end: which
  records have one to look at, the report, the follow-ups, the reviewer, the gates, the push, the
  PRs and the change to the record. `refresh`, `worklog publish`, `worklog reports` and bosun's
  probe are its callers. The pure gates stay where they are.
- **The summary is for people.** It keeps its `question:` and `stuck:` wording, and nothing reads
  it back: rewording one by hand changes no behaviour.
- **The module takes its own lock**, around a run's intake and publish only. A reconcile that
  touches no run takes none, so two may run at once.
- **A run with no agent holds no dispatch slot**: `awaiting` and `refused` free theirs, `review`
  keeps it for the reviewer.
- **Any `DONE` record may be reopened**, with no run: by the developer, and by bosun when its
  issue was reopened and is `ready-for-agent` again. A finished record's kind cannot be changed,
  which was the way round.

## Considered options

- **Derive the phase** in one function from the fields there are. No migration, but a hand-edited
  summary still changes the phase, and the function would have to guess what the sites disagree on.
- **A second key beside `publish`** for the phases it lacks. Two places to read is the fault.

## Consequences

- bosun reads the phase by name from a vocabulary both tools share, never from a summary.
- The dashboard's views of what waits on the developer filter on `phase`.
- The stage pipeline's `stage` key, if it is built, sits beside `phase`, not in it: a stage is which
  agent's turn it is, a phase how far that agent's run got.
