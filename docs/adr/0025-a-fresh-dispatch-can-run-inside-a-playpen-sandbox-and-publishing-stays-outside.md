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
  - the project's devshell closure as the toolchain, cached by `flake.lock` hash; a project with
    no flake, or whose `sandbox_devshell` key names some, gets devshells from the developer's
    `[sandbox_devshell]` library instead, picked by its trunk's root files and cached by locked
    revision: the source is still the config and the trunk, never a run's branch
    ([#455](https://github.com/firefly-engineering/quartermaster/issues/455)). The library's
    `always` entries join every worker's run, behind the others, and one left with no VCS tool of
    the project's is refused ([#472](https://github.com/firefly-engineering/quartermaster/issues/472)).
    A reviewer's run gets no devshell and no identity config (amended 2026-12-26,
    [#671](https://github.com/firefly-engineering/quartermaster/issues/671): see
    [ADR 0029](0029-a-run-goes-through-stages-and-every-loop-is-counted-in-code.md));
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
- **A clone per run by default; a jj workspace by opt-in** (amended 2026-12-21,
  [#422](https://github.com/firefly-engineering/quartermaster/issues/422)). A project's
  `sandbox_checkout` chooses:
  - `clone`, the default: a clone made from the main checkout's own store, its objects
    hardlinked and no network touched, with its origin set to the project's HTTPS URL. The
    main repository's store stays out of reach. `refresh` fetches a clone's commits into the
    main checkout before it removes the clone.
  - `workspace`: a jj workspace of the main checkout, as an unsandboxed dispatch makes. The
    policy grants the workspace and the main checkout's store (`.jj/repo`, and `.git` when
    colocated), never its working copy, with write excluded on what git and jj run programs
    from. `refresh` forgets it with no fetch. jj only, and macOS only
    ([#424](https://github.com/firefly-engineering/quartermaster/issues/424)).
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
- **A jj workspace of the main checkout.** First rejected, then kept as an opt-in for a
  repository the developer trusts (#422): a workspace needs the main repository's store, so the
  sandboxed worker can move or delete any bookmark, abandon any commit, rewrite the operation
  log every session shares, rewrite the commits of the other workspaces, and read every
  unpushed branch of that repository. The mode is for a repository whose agents are trusted
  with its history. That store's config and hooks, which git and jj run commands from on the
  developer's next command outside the boundary, are kept read-only (see the amendment on the
  shared store).
- **A network clone per run.** Superseded by the local clone (#422): on this repo a network
  clone took 1.9s and `git clone --local` 0.1s. A local clone holds every object of the main
  store, unpushed ones too, where a network clone held only what was pushed; and its objects are
  hardlinked, so a worker that rewrote one in place would corrupt it in the main store too (a
  git object is named by its hash, so the damage is detected, not hidden). Since a fresh
  dispatch needs the main checkout, there is no network clone left to fall back on.
- **Worklog tools inside, through MCP.** Rejected: the vault and rex are exactly what the
  boundary keeps out. A file read as hostile input is the narrowest channel back.
- **No GitHub access inside.** Rejected after the spike: the worker needs its ticket and its
  PR's checks, and anonymous reads are rate-limited. A read-only token cannot publish.
- **Sandboxing every dispatch by default.** Rejected: built-in defaults stay neutral, and a
  project with no flake has no closure to grant.

## Consequences

- A sandboxed run has stated limits: no nix inside (`nix fmt`, `nix flake check` and
  `flake.lock` bumps are checked by CI, and formatting by the publisher), `$TMPDIR` in place of `/tmp`,
  no plugins or MCP servers, open network egress (playpen confines credentials, not the
  network), and a cold claude state on a project's first run.
- The publisher never builds or tests the fetched commits: that is CI's. Running the worker's
  code outside the boundary, with the developer's credentials at hand, would undo the boundary.
  It may format them, with the formatter of the project's trunk (amended 2026-12-21,
  [#403](https://github.com/firefly-engineering/quartermaster/issues/403)).
- A harness gains `sandbox`. Config refuses it on any kind but `claude`.
- The developer's `CLAUDE.md` and skills are copied into the project's claude state: on the
  host they are symlinks into store paths outside the closure. The developer's `settings.json`
  is not: its hooks, plugins and MCP servers point outside the boundary.
- The launch names the model: under a setup-token, claude's default is not the developer's.
- `internal/rex` takes a pane's kind from the status record when the foreground is the
  supervisor.
- `refresh` gains the report reader, the fetch before a clone's removal, and the cleanup of a
  run's policy file.
- A project gains `sandbox_checkout`. Config refuses an unknown value, and `workspace` on a git
  checkout.
- The publisher publishes a git project's run through a jj repository of its own over the
  checkout's git store, never a `.jj` in the developer's checkout
  ([#426](https://github.com/firefly-engineering/quartermaster/issues/426)). It lives at
  `$XDG_STATE_HOME/quartermaster/worklog/publisher/<owner>/<repo>` (else under
  `~/.local/state`), is kept between publishes, and may be deleted: the next publish makes it
  again. The `refs/jj/keep/*` refs it writes into the checkout's store outlive it.
- The worklog, implement and mass-implement skills gain a sandboxed worker's instructions:
  commit, write the report, do not push, do not record.
- Two Keychain items per account are the developer's to create: the setup-token grant and
  the read-only GitHub token.

## Amendment: the publisher (2026-12-21)

Settled with the developer for [#403](https://github.com/firefly-engineering/quartermaster/issues/403):

- **A deterministic publisher holds the credentials.** No model runs in it, and no agent that
  reads the worker's diff can push. `refresh` publishes; `worklog publish <id>` does it for one
  record.
- **Deterministic gates, always**: the reported bookmarks are sound (they exist, none is trunk,
  they form one line of new commits from trunk), no reported branch is taken on the remote but
  by this run, no changed path matches the deny list, and size limits. `.github/workflows/**` is
  a built-in floor of the deny list that config extends and cannot remove.
- **A run is judged from its fork point and rebased** (amended 2026-12-22,
  [#453](https://github.com/firefly-engineering/quartermaster/issues/453)): the gates take the
  newest commit shared by trunk and the run's bottom change as its base, so a run whose trunk
  moved is not refused, and its whole line then moves onto trunk's head, after the gates and the
  verdict and before formatting, on its first publish only. A conflict is no refusal: the run is
  published on its old base, and its PR conflicts with its base (amended 2026-12-27: it goes back to its worker first,
  [ADR 0029](0029-a-run-goes-through-stages-and-every-loop-is-counted-in-code.md)). The publisher never resolves one. A refused run moves
  to `WAITING` and keeps its checkout; the developer may force it past the deny list and the
  size limits, never past the first two.
- **A reviewer agent's verdict is a per-project option**, off by default
  ([#423](https://github.com/firefly-engineering/quartermaster/issues/423)): `publish.review`.
  With it on, the publisher's last gate, *verdict*, needs the reviewer's approval of exactly the
  reported commits. The reviewer is itself a sandboxed `fresh` run of tier `security-review`
  (`quality-review` by default, and with no devshell, as amended 2026-12-26 for
  [#671](https://github.com/firefly-engineering/quartermaster/issues/671): see
  [ADR 0029](0029-a-run-goes-through-stages-and-every-loop-is-counted-in-code.md)),
  one per report: the run's checkout read-only, a directory of its own for the diff and its
  verdict, no GitHub route, and a playpen profile of its own, so nothing a worker left in its
  agent state or home loads into it. It decides; it holds no write credential and fixes
  nothing. Its verdict file is hostile input like the report, and `--force` passes a refusal
  or a missing verdict.
- **The PR text is the worker's, neutralised**: no mention notifies, no closing keyword closes
  another issue, raw HTML shows as text, and a first line names the author as a sandboxed agent.
- **Signing** uses the developer's jj config; a signing failure is a refusal, never an unsigned
  push.
- **The commits are the worker's, filtered** (amended 2026-12-21,
  [#427](https://github.com/firefly-engineering/quartermaster/issues/427)): a merge commit keeps
  them, so a `Fixes #N` in one would close issue N and an `@name` would notify. A commit message
  is plain text, where nothing can be quoted away, so it is filtered, not neutralised: before
  signing, what is legitimate stays verbatim and the rest is removed, never reflowed. A closing
  keyword and its issue stay only for the record's own ref or a batch member's; an `@name` stays
  only for a login of `[publish] mentions`, the developer's own (`me`) by default. Its author becomes
  the developer's jj identity, the date kept, and a `Co-authored-by:` line is dropped unless
  `[publish] coauthors` lists its address. No new gate, and no reliance on squash merges.

## Amendment: antigravity (2026-12-21)

Settled with the developer for [#412](https://github.com/firefly-engineering/quartermaster/issues/412),
after one real confined run of agy 1.6.0
([findings](https://github.com/firefly-engineering/quartermaster/issues/412#issuecomment-7926860484)).
It replaces "only kind `claude` may opt in":

- **Kind `antigravity` may opt in too.** playpen has an agy kind
  ([playpen ADR 0031](https://github.com/firefly-engineering/playpen/blob/main/docs/adr/0031-a-kind-with-no-private-redirect-moves-home.md)).
  agy has no private state directory, so that kind moves `HOME` itself, to the agent state
  directory. The policy of an agy run sets no `HOME`, and so a project has one profile per kind:
  claude's keeps `HOME` on the project's area, agy's does not share it.
- **A real credential enters the boundary, for agy only** (ended 2026-12-22, below). A sandboxed agy is better than an
  unsandboxed one, even if its credential can leak. agy always renews its login by sending its
  refresh token in a request body, and playpen's broker swaps a header, so no phantom can stand
  in for it. The login is two files under the moved `HOME`. Claude's credential stays a phantom,
  and still no write credential for the forge enters any boundary. If playpen learns to answer
  the token endpoint, agy moves to a phantom and this point goes.
- **One login, copied** (ended 2026-12-22, below). The developer signs in once per agy account, inside a boundary.
  quartermaster keeps those files outside every run and copies them into the project's agy
  profile when it seeds it. A login per project was the alternative: more sign-ins, for a leak
  that could be revoked alone.
- **Seeded state for agy** is the login (no longer, below), the onboarding record marked complete, the run's
  checkout among the trusted folders, and the developer's `GEMINI.md` and skills copied with
  symlinks dereferenced. The folder trust quartermaster writes for an unsandboxed agy goes to
  the file under the moved `HOME`.
- **Not yet buildable.** agy runs each command in a PTY, and playpen's boundary denies
  allocating one. The build waits for that grant
  ([playpen#187](https://github.com/firefly-engineering/playpen/issues/187)).

### The session phantom (2026-12-22)

Decided with the developer for
[#459](https://github.com/firefly-engineering/quartermaster/issues/459). The real-credential
exception ends: a sandboxed agy runs on playpen's session phantom, and no real Google login
enters a boundary.

- **Why.** The login quartermaster kept carries Google's `cloud-platform` scope
  ([#452](https://github.com/firefly-engineering/quartermaster/issues/452#issuecomment-7957569894)),
  far more than agy needs, readable by the whole confined tree. And the premise was wrong: agy
  does not refresh at every start, only on expiry, on a `401` and in `agy login --status`, and
  playpen's broker now answers the refresh grant that presents the phantom
  ([playpen ADR 0034](https://github.com/firefly-engineering/playpen/blob/main/docs/adr/0034-the-broker-answers-a-refresh-grant-that-presents-the-phantom.md)).
- **Minters.** An antigravity account names a `model_minter` as a claude one does; the
  developer's argv, as playpen's `playpen-minter-agy`, reads the host's own agy login outside
  the boundary. The policy carries the five routes of playpen's recipe, each delivering the
  phantom in `AGY_TOKEN`, the token endpoint's answered by the broker.
- **A generated wrapper.** At each dispatch quartermaster writes the recipe's launch wrapper
  into the run's own directory, outside every writable root, granted read-only; its last line
  execs the harness's program by its resolved path. playpen launches it in agy's place, and it
  writes the phantom into agy's login file under the moved `HOME`.
- **One launch of a profile at a time.** Two launches of one profile race on that file. A lock
  per profile is held from before the policy is generated until the agent reports its first
  status; after that agy has read the file and there is no race.
- **The kept login goes outright**, not kept as a fallback: `worklog sandbox login`, the copy at
  seeding and the "no login, no dispatch" refusal. A login left in `qm-login-<account>` is
  removed at the account's next agy dispatch.

## Amendment: the shared store (2026-12-24)

Decided with the developer for
[#424](https://github.com/firefly-engineering/quartermaster/issues/424): in `workspace` mode the
files of the main store that git and jj run programs from are read-only to the worker, by
playpen's write exclusions (its spec §8.4), and where the sandbox cannot say that, the mode is
refused.

- **Excluded** (`worklog/internal/sandbox/store.go` lists each with its source): in the git
  directory, `config`, `config.worktree`, `hooks` and `commondir`, the last two files of each
  linked worktree, and the same of each submodule; in `.jj/repo`, `config.toml` and
  `store/git_target`. The dispatch first creates what is missing, outside the sandbox, so
  `commondir` appears in the git directory, holding `.`. It stays after the run, and git then
  ignores that directory's `core.bare` and `core.worktree`: a repository that is not colocated
  no longer reads as bare to git run on `store/git`, and `git --git-dir` on a submodule's takes
  the current directory as its working tree. jj, and git inside a working tree, are unaffected.
- **`.jj/repo/config.toml` still counts.** jj 0.46 keeps the repository config under the
  developer's `~/.config/jj`, but moves a `.jj/repo/config.toml` there, and applies it, when
  `.jj/repo/config-id` is gone. A worker can delete `config-id`, which its own jj must be able
  to write.
- **macOS only.** Landlock cannot subtract a path from a grant
  ([playpen#127](https://github.com/firefly-engineering/playpen/issues/127)), so on Linux a
  `workspace` dispatch is refused before a checkout is made. `config check` accepts the value,
  as one config may serve several machines.
- **Limits.** An exclusion denies writes to a path, not a rename of the directories above it.
  Whether Seatbelt lets a worker move aside a directory between the granted root and an
  excluded file, and put its own in place, is not checked: it would reach `store/git_target`, a
  worktree's or submodule's files, and the whole git directory of a repository that is not
  colocated. A linked worktree or submodule added during a run is not covered, nor is a file
  of the store that the developer's own config points git to (`core.hooksPath`,
  `include.path`), nor the `exec` lines of a paused rebase's todo, which git runs on
  `rebase --continue` and which the worker can write. And the run's
  own workspace stays writable, its `.jj` and `.git` with it: a config planted there applies to
  a jj or git run in it outside the boundary, `refresh`'s own before it forgets the workspace
  included.

## Amendment: a closed run's commits are abandoned (2026-12-24)

[#524](https://github.com/firefly-engineering/quartermaster/issues/524): the fetch before a
clone's removal left every commit it brought visible, so each published run left its unsigned
originals, divergent with what was merged, and a dropped one left its commits.

- **Removing a clone abandons what only its run keeps** (spec §9.2), in the project's repository,
  or in the publisher's for a git project: after the fetch, the commits of `qm/<name>/…` that are
  no ancestor of trunk, another bookmark (`origin`'s included), a tag or a working copy, and have
  no descendant outside them. A record still open, `IN_REVIEW` too, keeps its checkout and so its
  commits.
- **Each fetch of a run first abandons what the last one left**: the publisher's unpushed
  rewrites, and the versions the worker replaced.
- **The fetch stays**, so the work of a closed run can still be had by commit id.
- **A `workspace` run is not covered**: its commits are made in the project's store under the
  worker's own bookmarks, which are never deleted.

## Amendment: follow-ups (2026-12-24)

A worker's report may suggest up to three follow-up issues, which `refresh` files from outside the
boundary ([#527](https://github.com/firefly-engineering/quartermaster/issues/527), spec §9.2): the
worker still has no write access. Their text is hostile, under the PR body's rules, and a filed
one carries a marker label that bosun's triage reads as not the developer's, though the
developer's login filed it, so only the developer's answer makes it `ready-for-agent`.

## Amendment: the sandboxed program (2026-12-24)

A harness may name the program of its sandboxed launches apart, `sandbox_command`
([#532](https://github.com/firefly-engineering/quartermaster/issues/532), spec §3). playpen
grants a sandboxed run its program and not what a wrapper execs, so a developer had to set
`command` to the bare binary, which also stripped every unsandboxed agent of the plugins their
wrapper loads, the worklog's MCP tools among them. `command` is what runs unsandboxed; absent
`sandbox_command`, it runs in both.
(Narrowed since by an [amendment of ADR
0033](0033-a-run-goes-to-a-machine-matched-by-capabilities.md#amendment-a-harnesss-sandboxed-program-and-toolchain-are-each-machines-2026-12-31),
for [#815](https://github.com/firefly-engineering/quartermaster/issues/815): it holds on this machine alone.)

## Amendment: the project's identity (2026-12-30)

A project or its owner may name a GitHub identity its work is done under
([#783](https://github.com/firefly-engineering/quartermaster/issues/783), spec §3). Where this ADR has the
publisher sign with the developer's jj config, make the developer the author, and push and open PRs with their
login, a project with an identity has that identity's key, name, email and login, and the run's read-only GitHub token is
minted under it. The signing backend is still that of the developer's jj config. The boundary does
not change: the login and the key stay outside the sandbox. A project with none is as decided above.
