# AGENTS.md

quartermaster is a suite of agent tools ([ADR 0009](docs/adr/0009-quartermaster-is-the-suite.md)).
Its first tool, the `worklog` Go binary, keeps the day's Obsidian worklog note and dispatches its
work to agents under rex, served as MCP tools. Read [`docs/spec.md`](docs/spec.md) first (bosun: [`docs/bosun.md`](docs/bosun.md));
decisions are in [`docs/adr/`](docs/adr/), terms in [`GLOSSARY.md`](GLOSSARY.md).

## Layout

Package details (files, types, ADRs and spec sections) live in each package's doc comment; read them with `go doc ./<path>`.

| Path | Holds |
|---|---|
| `worklog/cmd/worklog/` | the worklog binary's entry point |
| `bosun/cmd/bosun/` | the bosun binary's entry point |
| `bosun/internal/config/` | bosun configuration loading and wildcard project expansion |
| `bosun/internal/resolve/` | pure repository resolution for Linear issues |
| `bosun/internal/pace/` | timer pacing state and rule for deciding when to run a full tick |
| `bosun/internal/pass/` | non-blocking pass lock preventing overlapping bosun runs |
| `bosun/internal/readystate/` | cached tracker listing watermarks and triage state between ticks |
| `bosun/internal/stale/` | tracking of ready issues repeatedly skipped for the same reason |
| `bosun/internal/breaker/` | circuit breaker stopping triage on projects with consecutive stalls |
| `bosun/internal/backoff/` | exponential backoff state for unchanged watched pull requests, failed triages and failed implement picks |
| `bosun/internal/tick/` | orchestration of one full bosun tick across project resolution, state and passes |
| `bosun/internal/worklog/` | bosun's client for reading and mutating records through the worklog CLI |
| `bosun/internal/dispatch/` | bosun's dispatch pass for unblocking pull requests, starting ready issues and triaging |
| `bosun/internal/events/` | reporting and reconciling bosun tick events as worklog records |
| `bosun/internal/pulse/` | end-of-tick reporting of account quota budgets and dispatch caps to the worklog |
| `bosun/internal/automerge/` | bosun's merge pass checking policy gates and merging qualifying pull request stacks |
| `internal/ghstack/` | shared GitHub pull request stack discovery and async stack merging |
| `internal/glob/` | segment-based path glob matching for auto-merge policies and deny lists |
| `internal/vocab/` | shared record schema, states, kinds, run phases, stages and CLI conventions |
| `internal/command/` | direct external process execution, bounded calls and program lookup |
| `internal/decision/` | capped, structured model queries for automated workflow decisions |
| `internal/exectest/` | test helpers for writing fake executables and scrubbed environments |
| `internal/tracker/` | issue tracker abstraction with GitHub, Linear, Jira and beadwork implementations |
| `internal/tracker/trackertest/` | in-memory fake issue tracker for tests |
| `internal/identity/` | GitHub identity a project's work is done under: its gh login, commit author and signing key |
| `internal/identity/identitytest/` | test helpers making identities with a gh login on disk |
| `internal/projects/` | shared project checkout path resolution from a configured root |
| `internal/private/` | shared private beadwork tracker configuration, remote checks and runners |
| `internal/ghcache/` | persistent ETag cache for GitHub REST reads |
| `internal/ghcache/ghcachetest/` | fake GitHub CLI serving ETag-aware responses for tests |
| `internal/quota/` | agent plan usage parsing, pace evaluation, channel selection and metering |
| `internal/rex/` | client for driving local and remote rex sessions, tabs and panes |
| `internal/rex/rextest/` | in-process and on-disk fake rex implementation for tests |
| `worklog/internal/config/` | worklog configuration loading, environments, models, stages and dashboard surfaces |
| `worklog/internal/channel/` | resolving a work item's tier to a harness and model channel with quota headroom |
| `worklog/internal/dispatch/` | dispatching work items, claiming records and launching fresh and staged agents |
| `worklog/internal/checkout/` | checkout classification, trunk inspection and fetching, and worker identity files shared by dispatch and environments |
| `worklog/internal/filelock/` | cross-process exclusive file locking for environments and machines |
| `worklog/internal/vm/` | Tart virtual machine environment: provisioning, and running agents in guests and collecting their work |
| `worklog/internal/vm/vmtest/` | in-memory fake Tart, SSH and nix programs for virtual machine tests |
| `worklog/internal/upkeep/` | preparing the images and devshells runs start from, one at a time on each machine, and pruning unused images |
| `worklog/internal/placement/` | pure selection of a run's machine and isolation from its project's pool |
| `worklog/internal/environment/` | environment abstraction for preparing, preflighting, collecting and removing runs |
| `worklog/internal/environment/environmenttest/` | in-memory fake environment for tests |
| `worklog/internal/sandbox/` | playpen and host environments, here or on another machine, their tokens, devshell policies, preflight and run collection |
| `worklog/internal/engine/` | transactional vault mutation engine enforcing lock, hash, rename and commit |
| `worklog/internal/container/` | the base images and per-project nix volumes that containers start from, over Docker on any machine (ADR 0037) |
| `worklog/internal/container/containertest/` | in-memory fake Docker for tests |
| `worklog/internal/machine/` | local and remote execution abstraction for running commands and transferring files |
| `worklog/internal/machine/machinetest/` | in-memory fake machine and contract test suite |
| `worklog/internal/hosttools/` | bundled host CLI clients and environment built once at startup |
| `worklog/internal/record/` | work-item record store, frontmatter mutations, claims, reopens and run state |
| `worklog/internal/viewmodel/` | pure dashboard data model computing sections, rows, actions and pulse verdict |
| `worklog/internal/viewmodel/viewtest/` | shared test fixtures covering dashboard sections and actions |
| `worklog/internal/dashboard/` | generated Obsidian dashboard views, pulse rendering and digest-based upkeep |
| `worklog/internal/dashboard/basestest/` | evaluator checking generated Obsidian Bases expressions in tests |
| `worklog/internal/dash/` | live interactive terminal dashboard displaying the view model and invoking actions |
| `worklog/internal/note/` | daily worklog note parser locating addressable units by source byte range |
| `worklog/internal/refresh/` | reconciling records with trackers and rex, settling runs and cleaning up tabs |
| `worklog/internal/ritual/` | checking configured rituals and maintaining their worklog records |
| `worklog/internal/run/` | orchestrating sandboxed runs from worker report through review, rework and publish |
| `worklog/internal/signing/` | classifying commit signing agent failures and retrying lost connections |
| `worklog/internal/publish/` | pure publisher gates, run stage transitions, report parsing and PR formatting |
| `worklog/internal/runlog/` | shared data types for review items, rework, decisions and run progress |
| `worklog/internal/review/` | interactive review tab runner for pull request feedback and merging |
| `worklog/internal/send/` | sending prompts to project sessions, spawning agents and opening workspaces |
| `worklog/internal/server/` | MCP server exposing worklog tools and prompts from the embedded skill |
| `worklog/internal/trust/` | managing trusted workspace entries in Antigravity settings |
| `worklog/internal/tools/` | worklog operations exposed both as MCP tools and CLI verbs |
| `skills/worklog/` | the worklog skill, shared between the installed bundle and the embedded prompt (ADR 0005) |
| `skills/worktree-build-cache/` | skill verifying that fresh workspaces reuse shared build and test caches; skill-only (ADR 0010) |
| `skills/mass-implement/` | skill for implementing a dependency graph of tickets as a PR stack; skill-only (ADR 0010) |
| `skills/embed.go` | embeds the worklog skill into the binary |
| `skills/tiers.go` | extracts the tier list from the embedded worklog skill (ADR 0011) |
| `docs/examples/container/flake.nix` | the spec's example of a container image's flake, evaluated by the flake check `container` |
| `docs/examples/guest/flake.nix` | the spec's example of a guest flake, evaluated by the flake check `guest` |
| `docs/embed.go` | embeds documentation for tests that validate documented examples |
| `readme.go` | embeds the README for the test that loads its documented example |
| `.claude-plugin/plugin.json` | the skill bundle's manifest |
| `nix/` | package, skill bundle, home-manager module, guest and image builders for vm and container environments, `bare-host`, and checks |

