# Can a disposable Tart VM be a run's environment?

Research for [#679](https://github.com/firefly-engineering/quartermaster/issues/679), serving
[ADR 0032](../adr/0032-a-run-works-in-an-environment-and-playpen-is-one-kind.md). Measured
2026-12-27 on an Apple silicon Mac (128 GB memory, macOS 27.2.1) with Tart **2.43.0** from
Homebrew (`openai/tools/tart`) and Determinate Nix 3.26.0. Every VM made was deleted afterwards.

## Short answer

Yes for Tart, with one condition. A guest cloned from a template is ready in about 8 seconds, and
work leaves it by `git fetch` and one copied file with no shared directory. But a fresh guest
entering a project's devshell took 14 minutes for toolbox and did not finish for turnkey, so **the
nix store must not start empty on each run**: the clone has to come from a template that already
holds the project's devshell.

Go for Tart; Lima was not needed and not measured.

## What was measured

The guest is NixOS, aarch64-linux, 8 GB memory, 40 GB disk, built with
[firefly-engineering/devbox](https://github.com/firefly-engineering/devbox), which already builds
NixOS guests for Tart. The guest was the system devbox's installer leaves (nix with flakes, git),
without its second step that applies a workload module.

| Step | Result |
|---|---|
| Build the installer image (`…config.system.build.devboxInstaller`) | 7 min 0 s, 1.3 GB |
| Install the template, headless, unattended | 42 s |
| `tart clone` of the 3 GB template, five runs | 0.05 to 0.06 s |
| `tart run --no-graphics` to a first SSH command, five runs | 8.15 to 8.29 s |
| A command over SSH | 0.10 s |
| `tart stop`, `tart delete` | 0.13 s, 0.05 s |
| toolbox: `git clone`, then `nix develop -c true`, store empty | 0.8 s, then 13 min 57 s |
| toolbox: `nix develop -c true` again | 5.1 s |
| turnkey: `nix develop -c true`, store holding toolbox's | failed after 11 min 2 s: no space left |
| `tart clone` of that guest, 38 GB on disk | 0.58 s |
| Boot the warm clone to SSH; toolbox `nix develop -c true` in it | 12.3 s; 9.1 s |
| `git fetch --depth 1` of a commit made in the guest, over SSH, into a bare repository | 1.34 s |
| Copy a 27 kB file out with `scp` | 0.09 s |

## Findings

1. **A warmed template is the store's cache.** Clones are copy-on-write, so a guest cloned from one
   that has entered the devshell enters it again in seconds. This is the VM's form of what playpen
   does per `flake.lock` hash: one template per project and lock, rebuilt when the lock changes, a
   run always a clone of it. A read-only share of the host's `/nix/store` would not help: the
   host's store is darwin's.
2. **40 GB is too small.** toolbox's devshell alone grew the store from 2.3 GB to about 30 GB, and
   turnkey's then failed building a Rust tool from source with the disk at 89%. turnkey's devshell
   is therefore not measured. A guest for these projects needs 80 GB or more; a sparse disk costs
   only what is written.
3. **Building the guest needs a Linux builder that answers.** With the configured remote builder
   stopped, the image build waited ten minutes on it and was killed. With `--option builders ''`
   the machine's own builder (Determinate's) built it. The environment's preflight has to check
   this, or the build has to name its builder.
4. **`tart exec` needs a guest agent** the NixOS guest does not carry. SSH worked for everything,
   with a key given at install (`DEVBOX_PARENT_PUBKEY`). `tart ip` gives the address once the guest
   has one.
5. **Memory.** The guest saw 7.9 GB. On the host, the Virtualization service process of that guest
   showed 15.5 GB resident after the toolbox build, about twice the guest's memory. Not explained
   here; the cap on concurrent VM runs should assume it until it is.
6. **The newer Tart was not needed** for anything above: clone, headless run, `ip`, `stop` and
   `delete` exist in 2.30.6 too. It was installed because nixpkgs' build of Tart no longer builds
   on this macOS (the nix daemon is refused the change of flags on a signed app bundle).

## Not measured

- A harness inside the guest: its Linux arm64 program and a minted token in its environment.
- devbox's second step, which applies a workload module (the agent image proper, with jj).
- Egress control: Tart's `--net-softnet-allow` needs root and was left alone.
- A macOS guest, and Lima.
- More than one guest at once.

## Commands

```sh
# the template, once
DEVBOX_PARENT_PUBKEY=key.pub nix build --impure --option builders '' \
  "path:$dir#nixosConfigurations.qm-agent-base.config.system.build.devboxInstaller" -o installer
tart create --linux qm-agent-base --disk-size 40 && tart set qm-agent-base --memory 8192
tart run --no-graphics --no-audio --disk "${iso}:ro" qm-agent-base   # installs, then powers off

# a run
tart clone qm-agent-base qm-run-1
tart run --no-graphics --no-audio qm-run-1 &
ssh -i key -o IdentitiesOnly=yes "devbox@$(tart ip qm-run-1)" true
git -C pub.git fetch --depth 1 "devbox@$(tart ip qm-run-1):toolbox" HEAD
tart stop qm-run-1 && tart delete qm-run-1
```

The template's flake was `devbox.lib.mkDevbox` with `system = "aarch64-linux"`,
`hypervisor = "tart"`, `vm = { memoryMB = 8192; diskGB = 40; }` and devbox's minimal workload
module plus git and jujutsu.

## Created and removed

`qm-agent-base`, `qm-run-1` to `qm-run-5`, `qm-run-nix`, `qm-run-nix2`, `qm-run-warm`: all deleted.
The installer image is a store path with no root left, for the garbage collector. The developer's
own `ash-devbox` was not started or changed.

## 2026-12-29: the first real runs, on toolbox

The hand run of [#749](https://github.com/firefly-engineering/quartermaster/issues/749), on the same
Mac, with the `vm` kind as built: `max = 1`, then 2, 8 GB guests with 80 GB sparse disks, and a
remote aarch64-linux builder (a NixOS VM on the Mac).

### Results

| Step | Result |
|---|---|
| `worklog environment prepare`, base and toolbox template, dependencies mostly in the builder's store | 11 min 40 s |
| Base and template on disk | 5 GB and 29 to 31 GB |
| Dispatch to published PR, a one-file version bump | about 2 min |
| Three runs | published as [toolbox#13](https://github.com/firefly-engineering/toolbox/pull/13), [toolbox#17](https://github.com/firefly-engineering/toolbox/pull/17) and [toolbox#18](https://github.com/firefly-engineering/toolbox/pull/18); CI passed on each |
| Token in the pane's scrollback or the guest's process arguments; token file while the agent ran | none; gone (one run checked) |
| Two guests of one template at once | different IPs and `/etc/machine-id`, SSH reached each ([#723](https://github.com/firefly-engineering/quartermaster/issues/723)) |
| `tart stop` of a guest a few seconds into its agent's work | `refresh` started the guest again and, on its second pass, reported the run `WAITING`, worker exited; a `fresh` dispatch reused the run and published it |
| Guest after publish | stopped, kept until the run is settled |

### What failed first

- **A devenv devshell** could not be entered in a guest, so no template was made
  ([#773](https://github.com/firefly-engineering/quartermaster/issues/773), fixed: `devenv = true`).
- **Claude's folder-trust dialog** stopped the agent
  ([#775](https://github.com/firefly-engineering/quartermaster/issues/775), fixed).
- **A guest claude that reports no status** (OSC 7501) is not seen by rex, and the dispatch fails as
  `ssh did not start`. 2.1.220 sends none, 2.1.358 does
  ([#777](https://github.com/firefly-engineering/quartermaster/issues/777), open).
- **Determinate's native Linux builder** took the build whenever the remote builder could not be
  reached, and the initrd failed there on `ncurses`'s `share/terminfo/l/linux`, which the Mac's
  case-insensitive store holds under another name. `preflight` had accepted the builder. One build
  with `NIX_CONFIG='max-jobs = 0'` put the dependencies on the remote builder.

### Seen, not investigated

- `/implement` did not run as a skill in the guest ("It runs only when you type it at the prompt");
  the agent carried on from the prompt.
- `jj` over a plain SSH in the restarted guest failed with `Found an invalid config ID`.

### Not measured

- Memory per guest: the guests' Virtualization processes were not told apart from the builder's.
- Whether work in progress survives a stopped guest: the stopped agent had barely started.
- A reviewer of a guest's run: toolbox has no review stage.
- turnkey.
