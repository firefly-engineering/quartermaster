# AGENTS.md

quartermaster is a suite of agent tools ([ADR 0009](docs/adr/0009-quartermaster-is-the-suite.md)).
Its first tool, the `worklog` Go binary, keeps the day's Obsidian worklog note and dispatches its
work to agents under rex, served as MCP tools. Read [`docs/spec.md`](docs/spec.md) first (bosun: [`docs/bosun.md`](docs/bosun.md));
decisions are in [`docs/adr/`](docs/adr/), terms in [`GLOSSARY.md`](GLOSSARY.md).

## Layout

| Path | Holds |
|---|---|
| `worklog/cmd/worklog/` | the `worklog` binary's entry point |
| `bosun/cmd/bosun/` | the `bosun` binary's entry point: `version`, `tick`, `config check` ([`docs/bosun.md`](docs/bosun.md), ADR 0015); `clients.go` looks up the tick's programs and builds its clients, once; its tests are the command line's and one end-to-end tick |
| `bosun/internal/config/` | bosun's config loading: defaults, then `bosun.toml`, then `--config`; `Expand` turns `projects."<owner>/*"` tables into projects each tick |
| `bosun/internal/resolve/` | which repo a Linear issue belongs to: note section, `repo:` label, sole candidate (ADR 0013) |
| `bosun/internal/pace/` | whether a firing of the timer runs a full tick ([`docs/bosun.md`](docs/bosun.md), "Pace", ADR 0026): the pace state (`pace.json`: last tick's end, last change, low budget, reports seen), the rule over it, and the wake file |
| `bosun/internal/pass/` | the pass lock: a non-blocking flock in bosun's state directory, so passes never overlap |
| `bosun/internal/readystate/` | `ready.json` in the state directory: per listing key, the watermark, last full-list time and kept ready issues (blocked ones too, with their blockers) or an owner's triage candidates, so a listing asks GitHub for the changes since; the comments of a triage candidate until it changes; the refs already announced as waiting; the project the last round of triage candidates started with (docs/bosun.md) |
| `bosun/internal/stale/` | since when each ready issue has been skipped for the same unexpected reason (`stale.json` in the state directory), and which are overdue against `[dispatch] stale_after` (docs/bosun.md, "Stale skips") |
| `bosun/internal/breaker/` | the triage pass's circuit breaker (`breaker.json` in the state directory): per project, the triages running, how many stalled in a row with no comment, and whether triage is stopped (docs/bosun.md, "The circuit breaker") |
| `bosun/internal/backoff/` | per-ref backoff state in bosun's state directory (`backoff.json`): an unchanged watched PR or stack is re-checked at doubling intervals up to a cap, a change resets it; a triage whose agent failed to start waits the same way (docs/bosun.md, Backoff) |
| `worklog/internal/sandbox/preflight.go` | what a playpen launch lacks on a `PATH`, reached through the environment's `Preflight`: `dispatch.launch` runs it before it starts any new agent (a fresh dispatch, a rework, a review, a response), `worklog preflight` and the `preflight` tool report it, and bosun's tick holds the failing harness's work (`bosun/internal/dispatch/preflight.go`, docs/bosun.md, Preflight) |
| `bosun/internal/tick/` | what a full `bosun tick` runs below `main`: `Projects` makes the effective project set (wildcards, private checks, `Projects.md`, the worklog's resolution, in that order), one state type opens and saves the state directory's stores (nil is off), and the passes are run with them, over the ready `Clients` `main` gives it (it looks up no program); `Due` is whether a firing runs a full tick; its tests are in process (`fakes_test.go`), the steps' order included |
| `bosun/internal/worklog/` | bosun's client of the worklog CLI (`worklog note read`, `record`, `part`, `item`, `batch`, `dispatch`, `workspace`, `transition`): a project's watched PRs and dispatch branches (from the records) and next Part number (when the journal has its section), today's objectives and the open records, one record by id or ref in any state (each is `internal/vocab`'s `Record`), writing a Part or a record, dispatching one (`ErrClaimed` when refused as claimed), moving one; a write returns the record as the worklog wrote it |
| `bosun/internal/dispatch/` | the dispatch pass (ADR 0015 steps 2-4): unblock `IN_REVIEW` items whose PR has a red check, new review comments or a conflict with its base (`unblock.go`), then pick `ready-for-agent` issues of the opted-in projects, rank them, hold the caps, upsert an *Agent queue* item and `fresh` dispatch it, related issues as one batch (`group.go`, pure, and `batch.go`; ADR 0023); triage a Linear issue with no repo, and the GitHub triage candidates of the projects with `triage = true` (`candidates.go`, ADR 0027) |
| `bosun/internal/events/` | bosun's events (ADR 0018): the passes report a project's failure, a `max_in_review` hold, a failed triage dispatch, a project's triage stopped, a ready issue stale-skipped or GitHub's low rate-limit budget into a `Sink`; the `Recorder` upserts each as a record of kind `event` (no `repo` when it belongs to no project) at the tick's end and closes it once clear; a re-raised one takes the next free `-again-<n>` id, found with `record` |
| `bosun/internal/pulse/` | the tick's last step (ADR 0022): each configured account's budget from the `Meter`, with the `[dispatch] max` cap, told to the worklog's `pulse` verb, which rewrites the dashboard's pulse block |
| `bosun/internal/automerge/` | the merge pass (ADR 0016): the policy gates (pure), the "Auto-merged" Part, or with no journal section a summary on each PR's record; its GitHub embeds `internal/ghstack`'s |
| `internal/ghstack/` | stack finding (`Stacks`: open PRs chained by base to the default branch) and `merge-async` on the top PR through `gh api`, with the native-stack check: shared by bosun's merge pass and the worklog's review |
| `internal/glob/` | path globs for bosun's auto-merge policy and the publisher's deny list: `path.Match` per segment, `**` spans directories; no regex |
| `internal/vocab/` | what the worklog and bosun both know about a record: `Record`, its shape as the worklog's verbs print it and bosun decodes it, with `Claimed` and `Reopenable` (who may reopen which finished record, spec §4.3) on it; and names and pure functions: states, kinds, a run's phases and their table (ADR 0028), its stages (ADR 0029), the `left_triage` and `acked` keys, a ref's record id and branch, a checkout's branch (a rework's suffix aside), the PR number of a `pr`, the `WAITING` summary prefixes, the `answer:` to a triage and a refused dispatch's text |
| `internal/command/` | runs an external executable directly, with injected env and dir, for rex, gh (through `internal/tracker`), dispatch's jj and git, and a Linear workspace's `api_key_command`; `Call` adds a standard input and bounds on the output and the wait, for `internal/decision` |
| `internal/decision/` | the decision module (ADR 0030, spec §9.4): `Module.Ask` puts one fixed question to the configured backend, `Gemini` (the Decisions API over `net/http`) or `Claude` (a one-shot of the claude command), and returns an option with its probability or no answer with its cause; `ledger.go` counts the month's dollars and the day's calls against the caps in a state file, before each call is made; holds no decision of its own (`run`'s `decide.go` asks them) |
| `worklog/internal/config/` | config loading: defaults, then `worklog.toml`, then flags (spec §3); a project's `stages` and `StagesFor`, a review stage's cap of `rounds` (ADR 0029); harnesses, `[[model]]` (weakest first, each with its channels) and `[tier_minimum]` (ADR 0024); a sandboxed harness's account needs a `model_minter` and a `github_minter`, of either kind (ADR 0025); the `[sandbox_devshell]` library, its `always` entries, and a project's `sandbox_devshell` key (`DevshellRefs`); `[decisions]`, whose backend tables need every key, with a threshold per decision, unset for one not asked (ADR 0030) |
| `worklog/internal/channel/` | resolves a tier to the channel a send runs on (ADR 0024): `Resolver.Tier` feeds `quota.Resolve` from the config and a `quota.Meter`, and reuses a record's `model`/`harness` while its quota has headroom; `Resolved.Warning` is the line a send adds when none has |
| `worklog/internal/dispatch/` | `task_dispatch`: session mode, and fresh mode in a jj workspace (spec §9.2, ADR 0004); a sandboxed harness gets a local, hardlinked clone instead, or a jj workspace by the project's `sandbox_checkout`, `clone.go` (`IsClone`, `HTTPSURL`, and origin's branches as a bundle file when it is reused; ADR 0025); claims the record (`IN_PROGRESS`, `pane`, `ws`) before the prompt and refuses a claimed one; a sandboxed harness's host `trust_file` is left alone; a sandboxed agent is prepared by the run's environment, told once it has started; the tab-close guards refresh shares; `launch.go` starts every new agent, for a fresh dispatch and the three later stages, which each prepare only what is theirs: `Review`, the publisher's sandboxed reviewer (`review.go`), `Stage`, a later stage's new agent in a run's checkout (`stage.go`), `SendBack`, a refused run dispatched again with what was refused as files (`sendback.go`), and `Rework`, a record's second checkout, always a clone, and its agent, which may only read the first (`rework.go`); `optout.go`, whether a run's issue opts out of the stages (`OptedOut`), and whether its first report may yet be reworked (`MayRework`) |
| `worklog/internal/environment/` | where a run's agent works (ADR 0032): the `Environment` interface (`Allows`, `Preflight`, `Prepare`, whose `Launch` is the line a rex tab types, `Collect`, `Remove`) and the types both sides name; no policy, profile or directory of any one kind; `dispatch`, `run`, `refresh` and `tools` take one, which `main` makes. `environmenttest` is a fake, in memory |
| `worklog/internal/sandbox/` | playpen, the one kind of environment (`environment.go`: `New`, all that `main` calls of it; it writes the files a stage is given), for a run (ADR 0025): the policy generated from the project's trunk (the devshell's closure, cached per `flake.lock` hash; or the union of the config's devshells, by the project's key or its trunk's root markers, `devshells`, cached per locked revision; then the config's `always` entries; a run with no `jj` or `git` of the project's on that `PATH` is refused; a reviewer gets no devshell), `playpen check`, the profile's seeded agent state (claude's, or an antigravity run's own profile with its checkout trusted and no login), the `playpen run` line, and the run's directory refresh removes; a workspace run's write exclusions on the shared store, macOS only (`store.go`); an antigravity run on playpen's session phantom (`agy.go`: its five routes, the generated launch wrapper that writes the phantom into agy's login file, the removal of a login an earlier version kept, and `Lock`, one launch of a profile at a time until its first status) |
| `worklog/internal/engine/` | the mutation engine: one vault lock, hash check, rename, jj commit of one or many files (`MutateFiles`; `Mutate` is its one-note form); the only writer of a note or record (ADR 0006, ADR 0021), and of one JSON file, the dashboard's manifest |
| `internal/tracker/` | the `Tracker` interface behind every issue call (read, list `ready-for-agent`, comment, set label or state), its GitHub implementation over `gh`, and its Linear one over Linear's GraphQL API with `net/http` (ADR 0013); `RepoLister`, an owner's unarchived repos, which GitHub implements; `OwnerReader`, an owner's ready issues in one search, likewise, and `OwnerTriager`, its triage candidates; `ChangeReader`, the refs updated in an owner since a time and issues read in one GraphQL query per repo, for refresh; `ReopenReader`, when an issue was last reopened, GitHub's, Linear's and beadwork's |
| `internal/projects/` | where a project's checkout is, by convention `<projects.root>/<owner>/<repo>`: `~` expansion and the path, shared by the worklog's and bosun's config |
| `internal/private/` | a project's private tracker config (`private = { remote }`), its remote's checks (exists, URL is not origin's), and the runners over bw and git (ADR 0017) |
| `internal/ghcache/` | the ETag cache of `gh api` GET reads (`If-None-Match`, a 304 serves the kept body and costs no rate limit), in a directory `main` injects: bosun's state directory, the worklog's cache directory; `ghcachetest` is a fake gh with ETags |
| `internal/tracker/trackertest/` | a fake tracker, in memory, for the tests of the packages that call one |
| `internal/quota/` | an account's usage and pace (ADR 0020): `agy usage --json`, Claude Code's status line and Claude's usage endpoint (`usage.go`, the token from a `token_command`, never kept) parsed into windows, `Evaluate` (pure), `Budget` (the windows' use against their elapsed time, for the pulse), the cached claude reading (`Record`, `Load`), `Slack` (how far a quota's worst window is behind pace), `Resolve` (the pure pick of a model's channel from the quotas' headroom, ADR 0024), and the `Meter` bosun and the worklog judge accounts with |
| `internal/rex/` | the rex client: one method per call send, dispatch and refresh make, and the types they share (ADR 0012) |
| `worklog/internal/hosttools/` | the host's programs as ready clients: `Tools` holds the rex client, the runners of jj, git and gh, and their environment, built once in `worklog`'s `main` and taken by `tools`, `dispatch`, `send`, `review`, `engine` and `sandbox`, so tests stand in fakes in process |
| `internal/rex/rextest/` | a fake rex for the tests of the packages that drive it, in process or as an executable on disk |
| `worklog/internal/record/` | the record store (ADR 0021): `items/<id>.md`, frontmatter read and written with yaml.v3 Node edits (unknown keys kept), slug ids, `agentrun.go`, the record's run as one value (`AgentRun`), whose methods alone decide what of it a claim, a move, a reopen or an unclaim keeps and set its phase and stage; `prefix.go`, the summaries' starts, and the `left_triage`/`acked` flags of a record that stores none (states, kinds, phases, those keys and ref ids are `internal/vocab`'s), `Store` get/by-ref/list, `Tx` create/update/journal in one engine mutation (spec §4.5); `Tx.Claim` claims a record, a batch with its members (ADR 0023); `reopen.go`, the reopen itself (spec §4.3), which asks `internal/vocab` who may; `waiting.go`, what waits on the developer and the choices of a refused run (`Choices`, `CutChoice`) |
| `worklog/internal/viewmodel/` | the dashboard as data, with nothing of Obsidian's formats (ADR 0031, spec §4.6): `Of`, pure, turns the records, the day and the pulse's inputs into sections, rows and the actions each row offers, over `record`'s predicates; `action.go`, the verbs, which need a text or a confirmation, and `Action.Command`, the one place an action becomes a `worklog` command line (Obsidian's links take their part of it, `Verb.Item`); `rules.go` (`Rank`, `Deep`, `Waiting`, `Queued`, `AboveMinimum`); `pulse.go` (`Count`, `Verdict`); `attention` reads it |
| `worklog/internal/viewmodel/viewtest/` | the table of records that covers what the dashboard tells apart, with the sections and actions of each, as data for the tests of whatever shows it |
| `worklog/internal/dashboard/` | `Work items.base`, `Dashboard.md`, the CSS snippet and `Projects.md` (a checkbox property per project, `false` is inactive; regenerating only adds), generated from the record keys and the note states (ADR 0021, spec §4.6), the formulas a second copy of the rules of `worklog/internal/viewmodel`, whose names they are written with, and the pulse block of the page (`pulse.go`: `Render`, `WithPulse`; ADR 0022); `upkeep.go` (`Upkeep`) brings the files up to what this binary generates part by part, keeping the developer's edits, told by the digests in the vault's manifest and, for older vaults, in `legacy.json`, which is closed; `worklog dashboard`, the `dashboard` tool and each `refresh` write them through the engine |
| `worklog/internal/dashboard/basestest/` | an evaluator of the part of Obsidian's Bases language the generated base uses (a tokenizer and a parser, anything unknown refused), for the test that checks its views and formulas against `viewtest`'s table |
| `worklog/internal/dash/` | `worklog dash`, the view model in a terminal, live and read-only (ADR 0031, spec §4.6): `page.go` (the sections as lines) and `detail.go` (a record), pure; `program.go`, the Bubble Tea program; `dash.go`, `Print` for no terminal, `Run`, and the stamp of the files that tells when to read again. The one package that imports the terminal library; what it shows is read by `tools`' `DashboardView` (`dashview.go`) |
| `worklog/internal/note/` | the note parser: every unit of spec §4.1 by source range (ADR 0002) |
| `worklog/internal/refresh/` | `refresh`: reconcile the records (ADR 0021) from GitHub, Linear, beadwork and rex, and keep the triage records, reading only the GitHub issues that changed (`watch.go`, spec §7.2); track since when a sandboxed, unattended pane has reported `blocked` (`panes.go`, `blocked-panes.json`) against `[refresh] blocked_after`; close finished `fresh` dispatch tabs and have `run` remove their checkouts (ADR 0003, ADR 0011), the tabs of reviewers and responders once their files are read (`read.go`), and the tabs of finished triages and replaced triage agents (ADR 0027), reporting `DONE`/`DROPPED` records whose tabs stay open for a working or blocked agent past `[refresh] kept_tab_after` (`kept.go`, `kept-tabs.json`); have `run` settle each record's run and report what it wrote (`run.go`) |
| `worklog/internal/run/` | a sandboxed run from report to PR (ADR 0025): the one way in (`Deps.Settle`, `settle.go`, for `refresh`, `worklog publish` and `worklog reports`; only `refresh` also calls `RetryFollowups` first, and `RemoveCheckout` and `SweepBookmarks` after), which takes a record and leaves it written, under the run lock and with the one check that it is still the record judged (ADR 0028, spec §7); what a run proves of its record and the one place that turns it into fields (`outcome.go`); which records have a run to look at, reading the worker's report (`report.go`) and, with a review stage, the reviewer's recommendations (`recommendations.go`) from disk for `publish` to parse, trunk's design documents for the reviewer (`docs.go`), the run's `stage` (ADR 0029), the follow-ups and their retry (`followup.go`), a worker that stopped (`worker.go`), publishing its reported changes (`publish.go`: fetch, gates from the run's fork point with trunk, a first publish rebased onto trunk's head unless it conflicts, format, sign, push, PRs), a git project's through a jj repository of the publisher's own over its store (`publisher.go`), and dispatching one reviewer per report (`review.go`), the rework, a second implementer in a checkout of its own before any review, and the way back to the first implementation (`rework.go`), and the responder that answers it (`respond.go`), each when `publish.Next` says so, and the decisions put to the decision module, "worth reworking" and "nothing new", each asked once and kept on the record (`decide.go`, ADR 0030); and removing a finished run's checkout, a clone after fetching its commits into the project and abandoning those only the run keeps, with the sweep of stale fetch-back bookmarks (`checkout.go`, `clone.go`) |
| `worklog/internal/signing/` | tells a signing agent that refused or could not be reached from any other signing failure, by jj's and ssh-keygen's wording, kept here alone; the one retry of a lost connection (spec §9.2) |
| `worklog/internal/publish/` | the publisher's pure half (spec §9.2): the gates (`Check`: bookmarks, branch, deny, size, and review for a run with a review stage) over facts `run` reads, judged from the run's fork point with trunk, the one rule of what a run does next (`next.go`: `Next`, rework, review, wait, respond, refuse or publish, ADR 0029; `Run.WillRework`, which dispatch asks too), the worker report and reviewer recommendations parsers and prompt formats (`report.go`, `recommendations.go`: `ParseReport`, `ReportFormat`, `ParseRecommendations`, `RecommendationsFormat`, `PlainText`), the rounds of review and response (`rounds.go`: `ResponseDue`, `FinalReview`, `ApplyResponses`, `WithRecommendations`), a run's decisions and their line in the PR body (`decision.go`), the PR title and body made from the worker's report with goldmark (mentions and other issues' closing keywords neutralised, raw HTML escaped; `Refs`, the issues a run may close), and a commit's message (`Message`, plain text: closing keywords for other issues, mentions of logins not allowed and co-authors not configured removed, the rest kept verbatim; `Keep`, what it may hold) |
| `worklog/internal/runlog/` | what a run keeps on its record beside its phase, as types and names alone: review items, rework, decisions, and `Progress`, what of it says what the run does next; held by `record` and judged by `publish`, neither of which knows the other |
| `worklog/internal/review/` | `worklog review <id>` (spec §9.1): tuicr on an `IN_REVIEW` record's PR in the tab's terminal, then its comments to the worker (its pane, else a `fresh` dispatch) and the record back to `IN_PROGRESS`, or `merge <pr>? [y/N]` and a merge on `y` |
| `worklog/internal/send/` | the one send path for ▶, `prompt_send` and `task_dispatch` session: pick or spawn an agent of the tier's channel (harness and model; a triage gets an agent of its own, whose tab refresh closes, ADR 0027), open the project's workspace on demand (`workspace_open` does that alone), close the pane of a start that is given up on, record the pane, with the claim of a dispatch, on the record (spec §9.1, §9.2); the agent naming dispatch shares |
| `worklog/internal/server/` | the MCP server (`worklog serve`): the prompts, cut from the embedded skill |
| `worklog/internal/trust/` | the folders agy trusts: adds a fresh checkout to, and removes it from, `trustedWorkspaces` of a harness's `trust_file`, or of a sandboxed agy profile's settings file (spec §3, §9.2) |
| `worklog/internal/tools/` | every MCP tool and `note` verb, one `Def` each (spec §6); `claim.go` takes a record's lock for work started by hand (spec §9.3); `click.go`, what `worklog send` does with a ▶ or a choice (`Click`, spec §9.1), which a test checks against what the view model's rows offer |
| `skills/worklog/` | the worklog skill: one source for the installed skill and the `workflow_rules` prompt (ADR 0005) |
| `skills/worktree-build-cache/` | the worktree-build-cache skill: do fresh workspaces reuse the shared caches; skill-only (ADR 0010) |
| `skills/mass-implement/` | the mass-implement skill: implement a DAG of tickets, then ship a clean PR stack; skill-only (ADR 0010) |
| `skills/embed.go` | embeds the worklog skill into the binary |
| `skills/tiers.go` | cuts the tier list from the embedded skill's tier table, for config and `item_upsert` (ADR 0011) |
| `docs/embed.go` | embeds docs/rituals.md for the config test; no binary imports it |
| `.claude-plugin/plugin.json` | the skill bundle's manifest |
| `nix/` | package, skill bundle, home-manager module, checks |

## Development

- `direnv allow` or `nix develop`: the toolchain comes from toolbox (`go-toolchain`, `just`,
  `nix-toolchain`, `vcs-toolchain`). Add tools there, not ad hoc.
- `just check` runs fmt-check, lint and tests; `just flake-check` runs `nix flake check`.
  CI runs both.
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
