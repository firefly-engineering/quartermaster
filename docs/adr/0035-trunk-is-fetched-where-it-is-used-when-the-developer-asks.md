# Trunk is fetched where it is used, when the developer asks for it, and by no timer

A run, and a template made ahead of one, starts from trunk as the project's main checkout last fetched it, and
only a publish fetched there. After a merge on GitHub, a project with no publish since went on from the
older trunk ([#808](https://github.com/firefly-engineering/quartermaster/issues/808)). The issue asked whether a
tick should fetch, how often, and with which identity:

- **At the point of use.** A `fresh` dispatch and `worklog environment prepare`, when run by hand, fetch before they read trunk.
  No step of bosun's tick does, and there is no interval to set.
- **Only when asked**: `[dispatch] fetch_trunk`, off by default.
- **With the project's GitHub identity**, as a publish. It asks nobody anything, and gives up after a minute.
- **Into the developer's own main checkout**, as a publish does: the default branch alone. Files and the
  working copy stay as they are, no work is rebased, and nothing is signed.
- **A failure is a warning.** The run starts from trunk as last fetched.
- **A new unsandboxed checkout starts at trunk** with the key on, whether the fetch failed or not. With it
  off, it starts where the main checkout stands, as before.

The mechanics are in [spec §9.2](../spec.md#92-task_dispatch).

## Why

What matters is that trunk is current when something reads it. A fetch there needs no pace, serves a dispatch
made by hand as well as bosun's, and touches no project that has no work.

The fetch moves the remote bookmarks in a repository the developer works in, and uses the network and their
login. That is theirs to choose, so it is off until they do.

An unsandboxed checkout that started where the main checkout stands would gain nothing from the fetch, as a
fetch does not move the working copy.

## Considered options

- **A step of bosun's tick, for each project it serves.** Rejected: it needs a pace of its own, fetches projects
  that have nothing to start, is stale again by the next merge, and does nothing for who dispatches with no
  bosun.
- **On by default.** Rejected: it changes what a dispatch does to the developer's checkout, and where an
  unsandboxed run starts.
- **Refusing the dispatch when the fetch fails.** Rejected: with `origin` away for a while, nothing would start,
  where an older trunk was good enough before.
- **A key of its own for where an unsandboxed checkout starts.** Rejected: fetching trunk and then starting
  elsewhere is of no use to such a run, and two keys would allow it. Who dispatches on top of unpushed work
  leaves the key off.
- **Remembering a recent fetch of each project.** Not taken: it is state between dispatches, and a remembered
  success could hide the merge that the fetch is for. The cost is below.

## Consequences

- Each dispatch that is tried pays for the fetch, one that is then refused too. While `origin` hangs that is up to
  a minute each, one after another under bosun's pass lock ([bosun.md](../bosun.md#caps)).
- Who turns the key on and dispatches unsandboxed runs on top of unpushed work in the main checkout loses that
  starting point.
- A changed `flake.lock` is noticed at the next dispatch, which is then refused until its template is made. bosun's
  next tick has it made, from trunk as that dispatch fetched it and with no fetch of its own
  ([ADR 0036](0036-bosun-prepares-what-runs-start-from-and-prunes-it.md), which amends this), unless `[prepare] auto` is off.
- Amends [ADR 0004](0004-dispatch-isolates-in-a-jj-workspace.md): where a new checkout starts.