## Development

- `direnv allow` or `nix develop`: the toolchain comes from toolbox (`go-toolchain`, `just`,
  `nix-toolchain`, `vcs-toolchain`). Add tools there, not ad hoc. The one exception is `bare-host`
  (`nix/bare-host.nix`), on Linux: it is a script of this repo, for `just test-bare`.
- `just check` runs fmt-check, lint and tests; `just flake-check` runs `nix flake check`.
  CI runs both, and `just test-bare`: the suite where `/usr/bin` holds only `env` and `/bin` only
  `sh`. That one is for Linux only, and needs unprivileged user namespaces.
- Every x86_64 Linux CI job uses `runs-on: ${{ vars.CI_RUNNER || 'ubuntu-latest' }}`, never a
  hardcoded label. `CI_RUNNER` is a repo variable, flipped org-wide by `just ci-runner` in
  firefly-engineering/.org. macOS and arm jobs stay pinned.
- `goToolchainVersion` in `flake.nix` picks one toolbox `go-toolchain` version for both the
  shell and the package; the package's Go is read from its pin map, never written here.
- Both binaries are built from `nix/package.nix` with one `vendorHash` (`proxyVendor`, so it
  does not depend on which packages a tool imports). Update it when `go.mod` or `go.sum`
  change.

## Worktree build expectations

