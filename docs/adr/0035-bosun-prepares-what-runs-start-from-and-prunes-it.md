# bosun prepares what runs start from, and prunes what nothing uses

What a run of a `vm` environment starts from, the base and its project's template, was the developer's to
prepare ([ADR 0032](0032-a-run-works-in-an-environment-and-playpen-is-one-kind.md)), as was a project's
devshell on another machine ([ADR 0033](0033-a-run-goes-to-a-machine-matched-by-capabilities.md)). Every change of
`flake.lock` then held a project's work until somebody typed a command, and old bases were theirs to delete.
This reverses that ([#806](https://github.com/firefly-engineering/quartermaster/issues/806)):

- **Each of bosun's ticks has it prepared**, with no command by the developer: first what work waits for, then,
  ahead of any work, what the projects that bosun or the config names, or that had a template before, would start from.
- **The worklog decides and does; bosun asks and tells.** The tick calls `worklog environment tend` once, after its
  passes. It answers at once with what runs, what waits, what failed and what it removed, and bosun makes its output and its
  events of that. What an image is stays known to the worklog alone.
- **A preparation is a process of its own**, which outlives the tick and holds no lock of bosun's. It wakes bosun
  as it ends.
- **One at a time on each machine**, by a file lock there is one of for each. A preparation by hand takes the same lock,
  and waits for the one that runs, unless `auto` is off.
- **A failure is tried again after bosun's `[backoff]`**, kept for the image that failed: another base or `flake.lock` is
  another image, tried at once.
- **The last template serves until the new one is there**, so work does not wait for a preparation ahead of it.
  Its guest enters the devshell of the run's own commit, as every guest does, and only takes longer to.
- **An image that nothing can use is deleted after a time**, unless a guest is its clone.
- **`[prepare] auto = false` turns all of it off**, and leaves what ADR 0032 decided.

## Why

The developer had nothing to decide: the command is named by the refusal, and it was always run.

The worklog has the locks, the names and the environments, and bosun reads none of its config. A second copy of
that in bosun would have to agree on what is current with the code that deletes.

## Considered options

- **Prepare inside the tick.** Rejected: it takes minutes, or hours for a devshell built from source, and a tick holds
  the pass lock, so nothing else would be dispatched or merged.
- **Prepare in the dispatch that needs it.** Rejected for the same reason, and because two dispatches would make two.
- **A service that watches trunk.** Rejected: bosun's timer is there already, and one more process is one more to install.
- **Hold new work until the new template is there.** Rejected: a change of `flake.lock` would stop a project for as long as
  before. A template of another base serves too, but only one whose guests are reached with the same user and key.
- **Prune by count, or when the disk is full.** Rejected: neither says whether an image can still be used.
- **Fetch trunk first.** Rejected: a run starts from trunk as the project's checkout last fetched it, so a
  template for a newer one would serve nothing yet. When that trunk moves is not decided here.

## Consequences

- A change of `flake.lock` is seen once the project's main checkout has fetched it, which each publish of a run in it does.
- With `auto` on, a base that is not there no longer fails the preflight, which would hold the whole environment: each
  project waits for its own template, and one with an older template goes on.
- A template serves after it is outdated only if a tick saw it while it was current. One already outdated at the first tick
  of this version does not, and that project's work waits once.
- With `auto` on, the end of a guest deletes no template. With no bosun, only a preparation by hand does.
- The base's and the templates' names say that quartermaster made them. An image with any other name is never touched.
- An image that a config not read here uses, as one given by `--config`, looks unused. Give such a config a
  state directory of its own.
- The floor on free disk space is of this machine alone, and stops only what is ahead of work: work that waits
  is served on a full disk until Tart itself fails.
- On another machine nothing older serves, as a launch there reads the devshell of its exact lock, and nothing is
  pruned but what a preparation already removed there.
