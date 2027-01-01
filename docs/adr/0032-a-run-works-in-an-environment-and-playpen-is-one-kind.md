# A run works in an environment, and playpen is one kind

A sandboxed **run** works inside playpen
([ADR 0025](0025-a-fresh-dispatch-can-run-inside-a-playpen-sandbox-and-publishing-stays-outside.md)),
and the worklog calls playpen by name: its policy, its profile, its launch line, and a checkout the
publisher reads as a directory of the host. Some projects need more of a system than playpen can
contain, a nix daemon first: toolbox and turnkey cannot be worked on inside it. So (decided with
the developer, 2026-12-27):

- **An environment is where a run's agent works.** The worklog asks it five things and assumes no
  more: prepare (a checkout at the fork point, the tools, the minted credentials, the files a
  stage is given), the launch line a rex tab runs, collect (the commits and the report), preflight,
  and remove.
- **An environment declares what it allows** (nix inside, its network), so a project that needs
  more than its environment gives is refused before the launch.
- **Three kinds:** `playpen`, today's; `vm`, a disposable virtual machine per run; `host`, an
  agent with no boundary, which is today's session agent said aloud. Environments are named in the
  config and a project or an owner names one. A harness's `sandbox` key is read as the playpen
  environment, with a warning.
- **Work leaves an environment by transfer, never by a shared directory.** The publisher fetches
  the commits into its own repository and copies the report out, one capped file, parsed as
  hostile input. For playpen this is what a clone's fetch already does.
- **The publisher is unchanged**: outside, trusting nothing from inside, never building or testing
  a worker's commits. No environment holds a credential that can push.
- **A review always runs in a local playpen**, over the collected commits, whatever the
  implementer's environment: it only reads.
- **The first `vm` is Tart with a Linux guest**, started from one base image built by nix and
  pinned by hash, holding nix, git, jj and the harness; the project's devshell is entered inside.
  Its egress is open, because nix needs it, so **a `vm` run is a weaker boundary than playpen**:
  the model token inside can be sent anywhere. An allow-list through a proxy on the host, and
  Tart's own filter, which needs root, are later options behind a config key.
- **Each environment caps its concurrent runs**, beside bosun's caps.

ADR 0025's "no nix inside" holds for playpen. A `vm` may declare nix.

## Considered options

- **Widen playpen's policy for those projects.** A nix daemon builds as another user outside the
  policy's reach; a policy that allows it contains nothing.
- **Lima, or Apple's `container`.** Both are Apache-2.0. Lima has no egress filter and mounts the
  home directory unless told not to; `container` has no per-run clone and Linux guests only. Tart
  is source-available (FSL-1.1, forbidding only a competing commercial offering), not open source:
  if that stops being acceptable, Lima is the fallback, and it becomes a kind of its own.
- **A seam for VM tools.** One implementation is an assumption, not a seam; a second tool is a
  second kind when someone needs it.
- **A macOS guest now.** Needed to build darwin derivations, but at most two run at once on a Mac
  and no image exists. Later, as its own environment.

## Consequences

- The run module stops reading a checkout's files directly; `collect` is its only way in.
- Nothing measured yet: a guest's boot time and a nix build inside one are the first things the
  implementation proves.
- A machine reached through rex fits the same five operations, and is not built.

## Amendment: a warmed template per project and lock (2026-12-27)

