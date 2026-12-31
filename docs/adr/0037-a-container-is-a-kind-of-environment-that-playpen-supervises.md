# A container is a kind of environment, and playpen supervises it

A project that needs nix cannot be sandboxed on a Linux machine: playpen holds no nix daemon, and the `vm` kind is Tart's, which
runs on a Mac alone ([ADR 0032](0032-a-run-works-in-an-environment-and-playpen-is-one-kind.md)). There it runs bare or not at
all. So ([#816](https://github.com/firefly-engineering/quartermaster/issues/816), decided by the maintainer on 2026-12-31):

- **`container` is a third boundary**: one Docker container for each run, on any machine that declares the capability
  ([ADR 0033](0033-a-run-goes-to-a-machine-matched-by-capabilities.md)). It gives the need `nix`.
- **playpen starts it and stays outside**, as its supervisor, through its container mode
  ([playpen's ADR 0036](https://github.com/firefly-engineering/playpen/blob/main/docs/adr/0036-a-container-can-be-the-boundary-and-the-proxy-its-only-way-out.md)).
  It holds the minted tokens and brokers them. The container holds phantoms, and its only way out is playpen's proxy.
- **Nix inside is the container's own**, store and daemon. The machine's store and its daemon's socket are never given to it.
- **One base image, built by nix** on the machine, from a flake the config names, as a `vm`'s base is.
- **One volume for each project and `flake.lock`**, which holds that store with the project's devshell in it. It is prepared as a
  template is, by the same command and by bosun's ticks
  ([ADR 0036](0036-bosun-prepares-what-runs-start-from-and-prunes-it.md)).
- **Docker is declared and checked, not installed.** Preflight says what of it is missing.

## Why a container is accepted

A container shares the machine's kernel, so it is a weaker boundary than a virtual machine, and a flaw in the kernel or in Docker opens the
machine. That is accepted because of the machine it is for: one that holds no private data, no credential that can write, and
nothing but checkouts. A project says so itself, by its `isolation`: none gets a container that does not list it.

It is stronger than a `vm` in one thing: no real token is inside. An agent can still send the project's code anywhere, as the proxy
opens every destination but the machine itself: nix fetches from more places than a list would hold.

## How it was settled

- **It is a playpen's run but for the launch.** The checkout is a directory of the machine, mounted at its own path, so making,
  collecting and removing it, the tokens and their renewal are the code of a playpen's run, and the publisher sees no difference: it
  builds and tests nothing of the run's.
- **The container starts as root, and the agent never is.** A script starts the nix daemon, then becomes the user the checkout belongs to, with no
  privilege and no way back to one, and runs the harness in the devshell. The agent reaches the store through the daemon, which does not trust it: it
  adds to the volume that other runs of its project share only what the daemon accepts, and can have garbage collected there (below). The daemon's checks are all that protects
  the store, and they do not cover how a path was built (next).
- **The daemon's socket is the container's**, not the volume's, where nix has it: the daemons of two runs on one volume would
  take each other's clients.
- **Nix builds inside with no sandbox of its own.** That takes privileges a container is not given. So a build sees the container's `/tmp` and network, which the
  agent controls, and the agent can influence what it makes. The daemon registers that output as any other, in the volume that the project's other runs share.
- **A bad path can outlive its volume.** The next lock's volume copies what its devshell needs from the last one, which it trusts with no signature. So runs of one project are not isolated
  from one another through the store. Other projects are: no volume is shared between two. A project whose volume is suspect needs all of its volumes removed (`docker volume rm`) before the next is prepared.
- **Each launch evaluates the checkout's own devshell again**, as a guest does. The volume is keyed by `flake.lock`, and the flake's files may change without it. What a changed devshell adds is
  fetched or built then. When it does not evaluate, or takes over 15 seconds, the run has the devshell as prepared, and its pane says so. What was fetched stays in the
  volume, so a later launch gets further. `docker volume rm` on the volume has it made again from trunk.
- **It runs harnesses of kind `claude` alone.** `antigravity` starts through a wrapper that names programs of the machine.
- **A reviewer works in a playpen here**, as every reviewer.

## Considered options

- **Mount the machine's nix store and daemon.** Rejected: the daemon builds outside the container, as another user, so the boundary would
  contain nothing.
- **A store for each run.** Rejected: each run would fetch or build its devshell.
- **Tokens in the container, with an open network.** Rejected: that is what a `vm` does for want of a proxy, and playpen has one.
- **Podman and other runtimes.** Left out until somebody needs one.

## Consequences

- **A rootless Docker will not do.** playpen refuses one, as its proxy cannot listen on the networks of its namespace. The machine this was asked for
  ran one when it was decided, so it needs a rootful daemon, or a playpen that supports the other, before a run can start there. Preflight says so.
- Whoever may use a rootful Docker is root on its machine. That is the user of the machine's rex server, and never the agent: playpen refuses a
  mount that holds Docker's socket.
- Nothing collects garbage in a volume while its lock is current. The next lock's volume takes from it only what its devshell needs, and
  the old one is then removed.
- **A run that collects garbage may delete what another run built or is using**, as nix in one container does not see the processes of
  another. What the image holds and the prepared devshell are kept by roots of their own, so the other run builds or fetches the rest again.
- **The machine's firewall must let its containers reach the machine**, on the port of playpen's proxy, which differs by run: NixOS's own drops that by default. Preflight
  cannot tell, as it starts no container; the launch tries the proxy first, and starts no agent when it does not answer.
- **Nothing prunes a base image or a volume that no run can use**, an exception to [ADR 0036](0036-bosun-prepares-what-runs-start-from-and-prunes-it.md), on this machine as on another. An old base image stays for good.
  A volume of the current lock and an older base stays until a preparation for another lock, and that of a project that no longer works in containers stays for good. Each
  holds a whole nix store. The developer removes them: `docker image rm`, `docker volume rm`.
- **A project cannot use a `vm` on one machine and a `container` on another.** It names one environment, and `vm` and `container` in its `isolation` each need that one to be of
  its kind, so a config that lists both is refused. Moving a project to containers on a Linux machine gives up its guests on the Mac, though
  [ADR 0033](0033-a-run-goes-to-a-machine-matched-by-capabilities.md) has it list what it accepts over a pool of unlike machines. That takes an environment for each kind, which is not decided here.
