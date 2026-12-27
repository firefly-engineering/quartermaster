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
