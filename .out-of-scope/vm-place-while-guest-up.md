# Counting guests that are up at a machine's cap

A `vm` place under a machine's `max_by` does not last as long as the run's guest is up. A cap counts the runs with an
agent at work.

## Why this is out of scope

- A run waiting on the developer would hold its place until answered. With `vm = 1`, one unanswered question would stop all
  unattended `vm` dispatch, which is why
  [#754](https://github.com/firefly-engineering/quartermaster/issues/754) decided the same for an environment's cap.
- It would not bound memory: a cap refuses new `fresh` dispatches alone, so a later stage or a run sent back can start a
  second guest anyway.

The cost accepted: two guests may be up at once and both take the machine's memory. A machine seen to run short of memory
because of that is the reason to reconsider. Stopping guests in more waits is where to start, as it blocks no dispatch
([ADR 0033](../docs/adr/0033-a-run-goes-to-a-machine-matched-by-capabilities.md)).

## Prior requests

- [#822](https://github.com/firefly-engineering/quartermaster/issues/822): "Decide whether a vm place at a machine's cap
  lasts as long as its guest is up"
