# What needs the developer is read from rex and the note; no harness hooks

The developer needs one list of what waits on them, and one keystroke to reach it.
`worklog attention` (an MCP tool and a CLI verb) lists, read-only:

- **in-session**: every agent pane reporting `blocked` (OSC 7501's `program_status`), with
  the work item whose `qm` marker records that pane, if any;
- **async**: every `WAITING` work item whose summary starts `question:`, and every item in
  *Decisions for you*.

`worklog jump <item-id | pane-id>` focuses the pane (`session.focus_block`), and
`worklog jump --back` returns to where the developer was (`focus_history.reverse`).

## Why

Rex already knows when an agent waits on a human: the harness reports `blocked`, and
[ADR 0012](0012-rex-is-a-second-multiplexer.md) already requires every harness to report
its status. The note already holds every async question. A hook per harness emitting
`waiting_for_input` to an event endpoint would duplicate both, need a listener (a daemon,
against [ADR 0003](0003-no-daemon-reconcile-on-read.md)), and need one hook format per
harness.

## Considered options

- **Harness hooks and a `qm event` IPC.** Rejected for the reasons above. A harness that
  reports no status is invisible here, as it is already unpickable for a send.
- **A new `waiting-in-session` item state.** Rejected: it is a pane's status, which changes
  by the second. Writing it into the note would commit noise to jj on every turn.

## Consequences

- An agent waiting on a human shows up only while its pane says `blocked`. An agent that
  asks a question in prose and goes `idle` shows up only once it moves its item to
  `WAITING` with `question:`, as the worklog skill already tells it to.
- Notifications, if ever wanted, are a separate process polling `worklog attention`.
- Amended by [ADR 0018](0018-attention-reads-triage-and-events-from-the-note.md): `attention`
  also lists triage candidates, `stuck:` items and bosun's events, all written into the note.
- Amended by [#491](https://github.com/firefly-engineering/quartermaster/issues/491): `refresh`
  writes `blocked` on the record of a blocked pane, so the dashboard, which is a filter over
  records, shows it. It is one key, written only when it changes, at most one tick old, not the
  item state rejected above.
