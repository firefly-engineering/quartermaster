# A fresh dispatch can run inside a playpen sandbox, and publishing stays outside

An unattended agent run (a `fresh` dispatch, bosun's above all) reaches everything the
developer's account reaches: the vault, rex, every checkout, the real `~/.claude*`, and the gh
and model credentials. A prompt injected through an issue body, or a plain mistake, can push,
merge, rewrite the vault or read another project's code. Permission prompts do not help: an
unattended run bypasses them.

[playpen](https://github.com/firefly-engineering/playpen) runs a program inside a boundary: it
sees only the directories, tools and environment a policy grants, and holds a phantom in place
of each credential, which playpen's broker swaps for the real one on the routes the policy
names. The design was worked out with the playpen agent, then checked by one real confined
`/implement` run ([#398](https://github.com/firefly-engineering/quartermaster/issues/398)).

So (settled with the developer on 2026-12-21, epic
[#397](https://github.com/firefly-engineering/quartermaster/issues/397)):

- **Opt-in, per harness.** `sandbox = "playpen"` on a harness puts every `fresh` dispatch on it
  inside a **sandbox**. Nothing is sandboxed by default. Only kind `claude` may opt in: playpen
  has no agy kind, and agy cannot move its state directory. The developer's own sessions are
  never wrapped.
- **Authoring inside, publishing outside.** The sandboxed worker only commits, unsigned. No
  write credential enters the boundary. A gate outside decides whether to publish at all, then
  signs the commits, pushes them and opens the PR.
- **The policy is quartermaster's**, generated at dispatch, outside the boundary, from the
  project's merged trunk, never from a run's branch: the trust is the one already placed in the
  repository. It is passed as `playpen run --policy <file>`, and holds:
  - the project's devshell closure as the toolchain, cached by `flake.lock` hash;
  - an explicit `PATH` of the closure's `bin` directories;
  - `HOME` set to a per-project area, so every tool's default cache and config directory
    lands inside, with no variable per language and nothing read from the host's;
  - `GIT_CONFIG_NOSYSTEM=1`, and a generated read-only jj config with the identity and
    `signing.behavior = "drop"`;
  - the model-API route, with the minter of the **account** the dispatch resolved
    ([ADR 0024](0024-a-tier-names-its-weakest-model-and-dispatch-picks-the-channel-with-headroom.md));
  - a GitHub API route with a read-only token, so the worker reads its ticket and a PR's checks
    and can write nothing.
- **Names.** The profile and workspace are `qm-<owner>-<repo>`, so a project's runs share one
  claude state directory and its cache areas. The granted root is the run's own checkout.
- **A clone per run**, not a jj workspace of the main checkout, so the main repository's store
  stays out of reach. `refresh` fetches a clone's commits into the main checkout before it
  removes the clone.
- **Seeded state.** quartermaster seeds the project's claude state so a first run reaches its
  prompt unattended: the onboarding flag, and the bypass-permissions consent when the
  harness's own arguments ask for that mode.
- **The report.** A sandboxed worker has no vault, no rex and no worklog tools. It writes a
  **report** file in its checkout, untracked, and stops. `refresh` reads it as hostile input:
  strict decoding, a fixed set of states, a summary with every link removed.
- **Quota readings come from outside**, through an entry point that needs no live session.
  [ADR 0020](0020-harnesses-are-configured-agents-and-accounts-are-paced.md)'s pacing
  otherwise stands.
- **A refusal.** When playpen does not run the agent it exits 125 with one line and a run id.
  That is a dispatch failure, distinct from a worker that exited, and the record stays `TODO`.

## What the spike measured

On this repo, playpen `64077b9`, macOS 27:

- A launch costs about 0.5s. A toy ticket through `/implement` ended in one unsigned commit
  and a well-formed report, and the commit was fetched from outside.
- rex shows the pane's foreground as `playpen`, and already attributes claude's status record
  to it. Only the pane's kind needs deriving from the record.
- The Keychain read behind the minter works with the screen locked.
- Under a `claude setup-token` grant the session is on the subscription, and its status line
  still carries `rate_limits`.
- The full gate does not pass inside: `nix fmt` needs nix, and tests that start git or jj with
  a scrubbed environment die on a denied `/etc`.

## Considered options

- **A write credential inside, scoped to the repository.** Rejected: the worker could push and
  open a PR on an injected prompt. With publishing outside, the worst a run does is waste a
  clone.
- **Signing inside.** Rejected: the signing key would have to enter the boundary, and a
  signature would then say nothing about who decided to publish.
- **A policy file in the project's repository.** Rejected: an agent's branch could widen its
  own boundary. Generating from merged trunk keeps the policy under review.
- **One profile per perimeter.** Rejected: a profile's state and areas would be shared across
  projects, so one project's run could read another's caches and session state.
- **A jj workspace of the main checkout.** Rejected: a workspace needs the main repository's
  store, which holds every other branch and the operation log.
- **Worklog tools inside, through MCP.** Rejected: the vault and rex are exactly what the
  boundary keeps out. A file read as hostile input is the narrowest channel back.
- **No GitHub access inside.** Rejected after the spike: the worker needs its ticket and its
  PR's checks, and anonymous reads are rate-limited. A read-only token cannot publish.
- **Sandboxing every dispatch by default.** Rejected: built-in defaults stay neutral, and a
  project with no flake has no closure to grant.

## Consequences

- A sandboxed run has stated limits: no nix inside (`nix fmt`, `nix flake check` and
  `flake.lock` bumps are checked by the publishing gate or CI), `$TMPDIR` in place of `/tmp`,
  no plugins or MCP servers, open network egress (playpen confines credentials, not the
  network), and a cold claude state on a project's first run.
- The publishing gate is where the project's full gate runs, on the fetched commits, before
  anything is signed.
- A harness gains `sandbox`. Config refuses it on any kind but `claude`.
- The developer's `CLAUDE.md` and skills are copied into the project's claude state: on the
  host they are symlinks into store paths outside the closure. The developer's `settings.json`
  is not: its hooks, plugins and MCP servers point outside the boundary.
- The launch names the model: under a setup-token, claude's default is not the developer's.
- `internal/rex` takes a pane's kind from the status record when the foreground is the
  supervisor.
- `refresh` gains the report reader, the fetch before a clone's removal, and the cleanup of a
  run's policy file.
- The worklog, implement and mass-implement skills gain a sandboxed worker's instructions:
  commit, write the report, do not push, do not record.
- Two Keychain items per account are the developer's to create: the setup-token grant and
  the read-only GitHub token.