- Build: `go build ./...` from the repo root. Tests: `just test`.
- Warm incremental: build 0.43s, tests 2.9s. Fresh checkout: build 1.4s,
  tests 2.9s. Measured 2026-12-25 (min of 3 runs; fresh build: one run), under load
  from other test runs, with the toolchain on `PATH` rather than in `nix develop`, and
  with a plain copy of the tree standing in for a fresh jj workspace. Measure with a fixed
  `TMPDIR`: `nix develop` sets a new one per run, which re-runs every test that reads it.
- Verdict: shared cache healthy. `just test` passes `-trimpath -buildvcs=false`
  so results hit across workspaces. A test must not open a fixture by a relative
  path: that keys Go's test cache by the checkout, and `worklog/internal/tools`
  re-ran in every fresh workspace (~30s) until its fixtures were embedded (#340; `note`,
  `quota` and `dashboard` in #343; `config` in #344). A fuzz target's `f.Fuzz` opens
  `testdata/fuzz` the same way: skip it unless `-fuzz` is set or a crasher is saved, as
  `FuzzSpliceNoop` does. Only `TestRealWorklog` re-runs on every `just test`
  by design (it builds the worklog binary, which Go's test cache cannot see), ~2.5s, and is
  the floor of the wall time. Uncached `worklog/internal/tools` (`-count=1`) is ~5s,
  its vault commits recorded in process (#582; ~30s with a real jj): it is the cost of any
  edit to a package it imports, not a cache miss.
- Tripwire: if a fresh-workspace `just test` exceeds 4s or `go build ./...`
  exceeds 3s, cache sharing broke: run the worktree-build-cache benchmark
  before touching build config. Headroom is ~1.0s at the last measurement.

## Conventions

- Parse markdown with goldmark and splice source ranges (ADR 0002). No regex parsers.
- No package reads the environment or cwd. `main` resolves paths and passes them down.
- A test fixture assumes only `env` in `/usr/bin` and `sh` in `/bin`: NixOS has no more there. It names
  tools bare, writes fake scripts with `exectest.WriteScript` and scrubs a `PATH` to
  `exectest.Path()`. `just test-bare` catches a breach; `just check` does not. The rule is in
  `go doc ./internal/exectest`.
- Every note mutation goes through the lock, check, rename and commit sequence (ADR 0006).
- Built-in defaults stay neutral: no developer's preference (a model, a harness, a path)
  becomes a default. A personal choice lives in that developer's own config, stated in full.
  A cosmetic marker may have a default, when a key turns it off
  ([#555](https://github.com/firefly-engineering/quartermaster/issues/555)).

## Agent skills

### Issue tracker

Issues live in GitHub Issues for firefly-engineering/quartermaster, via the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Triage labels

Default vocabulary: `needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: one `GLOSSARY.md` and `docs/adr/` at the repo root. See `docs/agents/domain.md`.