Measured on the day of the decision
([research](../research/vm-environment.md),
[#679](https://github.com/firefly-engineering/quartermaster/issues/679)): a guest cloned from a
template is ready in about 8 seconds, but one that enters toolbox's devshell with an empty store
takes 14 minutes, and 5 seconds the second time. "One base image, the project's devshell entered
inside" would pay those minutes on every run. So (decided with the developer):

- **A run's guest is a clone of a template that already holds its project's devshell.** The base
  image is still one, built by nix; from it the worklog makes a template per project and
  `flake.lock`, by entering the devshell once, and keeps it stopped. A changed lock makes a new
  template and the old one is removed. This is the `vm` kind's form of playpen's devshell cache.
- **Preparing a template is not a run**: it holds no agent and no credential, and a run whose
  template is not ready waits, with a line saying so.
- **The guest's disk is sized for the store**, 80 GB or more by default for a project that builds
  from source; a sparse disk costs what is written.
- **Tart stays the tool.** Its clone took 0.05 seconds and its boot 8; Lima was not measured.

Still unmeasured, and for the implementation to prove first: a harness inside the guest, more
than one guest at once, and the memory a guest costs the host, which read twice the guest's own.

## Amendment: a machine is not a kind (2026-12-27)

"A machine reached through rex fits the same five operations" is withdrawn. Where a run happens
and how it is isolated there are two things
([ADR 0033](0033-a-run-goes-to-a-machine-matched-by-capabilities.md)): a machine offers kinds of
environment, and an environment's cap becomes its machine's.

## Amendment: which playpen reviews (2026-12-27)

"A review always runs in a local playpen" did not say which one, when several environments are playpens
or none is configured. [#696](https://github.com/firefly-engineering/quartermaster/issues/696) left that
open; this answer was made with its implementation, and is the developer's to confirm on its pull
request:

- **A playpen reviews its own runs.** Its reviewer gets the same playpen command as its implementer.
- **The default playpen reviews all others**: those of a project that names no environment, and of any
  kind but `playpen`. It is there whatever the config names, so a review never waits on a table being
  written, and no key chooses a reviewer's environment.
- **A reviewer counts in the environment it works in.** The default playpen has no cap, so a run whose
  reviewer works there holds no place in its own environment meanwhile.

## Amendment: an open run keeps its environment (2026-12-27)

Decided with the developer on [#697](https://github.com/firefly-engineering/quartermaster/issues/697), as
a project moved to another environment changed how its open runs were treated:

- **The record says where a run works, not today's config.** Every `fresh` claim writes the
  environment's name, or `+sandbox` or `+none` when none is named. The run's later agents, its collect
  and remove and its place in a cap go by it, and a new `fresh` dispatch writes it anew. A record from
  before the key follows the config.
- **A recorded name the config no longer has is refused and warned about.** No other environment takes
  its place: the default one would look for the run where it never was.

Following from these, in the implementation: each checkout has its own value, so the spare one a rework
left stays in its environment when a claim moves the run. A run's stages are not recorded: they are its
project's in today's config, so the open runs of a project moved to the host are published with no rework or
review. A run already at its review, or answering one, is refused at the review gate instead: a move must not
publish what a blocking recommendation stops ([ADR 0029](0029-a-run-goes-through-stages-and-every-loop-is-counted-in-code.md)).
The developer forces it, sends it back, or gives the project its review stage again. (Amended below: the
review is recorded.)

A known limit, for the `vm` kind: a new `fresh` dispatch of a moved project reuses the run's checkout and
records the new environment over the old one, so what the earlier environment kept of the run is never
removed. Today nothing is lost by it, as every playpen keeps its runs in one state directory and the host
keeps nothing. A virtual machine would be leaked: before `vm` is built, such a claim has to remove the run
from the environment recorded before it.

## Amendment: an open run keeps its review (2026-12-27)

Decided with the developer on [#706](https://github.com/firefly-engineering/quartermaster/issues/706), as
a run could still be published unreviewed because its project's configuration changed:

- **A claim records that a review is owed** (`review_owed`), and the run keeps its review stage whatever
  the configuration says later. If no reviewer can be started, the run is not published; `worklog publish
  --force` is the way out. A new `fresh` dispatch decides it anew; a refused run sent
  back is the same work, and still owes it. So does one sent back from its review, or from answering
  one, whose record has no key: sending it back is no way past that review either.
- **Only that it is owed is recorded**, not the stage's `tier`, `rounds` or `docs`: those are today's
  configuration's, or the built-in defaults.
- **The rework is not kept.** It is no gate on what is published, so turning it off takes effect on open
  runs.

A record without the key follows the configuration, with the refusal above for one already at its review.
That is a record from before the key, and also a run claimed with no review stage: it is reviewed if its
project is given one later, and can lose it again.

## Amendment: an environment is asked whether it is ready for a project (2026-12-27)

"The worklog asks it five things and assumes no more" is now six. (A seventh, asked only on another machine, is in [ADR
0033](0033-a-run-goes-to-a-machine-matched-by-capabilities.md): renewing a run's tokens.) The template amendment has a run wait for
its template, but preflight is given harnesses and no project, so only prepare found one missing, after the
checkout was made. [#719](https://github.com/firefly-engineering/quartermaster/issues/719) left two ways
open, a preflight given the project or an error of the dispatch's own. This takes some of both, and is
the developer's to confirm on its pull request:

- **The sixth question is whether the environment is ready for a project.** A `vm` answers by the template of
  the project's trunk; a playpen and the host always are (but for a playpen on
  another machine, by the [amendment below](#amendment-a-playpen-on-another-machine-can-be-not-ready-2026-12-28)). Preflight stays about harnesses.
- **It is asked before anything is closed, made or claimed, and before the cap is counted**, at every start
  of an agent there: a fresh dispatch and each later stage. So a refusal at the cap says that the template
  is there. A lock that changes after the question is refused by prepare, with the same error.
- **The refusal is an error of its own, naming the command that ends the wait**, `worklog environment
  prepare <name> <owner/repo>`. That command also takes a project that has moved elsewhere, while an open run
  of it was claimed in the environment.
- **The wait is the project's alone.** A full environment holds every project's work in it; a missing template
  holds one project, and the environment's others go on.

## Amendment: a base is switched to its whole configuration (2026-12-27)

devbox's installer installs a small system of its own, so a base had neither jj nor the caller's modules.
[#733](https://github.com/firefly-engineering/quartermaster/issues/733) left two ways open: switch the base to
the whole configuration as it is prepared, or have devbox install that. This takes the first, as the issue's
triage recommended, and is the developer's to confirm on its pull request:

- **The worklog switches the base.** It builds the whole system on the host, copies it to the installed guest,
  sets it to boot, and keeps the base only once it has come back as that system.
- **`lib.mkGuest` authorizes the worklog's key**, from the variable devbox's installer reads. Only the
  installer's system had it, so the switch would have locked the worklog out.
- **Passwords are locked.** The installer gives the user and root a known one. The whole configuration has no
  password login and no mutable users, and a base whose sshd still takes passwords is not kept.
- **The installer's system is removed** once the base runs the whole configuration: its generation and its
  `/etc/nixos/configuration.nix` would lead a guest back to root logins and passwords.
- **Not devbox.** Its installer writes a bootstrap system as text into the image, and means a rebuild over ssh
  to replace it. To install the whole configuration, the image would have to carry the caller's flake or its
  built system: a change to devbox, for a step the worklog can do with what devbox already gives.

## Amendment: a run in a guest (2026-12-28)

Decided with the developer on [#748](https://github.com/firefly-engineering/quartermaster/issues/748): a run's
guest is a clone of its project's template and stays until the run is settled; the tokens reach the harness by a
file that a wrapper deletes before it starts it; and the harness is the guest's own. Following from these, in
the implementation, and the developer's to confirm on its pull request:

- **The run keeps a checkout on the host, in which no agent works.** It is what the guest's is made from, what the
  tab opens in and what the reviewer reads, brought to the collected commits. So a claim, a cap, a removal
  and a review go by a path on the host, as they do for the other kinds. Only the guest is collected.
- **A missing harness is the sixth question's to report, not preflight's.** Each project has a template of its own, and its
  devshell may be what brings the harness, while preflight is given no project. What a template can run is listed once, as it is warmed.
- **A `vm` runs harnesses of kind `claude` alone.** No token is renewed in a guest: `claude`'s lasts a year,
  `antigravity`'s an hour. The GitHub token does run out there too, and the agent then goes on without it.
- **"A known limit" above is resolved.** A `fresh` dispatch that moves a run out of a `vm` brings its commits to the
  host's checkout, and removes the guest once the run is claimed elsewhere. A run whose checkout was made in another environment is refused by a `vm`.
- **A guest is stopped while its pull request waits.** The cap counts the runs with an agent running, as for
  the other kinds, so an open pull request holds no place; a guest left up for each would take the host's
  memory without bound. So `refresh` stops the guest of a published run with no agent, and deletes nothing: the
  next agent finds it as it was.
  That such a guest is stopped, and that one left up is not counted, the developer confirmed on [#754](https://github.com/firefly-engineering/quartermaster/issues/754), with
  a known limit: the guest of a run that waits on them (a question, a stuck or refused run) or for its publisher or its review
  stays up and is not counted. It is not counted because those waits would then stop unattended dispatch. It stays up
  because the developer answers a question or a stuck run in the tab its agent still has, and because
  `IN_REVIEW` with no tab was the one long wait to settle, which keeps the rule simple. That is no safety constraint: the stop looks for an
  agent in the guest itself, so it could serve a waiting run whose tab is closed, as the next point has it do.
- **So is the guest of a run that waits on the developer, once its tab is closed**
  ([#762](https://github.com/firefly-engineering/quartermaster/issues/762)). It narrows the limit above: `refresh` stops the guest of a
  `WAITING` run, in every phase, when its record has no `pane` or rex no longer lists it. What stays up, uncounted and without bound, is the guest of a run that waits with its
  tab open, of one whose pane is on another machine, as this rex cannot say whether its tab is gone, of one with no `pane` whose new report is
  refused, as only reading it again tells why, of one `IN_PROGRESS` that waits for its publisher or its review, which `refresh` reads to move it on, and of a
  first implementation while it is reworked. `refresh` reads the report of most `WAITING` runs again at each pass, which would start such a guest
  each time. So one stopped after its report was read is marked, and not started for that until something else starts it.
  The mark, not the stopped state, says so: a guest that a restart of the host stopped may hold a report nobody has read.

## Amendment: a playpen on another machine can be not ready (2026-12-28)

A playpen was always ready for a project, since its launch builds the devshell it lacks. On another machine that launch has
10 minutes, and toolbox's devshell took 14 in an empty guest, so a first dispatch there could fail after its checkout was made. As the developer
decided ([#770](https://github.com/firefly-engineering/quartermaster/issues/770)):

- **A playpen elsewhere answers the sixth question** by the devshell of the project's own flake: it is ready when the closure kept there for
  trunk's `flake.lock`, and its store path, are there. Only those are looked at, and no nix runs. A machine that does not answer is said as
  that, never as one that is not prepared.
- **The refusal is the one a missing template gives**, and names `worklog environment prepare --machine <machine> <owner/repo>`. It takes the machine
  and not an environment, as the default playpen has no name and all the playpens of a machine share what is built.
- **What is prepared has a GC root of its own.** A run's root goes with the run, and a garbage collection could then take the devshell.
  It is named after the lock, so a build whose connection dropped, and which ends after a later preparation, cannot point that one's root back at an older devshell.
- **No launch there builds the project's own flake, however short the build.** The cost is one preparation on each machine for each
  change of the lock. To wait only after a launch had timed out once would lose that first dispatch.
- **A devshell given as a flake reference is still the launch's to build**: only nix could tell whether it is there. So is everything on the main machine.

## Amendment: what no record accounts for is swept (2026-12-29)

A worklog killed between making a guest and claiming its run left a guest that nothing removed
([#780](https://github.com/firefly-engineering/quartermaster/issues/780)). So an environment that may keep
something of such a run is asked one thing more, at each `refresh`: to delete it (`Sweeper`). Only the `vm`
kind is one. The first point below is narrower than the issue asked, which was to delete every guest that no record
accounts for. It was made with the implementation, and is the developer's to confirm on its pull request:

- **Two things must agree before a guest is deleted**: no record accounts for it, and the environment marked
  it as holding nothing wanted, from its making until its run is claimed, or once it was to be removed. A missing
  record alone proves nothing: reopening one drops its checkout, and another vault's are not seen.
- **A dispatch holds the guest until its claim is written**, and the records are read again under that hold.
- **A mark that cannot be removed at the claim is a warning of the dispatch**, as only the record then keeps that guest.
- **A guest that is not marked is never deleted for want of a record.** One may be leaked, and the developer
  deletes it: that costs a disk, and the other mistake costs a run's work.

## Amendment: a default environment (2026-12-30)

A harness's `sandbox` key was also a catch-all: it boxed every `fresh` dispatch on the harness, whatever the
repo. "A project or an owner names one" had nothing in its place, so a config that dropped the deprecated key
ran each repo no table covers on the host, with nothing saying so. Decided with the developer on
[#799](https://github.com/firefly-engineering/quartermaster/issues/799):

- **`[projects] environment` names the default environment**, for every project that neither names one nor has
  an owner that does, a repo no table covers included. It has no built-in value, and unset nothing changes.
- **It is the lowest level.** An owner's or a repo's `environment` replaces it. A project that takes it is
  treated as one that names it: it wins over a harness's `sandbox`, and a claim records its name.
- **It drops no `isolation`.** A repo that names its own environment ignores its owner's `isolation`; one that
  takes the default does not, and the `isolation` filters the default as any environment.
- **The deprecation warning names it**, so that following the warning leaves no repo on the host.

Following from these, in the implementation, and the developer's to confirm on its pull request:

- **A `playpen` default is refused at load when the default perimeter cannot use it**: when the accounts that are not
  reserved leave a tier with no channel playpen can run, as for a project that names one. A repo no table covers
  has that perimeter, so this holds even when every project listed has `accounts` of its own.
- **bosun is told of it.** `projects_read` gives it as `default_environment`, and its `default_accounts` leaves out the
  accounts that cannot run in it. bosun would otherwise take a project the worklog does not list for one with no environment.

Not taken: a `"*/*"` project table, which needs merge rules for every other key to solve this one; and a
warning on a `fresh` dispatch that names no environment, which still runs it on the host, or a refusal, which
breaks every config that names none today.

## Amendment: an image is made from the one before it (2026-12-31)

A changed guest or `flake.lock` remade the base from an empty disk and each template from the bare base, so all of it was
transferred again ([#807](https://github.com/firefly-engineering/quartermaster/issues/807)). Now a base is a clone of the last base, switched
to its own system, and a template a clone of the project's last. Following from this, in the implementation, and the developer's to confirm on its
pull request:

- **It passes what a fresh one passes, and is collected before it is kept.** The checks and the clean-up are the same code.
  One that fails is an error, not a silent start from scratch, which would hide it behind minutes; `--from-scratch` is the way out.
- **Ten steps, then one from scratch.** What a home and `/var` gather, and whether the Mac gets trimmed space back, are not known. The
  number is a guess until sizes are seen, which each preparation prints.
- **A new base still forces new templates.** They are cheap now, and a template's name keeps saying which system it holds.
- **An old template outlives its lock until the next is made**, even when its last guest ends, since it is what the next is made from.

## Amendment: preparing is bosun's (2026-12-31)

The base and the templates are no longer the developer's to prepare and to delete, unless they turn that off:
[ADR 0036](0036-bosun-prepares-what-runs-start-from-and-prunes-it.md).

## Amendment: a fourth kind (2026-12-31)

`container`, for a project that needs nix on a Linux machine, where there is no Tart:
[ADR 0037](0037-a-container-is-a-kind-of-environment-that-playpen-supervises.md). Its checkout is a directory of the machine, as a playpen's is.

## Amendment: an environment for each kind (2026-12-31)

A project named one environment, and `vm` and `container` each need one of their kind, for its base. So a project could not
have guests on a Mac and containers on a Linux machine from one pool, though its `isolation` lists what it accepts over unlike
machines ([ADR 0033](0033-a-run-goes-to-a-machine-matched-by-capabilities.md)).
[#829](https://github.com/firefly-engineering/quartermaster/issues/829) left open how it names one for each: a list, a table by kind or a default
environment for each kind. The list, and the rules for bosun that follow from it, were chosen with the implementation, and are the developer's to confirm on its pull request:

- **`environment` takes a name or a list of names, at most one of each kind**, in a project, an owner's table and `[projects]`.
  Each level replaces the one below it whole, as `pool` and `isolation` do.
- **The kind a run is isolated as says which it works in.** With none of that kind, `playpen` is the default playpen and `host` no
  environment, as before. With no `isolation`, a project accepts the kinds of its environments, in the list's order.
- **A dispatch chooses among several** as it does over an `isolation`, when no machine is configured too.
- **An open run is not touched**: its record holds the name of the one it was claimed in.
- **bosun holds no run for a harness that fails its preflight when the project's runs may be claimed in different environments**, once a machine is configured for it. Which one a run gets
  then follows from its machine, its issue's labels and its tier, as a kind in which no harness of the tier can start is passed over. The worklog's dispatch alone settles that. It checks that environment, and answers with a wait.
  For the same reason a template that is missing holds back only the project's work of the same tier and labels, and not all of it. What counts is where runs may be claimed, not how many
  environments the project names: `environment = "guest"` with `isolation = ["vm", "playpen"]` gives a guest or the default playpen, and is no different.
- **With no machine configured the tier still chooses, and bosun does not follow it**: the dispatch checks no preflight then, so bosun holds all of the project's runs for the environment of its first
  kind, and for any template that is missing, runs that would go into another included. Only an environment at its `max` is told by the name in the refusal. A `[machine.<name>]` for this machine lifts the limit.

Not taken: a table by kind, `environment = { vm = "guest" }`, which says again what the `[environment.<name>]` table says and could
disagree with it; a default environment for each kind, which would have two projects that want different `vm` environments
override it; and two environments of one kind for one project, as a `vm` for each machine, which nobody needs yet.
