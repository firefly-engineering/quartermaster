# A project may have a private tracker: beadwork, synced only to a private remote

Beside a project's **shared tracker** (GitHub Issues or Linear,
[ADR 0013](0013-linear-is-a-second-tracker.md)), the developer keeps tasks the team never sees,
and agents add to them. A project may now have a **private tracker** too, and it is only ever
[beadwork](https://github.com/jallum/beadwork): a third implementation of the `Tracker`
interface, driven through `bw … --json`.

- **Privacy.** Beadwork keeps its tasks on a `beadwork` orphan branch of the project's own repo,
  and `bw sync` pushes it to `git config beadwork.remote`, else `origin`. So the project names a
  private remote in config, `private = { remote = "<name>" }`, in `worklog.toml` and
  `bosun.toml`. Loading refuses a remote that is `origin` or shares its URL. `refresh` warns
  when `beadwork.remote` names another remote, when any other remote carries a `beadwork`
  branch, or when the repo's jj `git.private-commits` does not cover `beadwork`: jj imports the
  branch as a bookmark, and `jj git push --all` would publish it. quartermaster runs `bw sync`
  around its own reads and writes. It never writes the developer's jj config, and never creates
  a remote.
- **Refs.** A private task renders as `[bw-a1b2](beadwork:owner/repo/bw-a1b2)`: a link, so the
  parser still reads only URLs, naming its repo, so it does not depend on its section.
- **Where `bw` runs.** Beadwork finds its repo by walking up to a `.git`, which a fresh jj
  checkout lacks. So quartermaster runs every `bw` call in the project's main checkout. Agents
  write private tasks through a worklog tool, `private_task`, never `bw` directly, and a task
  an agent creates is labelled `needs-triage`.
- **Picking.** As on a shared tracker, bosun picks only `ready-for-agent` tasks, never
  `ready-for-human`, under the same filters: `assignee` (`me` is the repo's git `user.name`;
  beadwork has no accounts) and a native `filter.beadwork` of `bw list` flags. One project's
  shared and private ready work forms one queue under its caps. Beadwork's priorities run 0–4
  with P0 most urgent, and map onto Linear's scale.
- **Landing.** The dispatch prompt carries the task's title, description and comments, since
  the worker cannot read the task. The branch is the task id. The PR, branch and commits never
  quote the task: the work is public, the task list is not. Auto-merge's label gates read the
  task's labels. When the item goes `DONE`, `refresh` closes the task; a dropped item leaves it
  open.
- **Triage.** A private task needs triage by the shared rule: `needs-triage`, or no state label.
  Beadwork records no author, so labels are all there is.

## Why

Beadwork stores tasks in git, beside the code, and syncs through any remote, so a private remote
gives privacy and cross-machine sync with no service of its own. Every guard is a read
quartermaster can make on each pass. A setting it trusted the developer to keep would fail
silently, and a published task list cannot be unpublished.

## Considered options

- **Beads.** Not chosen: the developer uses beadwork. Beads' stealth mode and `BEADS_DIR` would
  have kept its database out of the repo.
- **A generic command-template tracker.** Rejected: a protocol to maintain for tools nobody
  uses yet. A second private kind is another `Tracker` implementation.
- **Trusting the developer to keep the branch off `origin`.** Rejected: one `bw sync` or
  `jj git push --all` publishes it.
- **A bare `bw-a1b2` ref taking its repo from the section.** Rejected: a new parsing rule, and
  ambiguous text.

## Consequences

- A project's issues come from up to two trackers. `tracker.Router` gains a third kind of ref.
- The PR of private work names no issue, and its branch is the task id.
- Amends ADR 0013: a project has one shared tracker, not one tracker.
