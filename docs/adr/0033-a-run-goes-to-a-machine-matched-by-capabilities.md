# A run goes to a machine matched by capabilities

Every run works on the machine the worklog runs on. An **environment**
([ADR 0032](0032-a-run-works-in-an-environment-and-playpen-is-one-kind.md)) says how a run is
isolated, not where: a project that needs Linux cannot be worked on from a Mac, and one machine's
capacity is the whole system's. rex already reaches other machines by a host's label, and can run
a command, open a tab and copy a file there. So (decided with the developer, 2026-12-27):

- **A machine is where a run happens; an environment is how it is isolated there.** The two are
  independent. The **main machine** holds the worklog, bosun, the vault, the surfaces, the
  publisher and the signing key, and none of these moves. Any other machine holds a checkout and
  an agent's tab, and nothing else. The main machine is a machine like the others: with no pool
  configured every run works on it, as before.
- **A machine declares its capabilities** in the config: its system (`linux`, `macos`), its
  architecture, `nix`, each isolation it offers (`playpen`, `vm`, `host`) and each harness.
  They are declared, not probed, so the config is the contract; preflight checks a machine against
  what it declares and reports the difference before a run is sent there.
- **A project has a pool of machines and states its needs**, and an issue may add a need with a
  label. A project also lists the isolations it accepts, in order of preference: a run gets the
  first one its machine offers that gives it the project's needs (as amended below), and a project
  that lists only `playpen` never runs bare.
- **Dispatch matches capabilities first, capacity next.** Of the pool, the machines that have
  every need and an accepted isolation; of those, the one with the most free slots, ties by the
  pool's order. A machine that is full or cannot be reached is passed over. With none free the
  issue waits, and the tick says why once. The rule is a pure function.
- **The worklog chooses, at dispatch, and keeps the machine on the record.** Every later stage of
  that run that needs its checkout stays there. bosun sees a dispatch or a wait.
- **Each machine has a cap**, which takes the place of an environment's. The global cap, a
  project's caps and the accounts' quotas stand.
- **A machine is reached through rex and nothing else**: a command run, a file copied in or out, a
  tab opened. Every kind of environment is written against that, so playpen here and a bare agent
  elsewhere differ by the machine alone.
- **Code reaches a machine as a bundle from the main machine, and work leaves it as a bundle and
  capped files**, the transfer ADR 0032 requires. A machine needs no credential for the
  project's forge, and none that can push.
- **A minted token reaches a machine as a file only its user can read**, read by the launch
  wrapper and deleted once the harness has started. It is never typed into a tab. (Amended below: under a
  playpen the file lives as long as the run.)
- **A review still runs in a playpen on the main machine**, over the collected commits.
- **The worklog installs nothing on a machine.** Its harnesses, tools and rex server are the
  developer's to provide, by that machine's own configuration.

## Considered

- A machine as a fourth kind of environment, as ADR 0032 foresaw. Refused: it would make "playpen
  on another machine" a fifth kind, and each new isolation a kind per machine.
- A project naming one machine. Refused by the developer: machines differ in what they can do, and
  a fixed name wastes the capacity of the others.
- Probing a machine for what it can do. Refused: dispatch would depend on a round trip, and a
  machine that lost a tool would be found by a failed run.
- bosun choosing the machine. Refused: a dispatch by hand would then choose differently.
- The machine fetching from the forge itself. Refused: it needs a credential there for a private
  project.

## Consequences

- A bare agent on a shared machine works as the developer, beside their files. It happens only
  where the project lists `host` among the isolations it accepts.
- A machine that cannot be reached while a run works there does not stop the run: it is collected
  when the machine answers again, and until then its record says so.
- The `vm` kind, written before this against the main machine's own `tart` and `ssh`, moves onto
  the machine interface later.
- playpen on Linux is playpen's own work, and until it exists a Linux machine offers `host` only.
- Machines are not chosen by cost, and a run does not move between machines.

## Amendment: what the choice does where two rules meet (2026-12-27)

