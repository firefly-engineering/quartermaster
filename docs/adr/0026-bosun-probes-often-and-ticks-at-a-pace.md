# bosun's timer probes often, and a full tick runs at a pace

[ADR 0015](0015-bosun-dispatches-and-merges-on-a-timer.md) ran one tick per interval. With a 5
minute interval, three waits of up to one interval chain while the developer is reviewing: a
report waits for its publish, a merge or a comment waits for the record's close and the freed
cap, and a ready issue or a freed cap waits for its dispatch. GitHub's budget was barely used
(the ETag cache), so cost did not bound the pace
([#499](https://github.com/firefly-engineering/quartermaster/issues/499)).

So the timer fires often, and each firing first **probes** local state. A full tick runs at
once on a **wake** (the worklog writes a file after a verb the developer ran by hand) or a new
report, every **active** interval while bosun has seen or made a change lately, and every
**idle** interval otherwise ([bosun](../bosun.md#pace)). It is stated by the developer; with no
`[pace]` table, every firing is a full tick, as before.

Considered and rejected:

- **A fixed short interval.** A full tick takes 25 to 50 s and reads GitHub: running it every
  minute all day spends both for nothing while idle.
- **A long-running daemon**, watching files and sleeping between passes. It would own its
  supervision, its restarts and its upgrades, which launchd already does for a one-shot job, and
  the pass lock and the state files already make each tick independent.
- **Webhooks.** They need an endpoint reachable from GitHub, a secret and a relay, and say
  nothing of the local events, which are half the latency.
- **Reading the screen or keyboard state** to tell when the developer is there. What bosun sees
  change, and the developer's own verbs, say what matters without reading the machine.

The caps are unchanged: a faster pace starts work sooner, never more of it at once. The pace is
launchd's for now; Linux keeps the single interval.
