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
  first one its machine offers, and a project that lists only `playpen` never runs bare.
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
  wrapper and deleted once the harness has started. It is never typed into a tab.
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
