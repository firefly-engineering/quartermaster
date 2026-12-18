# No daemon: every process is stateless and `refresh` reconciles on demand

The draft proposed a heartbeat against herdr, which needs a long-lived process. An MCP stdio
server lives as long as its client, and each harness starts its own. quartermaster has no
daemon in v1. All state lives in the note, GitHub and herdr. The `refresh` tool reads all
three and applies only the transitions the evidence proves.

## Why

A daemon brings a socket, a lifecycle, an install unit per OS, and a second source of truth
to keep in step with the note. The failure the heartbeat catches, a dead worker leaving an
item 🔄, only matters when someone reads the note. Reconciling at read time catches it at
that moment.

## Consequences

- A crashed worker is noticed at the next `refresh`, not when it dies.
- If push-style notification is ever needed, it can be added as a separate process that
  calls the same engine. The tools do not change.
- Amended by [ADR 0011](0011-a-work-items-tier-routes-it-to-a-harness.md): `refresh` also
  cleans up a finished `fresh` dispatch outside the note. It closes the dispatch's herdr tab,
  then removes its checkout, only for a `DONE` or `DROPPED` item, under the guards of spec
  §9.2, and never forced. It still applies a transition only when the evidence proves it.
- Amended by [ADR 0015](0015-bosun-dispatches-and-merges-on-a-timer.md): bosun, a separate
  tool, runs one-shot passes on a timer that dispatch and merge without a human asking. The
  worklog itself stays as above, and bosun keeps no state of its own.
