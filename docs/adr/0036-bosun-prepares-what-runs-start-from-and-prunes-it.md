# bosun prepares what runs start from, and prunes what nothing uses

What a run of a `vm` environment starts from, the base and its project's template, was the developer's to
prepare ([ADR 0032](0032-a-run-works-in-an-environment-and-playpen-is-one-kind.md)), as was a project's
devshell on another machine ([ADR 0033](0033-a-run-goes-to-a-machine-matched-by-capabilities.md)). Every change of
`flake.lock` then held a project's work until somebody typed a command, and old bases were theirs to delete.
This reverses that ([#806](https://github.com/firefly-engineering/quartermaster/issues/806)):

- **Each of bosun's ticks has what work waits for prepared**, with no command by the developer, whether the config dispatches
  or only merges: `refresh` starts reworks, responses and rebases in either. Nothing is prepared before
  some work waits for it.
- **The worklog decides and does; bosun asks and tells.** The tick calls `worklog environment tend` once, after its
  passes. It answers at once with what runs, what waits, what failed and what it removed, and bosun makes its output and its
  events of that. What an image is stays known to the worklog alone.
- **A preparation is a process of its own**, which outlives the tick and holds no lock of bosun's. It wakes bosun
  as it ends.
- **One at a time on each machine**, by a file lock there is one of for each. A preparation by hand takes the same lock,
  and waits for the one that runs, unless `auto` is off.
- **A failure is tried again after bosun's `[backoff]`**, kept for the image that failed: another base or `flake.lock` is
  another image, tried at once.
- **An outdated template starts no run.** The work waits for the new one, and that wait is what has it made. The project's
  last template is kept until then, however long no work comes, and so is the environment's last base: the next is made from it
  ([ADR 0032](0032-a-run-works-in-an-environment-and-playpen-is-one-kind.md)).
- **An image that nothing can use is deleted after a time**, unless a guest is its clone.
- **The dashboard says why work waits**: the project's `template` event names the issues and runs that do, and how the
  preparation stands. It asks nothing of the developer meanwhile, an exception to
  [ADR 0018](0018-attention-reads-triage-and-events-from-the-note.md), which this amends.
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
- **Prepare ahead of any work**, as trunk's `flake.lock` or the base changes, with a floor of free disk space under which
  that stops. Rejected by the maintainer on 2026-12-31
  ([on the ticket](https://github.com/firefly-engineering/quartermaster/issues/806#issuecomment-8258017992)): it makes images that no run may ever start from, and the wait it saves is
  short enough once the dashboard says what it is for.
- **Let the last template serve until the new one is there.** Rejected with it: the ticket asked for this as part of preparing ahead,
  which the maintainer's comment drops whole, without naming this part. Without the rest it does not work: work that starts from the old one waits for
  nothing, so nothing would have the new one made, and a project would stay on an old base for good.
- **Prune by count, or when the disk is full.** Rejected: neither says whether an image can still be used.
- **Fetch trunk in the preparation that a tick starts**, as `[dispatch] fetch_trunk` has a `fresh` dispatch and a preparation by hand
  do ([ADR 0035](0035-trunk-is-fetched-where-it-is-used-when-the-developer-asks.md)). Rejected: the dispatch that was refused
  has just fetched, and a second fetch could make another image than the one the tick named and keeps the failures of. `prepare --auto` makes
  the image for trunk as last fetched.

## Consequences

- A change of `flake.lock` is seen once the project's main checkout has fetched it: at each publish of a run in it and, with `fetch_trunk` on, at
  the next `fresh` dispatch, which is then refused, and that wait has the template made. This amends ADR 0035, by which nothing makes one by itself.
- Trunk may move again while a template is made. The next dispatch then waits once more, for the newer one.
- The first work of a project after such a change, or after a change of the base, waits for a preparation.
- With `auto` on, a base that is not there no longer fails the preflight, which would hold the work before it asks for its
  template: nothing would then say that it waits, or have the base made.
- A project that no work comes to keeps one outdated template on the disk, and an environment that none comes to one outdated base. Other bases go once no environment has them.
- `auto` is on by default, and only bosun acts on it, though the worklog is used alone too
  ([ADR 0015](0015-bosun-dispatches-and-merges-on-a-timer.md)). With it on, the end of a guest deletes no template, so with no bosun only a
  preparation by hand does. Who runs none sets it to false, as the spec and the preflight's warning say.
- The base's and the templates' names say that quartermaster made them. An image with any other name is never touched.
- An image that a config not read here uses, as one given by `--config`, looks unused. Give such a config a
  state directory of its own.
- Nothing watches the free disk space: a preparation on a full disk fails, which its event says.
- On another machine nothing of a playpen's is pruned but what a preparation already removed there. What containers start from is (below).

## Amendment: what containers start from is pruned on every machine (2026-12-31)

The base images and the volumes of the `container` environments ([ADR 0037](0037-a-container-is-a-kind-of-environment-that-playpen-supervises.md)) are deleted
as the images of a `vm` are, once nothing could use them for `keep_unused`, and on every machine that declares `container`, not on this one alone. Decided by the maintainer
on 2026-12-31 ([#830](https://github.com/firefly-engineering/quartermaster/issues/830)): containers mostly run on other machines, so pruning this one would leave most of the disk in use.

- Each such machine is asked a few things of its Docker at each tick. Since when a thing is unused is kept here, for each machine. One that is not reachable is left alone, and its times go on.
- **A removal is a process of its own**, as a preparation is, one at a time on each machine. A volume is a whole nix store of small files, which takes minutes to remove, and the first prune may find several: inside the tick,
  bosun's pass lock would be held for all of them. The tick waits only for its looks at each Docker, all of a machine's for five minutes at most. It decides what goes, and a later tick tells what did.
- A removal holds the machine's place for a preparation, so neither runs beside the other, and what waits says which of them it waits for. It starts on nothing more after ten minutes, and gives up on one thing after ten,
  so a preparation that work waits for is held up for twenty at most. What is left goes with the next. The tick takes the place only to start a removal, not for its looks.
- **The removal looks again just before each thing it removes**, at the configuration, the trunks and the containers as they are then, as a `flake.lock` or a base may be reverted after the tick decided. What is left is the
  moment between that look and Docker's removal: a launch that found the volume ready in it fails or starts on an empty one. That is accepted, as it takes a volume that was unused for all of `keep_unused`.
- One that could not be removed is tried again only after a while, as a preparation that failed is, so that one which always takes too long does not keep the others from going.
- What a container uses stays, but its time goes on: it goes once no container does, when nothing else keeps it.
- The images of a `vm` are still removed inside the tick: Tart deletes a disk image, one directory of a few files, at once.
- **Two worklogs on one Docker daemon, each with a config of its own, delete each other's images and volumes**, as each sees the other's as unused. A state directory of its own does not
  prevent that, as it does for a `vm`: only one of them may have `auto` on, or declare `container` for that machine.