The decision left these open. They were settled with its implementation
([#726](https://github.com/firefly-engineering/quartermaster/issues/726)), whose pull request put each to
the developer, and stand from its merge:

- **A run gets the first accepted isolation that gives it its needs**, not the first its machine
  offers whatever it lacks. A project that needs nix and accepts playpen, then the host, works on the
  host of a machine that offers both, as playpen does not allow nix. `config check` warns of it.
- **Only the project's own needs do that, never a label.** On a machine whose playpen gives what the
  project needs, a label that playpen does not satisfy makes that machine unfit; it does not drop the
  boundary. A label may still send the run to another machine of the pool, and one that offers only
  `host` runs it bare, as the project accepts.
- **Accepting `host` costs a project its rework and review stages**, for all its runs, those that get
  playpen included: the config does not load with both. The stages need a boundary, and are configured
  per project, while the isolation is now chosen per run. Applying them to the runs that got a boundary
  is the alternative, not taken here. (Narrowed below: it holds for this machine's host alone.)
- **A run starts only on a harness its machine declares**, and a machine with none for the run's tier
  cannot take it. A machine that declares no harness has not said, and any may start there. A reviewer
  is not held to it.
- **A `vm` that is accepted and offered is chosen, and refused, until an agent can run in one**, rather
  than passed over for the next isolation, which may be the host. `config check` names it.
- **A record with a checkout left goes back to its machine**, in the pool still or not, whatever its
  project says since, and is refused
  when that one can no longer take it: an unblock needs the checkout, and no run moves.
- **A project's own `environment` beats its owner's `isolation`**, so a project that asked for a
  boundary never loses it to its owner's table.
- **An issue's labels are read once a machine is configured.** Before, `needs:` labels a repo already
  uses for something else change nothing.
- **A machine with no cap is the freest there is**, so of two the first in the pool takes every run.
- **A label that names no capability refuses the dispatch.** Ignoring it would send the run to a
  machine that may lack what the issue asked for.
- **An environment's own cap holds until this machine is configured**, and is not read after.

## Amendment: a project with a GitHub identity never gets the bare host (2026-12-30)

An agent on a bare host works in the shell of the machine's user, under the default GitHub login. So, as
the developer decided ([#785](https://github.com/firefly-engineering/quartermaster/issues/785)), a new run of
a project that names an identity is never given `host`, though the project accepts or prefers it: it goes to
a machine that gives it a boundary, waits for one that is busy, and with none is refused.

- **This takes back what [#783](https://github.com/firefly-engineering/quartermaster/issues/783) allowed**: another
  machine's bare host. A run there is handed the identity's minted token and is published from here, so its
  push and its PR are the identity's. But nothing keeps its agent from the `gh` login, the ssh keys and the git
  settings of that machine's user, and a command that uses those acts as another login without a sign. The
  decision was to refuse on any machine.
- **A run already there finishes its claim**: its send-backs and stages go on there. A new dispatch of its record, an
  unblock included, is refused, since letting it go on would start one more agent on the bare host. The
  error gives the way out: have that machine offer a playpen and the project accept it, and the run goes on in the
  same checkout; or drop the record and reopen it, to start over.
- **The config's checks follow the rule.** Such a project may have stages and accept `host` on any machine, as no
  new run gets it, and its stages' tiers are checked against the boundaries it accepts. When nothing it accepts would sandbox its runs the
  config still loads, as sessions work, and `config check` warns.

## Amendment: an agent runs in a vm (2026-12-28)

"A `vm` that is accepted and offered is chosen, and refused" ends with
[#748](https://github.com/firefly-engineering/quartermaster/issues/748): it is chosen like any other
isolation, for a harness that can run in one, and `config check` no longer names it.

## Amendment: the stages go with another machine's host (2026-12-27)

The first run on another machine
([#727](https://github.com/firefly-engineering/quartermaster/issues/727)) works on its bare host, and is
collected, reviewed and published from the main machine as a sandboxed run is. The rule above, that
accepting `host` costs a project its stages, would have left every such run unreviewed. So:

- **A project may have a rework and a review stage and accept `host`, when only other machines can give it
  one.** The config refuses the two together only if this machine is in the project's pool and declares
  `host`: a bare run here publishes its own work, and goes through no stage.
- **The check does not look at what the project needs.** It refuses a project whose runs a playpen here would
  take first, as whether one does depends on more than the config says. Such a project leaves `host` out of
  this machine's capabilities, or this machine out of its pool.
- **Its reviewer still needs a playpen here**, so a review's tier must have a channel playpen can run, and a
  rework's one that can work on another machine.
- **A rework there can write in the first implementation**, which [ADR
  0029](0029-a-run-goes-through-stages-and-every-loop-is-counted-in-code.md) gives it read-only: nothing on a
  bare host enforces that, and only its prompt asks for it. So the record keeps the commits of the first's changes as the rework
  begins, beside the hash of its report, and a run that goes back to the first is refused when either is another by then. What the second agent
  changes there cannot be published as the first's, but it can spoil it.
- **A checkout left on this machine's host is not covered.** A record goes back to it whatever its project
  says since, and that run goes through no stage, as when it was first claimed.

## Amendment: a machine is checked as a run is placed (2026-12-28)

Refresh, jump, attention and preflight work across machines since
[#728](https://github.com/firefly-engineering/quartermaster/issues/728). What that settled:

- **A declared capability is still the contract, and dispatch looks whether it is there.** This narrows "declared,
  not probed" above: a probe never adds a capability, and a machine that lacks what the run needs of it is
  passed over for another, as a full one is. With none left the dispatch waits, since a repair ends it. The round trip
  refused above is paid after all, once per dispatch and all machines at once: ten seconds at most to one that
  does not answer, and thirty more to one that does.
- **A later stage is checked too, though it cannot go elsewhere.** A response, a rework and a run sent back start on
  their run's machine, on a harness that is there: one it declares and lacks is left out, and another it has will do.
- **A missing boundary is not a reason for the host.** A machine whose playpen is gone fails; its runs do not go bare.
- **The worklog does the holding, not bosun**, which knows no machine: it raises the events, and leaves the runs of a
  project with another machine in its pool to the dispatch. A triage works on this machine, and is held as before.
- **Silence is no evidence.** A record of a machine that does not answer is left whole by that refresh, its issue's state included, so
  that nothing is settled from half of what is known. A machine the configuration lacks is not silent: that does not end by
  itself, so its records follow their issues, keep their pane and checkout, and are warned of.

## Amendment: a playpen on another machine, its tokens renewed from the main one (2026-12-28)

A run works in a playpen on another machine since
[#744](https://github.com/firefly-engineering/quartermaster/issues/744). playpen mints its credentials by
running a minter beside it and runs it again before each expires, but that machine has no login and no
minter to run. So, as the developer decided (2026-12-27):

- **The account's minters run on the main machine alone.** A callback from the other machine into this one was
  refused: a machine is reached through rex from here, and nothing there can ask anything of here.
- **Under `playpen` a token file lives as long as the run**, one for each credential route, in the run's own
  directory there, outside everything its policy grants. Under `host` it is still deleted once the harness has
  started. The policy's minter there only prints the file, so playpen itself is unchanged.
- **bosun's tick renews them**, the first thing it does, whatever GitHub's budget: a token with less than half its life, or 15 minutes, left is
  minted again here and replaced there at once, never written in place. playpen drops a credential for good when its minter fails or prints
  something malformed. That is why the minter prints an expired token as readily as a good one: playpen then asks again about every second, and a renewal that
  comes late still reaches it.
- **A tick renews again every 5 minutes while it runs, and as it ends**, as one launch may take longer than a token has left and the next tick is
  counted from the end. It raises an event when the config sets its full ticks 9 minutes apart or more, the timer's own interval counted, and a project has another machine.
- **An environment is asked a seventh thing**, beside the six of [ADR
  0032](0032-a-run-works-in-an-environment-and-playpen-is-one-kind.md) as amended: to renew the tokens of a run at work in it (`TokenRenewer`). Only one that
  isolates runs on another machine is asked, and must answer: a run there whose environment cannot is reported as not renewed, never passed over. A bare
  host is not asked, as its tokens went with the launch.
- **A run there keeps its environment as one here does** ([ADR 0032](0032-a-run-works-in-an-environment-and-playpen-is-one-kind.md), "an open run keeps
  its environment"): one claimed in a name the configuration no longer has gets no other. It is not collected, removed or renewed until the table is back.
- **The main machine keeps when each token expires, and never a token.**
- **The cost is accepted**: a live token is on that machine's disk while the run is, readable by its user. The GitHub one can
  only read ([ADR 0025](0025-a-fresh-dispatch-can-run-inside-a-playpen-sandbox-and-publishing-stays-outside.md)). And with no bosun timer nothing renews: the run's
  credentials end with their first tokens.
- **The project and the developer's identity are read here.** The policy is generated from the trunk of the project's
  checkout on the main machine, whose files go there as an archive when its devshell is prepared. Nothing there evaluates the run's own
  checkout, which is the agent's to write.
- **A project whose devshell is slow to build there is not refused beforehand.** ADR 0032 has a playpen always ready for a project, and a launch
  makes there what it lacks, within 10 minutes. A devshell that takes longer fails the launch late, with an error that names the `nix develop`
  command to run there. It is no "not ready" refusal, unlike a missing `vm` template: only the attempt shows that the build is slow, a machine that
  stopped answering looks the same, and to refuse the next launch before anything is made, the worklog would have to remember the failure and
  learn when it no longer holds. What nix finished is kept, so later attempts go further, unless one build alone takes over 10 minutes. The
  cost, for the developer to confirm on the pull request: bosun tries again at its next pass, and each try may take 10 minutes of it until the command has been run.
  (Narrowed since by the [last amendment of ADR
  0032](0032-a-run-works-in-an-environment-and-playpen-is-one-kind.md#amendment-a-playpen-on-another-machine-can-be-not-ready-2026-12-28), for
  [#770](https://github.com/firefly-engineering/quartermaster/issues/770): it holds for a devshell given as a flake reference alone. That of the project's
  own flake must be built there beforehand, by a command, or the dispatch is refused. That asks whether it is there, not whether its build is slow,
  so nothing has to be remembered.)
- **An `antigravity` harness runs there too**, as its token comes through playpen's proxy; on a bare host it still cannot.

## Amendment: a harness's sandboxed program and toolchain are each machine's (2026-12-31)

A harness had one `sandbox_command` and one `sandbox_toolchain`, sent as they were to whatever machine a run went to, so a
developer with a Mac and a Linux machine could not start a playpen on the second
([#815](https://github.com/firefly-engineering/quartermaster/issues/815)).

- **The harness's own keys are this machine's**, and `[machine.<name>.harness.<harness>]` has another's. A machine that says
  nothing runs the program by its name and is granted no toolchain: a path from here is never sent there unasked. This narrows [ADR
  0025](0025-a-fresh-dispatch-can-run-inside-a-playpen-sandbox-and-publishing-stays-outside.md), "the sandboxed program", to this machine.
- **This machine's table may not have one**, as with `workspace_root`: the same thing would be said in two places.
- **The name is that of the sandboxed program**, not of `command`, which may be a wrapper that exists here alone. A `vm` guest's program is found the same way.
- **playpen itself is each machine's too** ([#819](https://github.com/firefly-engineering/quartermaster/issues/819)): `[machine.<name>]
  playpen_command` is the executable of every playpen there, whatever its environment. A machine that names none looks an absolute
  command of this one up by its name, and a bare name as it is.
- **A bare host there is not covered.** It types `command`, as before.

## Amendment: a program in the nix store is granted its closure (2026-12-31)

On a NixOS machine the harness by its name is a wrapper in the store, whose interpreter and target are other store paths, so the program's own
path was not enough to start it ([#833](https://github.com/firefly-engineering/quartermaster/issues/833)).

- **The machine's own nix says what a store path needs**, once for each, and the answer is kept there. It is no list of the
  developer's, which each update of the harness would break. It holds on this machine too.
- **A machine that cannot say grants what it did before**: one that declares no `nix`, or whose store does not answer. The preflight warns that
  the program's needs are not known. That alone fails nothing, so a program whose needs cannot be read, such as a binary, is only warned of.
- **A script there that runs what is not granted fails the machine**, so its runs go elsewhere. Only its interpreter and a
  shell's last `exec` of a literal path are read. So a store wrapper whose closure is not known does fail the machine, as its interpreter is
  another store path, and the failure says why the closure is not known. The cost: an interpreter that a project's devshell or playpen's own
  floor would have granted fails it too, until nix there answers or `sandbox_toolchain` names the path. On this machine it stays a warning,
  as failing would hold work that runs today. (Narrowed below for a generated launch script's interpreter.)
- **A shell parser reads the script** (`mvdan.cc/sh`), a dependency of the `worklog` binary only: the quoting and expansion rules decide whether a machine is
  failed, and are not ours to keep.

## Amendment: a machine may cap one kind of isolation (2026-12-31)

"Each machine has a cap" left one number for all its runs, while what a machine runs short of may be one kind's: each
`vm` guest takes gigabytes of its memory, and a playpen takes next to none. One cap could not say "one `vm` run at a time, and
several playpens". So, as the developer decided
([#818](https://github.com/firefly-engineering/quartermaster/issues/818)):

- **A machine may cap a kind of isolation, beside its total**: `max_by = { vm = 1 }`, in its table. A run needs a place under
  both. The cap stays on the machine, where this record put it, so `environment.<name>.max` stays deprecated. Bringing that one back
  was refused, and so was modelling memory as a resource the kinds draw from, which is more than this needs.
- **A cap never changes how a run is isolated.** When the kind a run would get is full, the machine is full for that run, which
  goes to another machine of its pool or waits. It is not given the next isolation its project accepts, so none
  goes to the bare host because `vm` is busy. The cost: a project that accepts `vm`, then `playpen`, waits although
  `playpen` has room.
- **A reviewer counts against the `playpen` cap as it does against the total**: it holds a place, and is never held back.
  A kind's cap does not hold back a later stage's agent or a run sent back either, so a kind may go over its cap by those. The
  total still holds back a run the developer sends back, as before.

The cost: **a kind's cap counts runs with an agent at work, as the total does, and not the guests that are up.** A guest whose
run is under review, waits for its publisher, or waits on the developer with its tab open is up and holds no `vm` place (its reviewer holds a
`playpen` one). So with `vm = 1` a second `vm` run may start beside it, and both guests take the machine's memory.
That idle guests hold no place was decided for an environment's cap in
[#754](https://github.com/firefly-engineering/quartermaster/issues/754), and is kept here. As the developer decided
([#822](https://github.com/firefly-engineering/quartermaster/issues/822)), a `vm` place does not last as long as its guest is up, in any
of those waits: a run waiting on the developer would block unattended `vm` dispatch until answered, and with `vm = 1` one question
would stop all of it.

One choice was settled with the implementation, whose pull request put it to the developer, and stands from its merge: **a run
whose environment is configured no longer counts under every kind's cap**, as its record keeps the environment's name and not its kind. Were it counted
under none, a `vm` environment renamed while a guest works would let one more start. The cost is a needless wait for a kind
the run is not of, until its environment's table is back or its agent ends.

## Amendment: a container is an isolation too (2026-12-31)

A machine may declare `container`, and a run on another machine may work in one:
[ADR 0037](0037-a-container-is-a-kind-of-environment-that-playpen-supervises.md).

## Amendment: the system's programs on NixOS (2027-01-01)

On NixOS `/usr/bin` and `/bin` hold only `env` and `sh`, so what fell back on them found nothing
([#852](https://github.com/firefly-engineering/quartermaster/issues/852)). Where the programs come from depends on the side of the
boundary:

- **Inside a playpen, from playpen's own floor**: the `PATH` ends with the `bin` of the
  [floor its NixOS module installs](https://github.com/firefly-engineering/playpen/blob/main/docs/adr/0023-the-floor-on-a-non-fhs-host-is-a-declared-closure.md),
  on a machine that has it. playpen grants that floor on every launch, so nothing more is granted.
- **Outside, from `/run/current-system/sw/bin`**: the lookup of a program after `PATH`, the scripts run on a machine and the
  bosun timer end with it. It comes last, so a host that found a program before finds the same one.

Refused:

- **A list of directories per machine, in the config.** NixOS keeps them in one known place, so each developer would write the same
  value, and a run would fail where it was forgotten.
- **`/run/current-system/sw/bin` inside the boundary too.** Its programs are links into the store, and the floor grants the store
  paths of playpen's own coreutils and `sh` alone, which may be others.
- **A pinned set of tools that the sandbox grants.** It would be a second floor, kept here beside the one playpen has.

The costs: **a reviewer on NixOS has coreutils and `sh`, but no `grep`, `sed`, `find` or `awk`**, until playpen's floor has them. And
**only the module's floor is supported**: on a machine whose `PLAYPEN_FLOOR` names another, playpen grants that one, and the `PATH`
does not have its `bin`. The floor's path is playpen's own and is copied here, as playpen documents no command that reports it.

## Amendment: a generated launch script's interpreter fails preflight on this machine too (2027-01-01)

A playpen launch that runs a script quartermaster writes (such as `agy-phantom` for antigravity,
[#857](https://github.com/firefly-engineering/quartermaster/issues/857)) starts with `#!/bin/sh`, which on
NixOS leads into `/nix/store` and is not granted by playpen's floor.

- **What quartermaster generates, it grants.** A playpen launch resolves each generated script's
  interpreter on the launch machine, grants its resolved path when it lies outside system directories, and
  grants its nix store closure when it leads into `/nix/store`, with no `sandbox_toolchain` needed.
- **Preflight fails on this machine too** when that interpreter cannot be resolved or leads into
  `/nix/store` with an unknown closure, narrowing "on this machine it stays a warning" in the
  store-closure amendment above. `playpen` runs `agy-phantom` inside the boundary under the launch's
  policy, which for a worker also holds the devshell's closure, so a devshell holding the same bash
  store path would grant it; however, preflight cannot know any project's devshell, a reviewer gets
  none, and the script is quartermaster's own, so failing preflight is preferred—at the cost of holding
  back some worker launches whose devshell would happen to grant it. Only having nix answer for the
  store closure clears an unknown closure: naming the interpreter or its store path in
  `sandbox_toolchain` adds no library such as glibc.
