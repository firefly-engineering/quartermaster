# bosun

bosun is the suite's second tool ([ADR 0009](adr/0009-quartermaster-is-the-suite.md)): it
feeds agents and merges on a timer, one pass at a time
([ADR 0015](adr/0015-bosun-dispatches-and-merges-on-a-timer.md)). It is off unless installed and
enabled. This page specifies what exists; the pass itself arrives with the epic's later
tickets ([#185](https://github.com/firefly-engineering/quartermaster/issues/185)).

It lives apart from `docs/spec.md`, which specifies the worklog.

## Commands

| Command | Does |
|---|---|
| `bosun version` | prints the version |
| `bosun tick [--config <file>]` | runs one pass |

`tick` loads the config, takes the pass lock, then runs the merge pass (below). The rest of the pass arrives with later tickets.

## The pass lock

`tick` takes an exclusive, non-blocking `flock` on `pass.lock` in bosun's state directory,
`~/.local/share/quartermaster/bosun/` (created if missing). A `tick` that finds the lock held
prints `bosun: another pass is running; nothing to do` and exits 0, since the timer fires
again. The lock is the open descriptor's, so the OS frees it when its holder dies. The
worklog's lock (spec §7) waits up to a timeout; bosun's never waits, so the two share no code.

## Configuration

`$XDG_CONFIG_HOME/quartermaster/bosun.toml` (`~/.config/...` when unset); `--config <file>`
replaces it and must exist. A missing default file is not an error. Built-in defaults are
neutral. An unknown key is a load error, as in the worklog's config (spec §3). Keys are listed in
each section below.

`main` resolves the config path and the state directory; no package reads the environment or
the cwd.

### Projects

`[projects."<owner>/<repo>"]` declares a project bosun works on. Its `linear` entry says which
Linear issues belong to it:

```toml
[projects."acme/web"]
linear = { team = "acme/ENG", project = "Checkout" }   # project is optional
```

`team` is `<workspace>/<TEAM>` (the ref forms of ADR 0013, such as `acme/ENG`); `project` is a
Linear project's name, non-empty when set, and narrows the team to that project. Load fails
on a key that is not `owner/repo`, a malformed `team`, an empty `project`, or an unknown key.
Only bosun picks Linear issues, so this mapping lives here, not in the worklog's config.

### Filter

A filter narrows the `ready-for-agent` issues bosun picks as new work, on shared repos and
Linear teams especially. The top-level `[filter]` is every project's; a project's own `filter`
replaces it whole (its fields never merge with the top-level's, so `filter = {}` lifts it for
that project). There is no default: with neither, every ready issue is a candidate.

```toml
[filter]
assignee = ["me"]               # pick only issues assigned to the key's own user

[projects."acme/shared"]
filter = { assignee = ["me", "ann"] }   # here, mine or ann's

[projects."acme/api"]
# GitHub: a query in GitHub's issue search syntax
filter = { github = "label:backend -label:blocked milestone:Q1" }

[projects."acme/web"]
# Linear: any IssueFilter, as a TOML table
filter = { assignee = ["me"], linear = { priority = { lte = 2 }, project = { name = { eq = "Q4" } } } }
```

`assignee` lists tracker logins; an issue passes when it is assigned to any of them. `me` is
the key's own user: GitHub's `@me`, Linear's viewer. Another login is a GitHub login, or a Linear
user's display name (the nickname a mention uses, unique within the workspace). An empty or
absent `assignee` is no assignee filter. An empty login, a blank `github` query, a `linear` that is not a table, or an unknown filter key
fails the load.

A top-level login applies to GitHub and Linear projects alike, but a GitHub login and a Linear
display name rarely match, so an explicit login there can match nobody on one side. Keep the
top-level filter to `me`, and put explicit logins in a project's own `filter`.

`assignee` is the one field both trackers share. Each tracker also takes a native filter, which
the other ignores:

- `github` is a string in [GitHub's issue search syntax](https://docs.github.com/en/search-github/searching-on-github/searching-issues-and-pull-requests),
  passed to `gh issue list --search`.
- `linear` is a table holding any Linear
  [`IssueFilter`](https://github.com/linear/linear/blob/master/packages/sdk/src/schema.graphql),
  sent as the JSON it decodes to.

A native filter only narrows. Bosun's own conditions (the `ready-for-agent` label, an open
issue, the Linear team, and `assignee`) always apply: GitHub's query is wrapped as
`(<query>) is:open`, so even an `is:closed` or an `OR` cannot widen it (`gh` would otherwise
drop its own open state when the query names a closed one), and Linear's filter is a sibling in
`and: [<bosun's conditions>, <yours>]`. The two trackers' filters are not portable: a `github`
query means nothing to Linear, nor a `linear` table to GitHub, so a top-level native filter
suits only a setup whose projects all use that tracker. Put it in the projects' own `filter`.

A mistake fails differently on each side. A GitHub query typo, such as a misspelled label,
matches nothing rather than failing, so a project that suddenly has no new work may have a bad
query: try it with `gh issue list --search`. Linear rejects an unknown field when bosun queries
it, so an error appears at the pass and not when the config loads. The load checks only that
`github` is not blank and `linear` is a table; an unknown key under `[filter]` fails it.

Each tracker filters server-side (`tracker.Tracker.Ready` takes the filter): GitHub runs
`gh issue list --assignee` once per login, since it takes one, and merges the lists; Linear
adds `assignee: { or: [{ isMe: { eq: true } }, { displayName: { in: [...] } }] }` to its issue
filter. `github` is added to each `gh` run as `--search`, and `linear` ANDed in. The filter applies to picking new work only: unblocking and auto-merging what bosun
already dispatched ignore it.

### Which repo a Linear issue belongs to

Several projects may map the same team. The candidates for an issue are the projects whose
`linear.team` is the issue's workspace and team, and whose `linear.project`, when set, is the
issue's Linear project. `tracker.Issue` carries no Linear project, so the caller supplies it
(empty when unknown, which resolves by team alone). The repo is the first of:

1. **The note section** holding the issue, when it is already a work item.
2. **A `repo:<repo>` label** on the issue naming a candidate by repo name, or
   `repo:<owner>/<repo>` when two candidates share a repo name. A label naming a non-candidate,
   an ambiguous bare name, or two different candidates is ignored.
3. **The only candidate**, when there is exactly one.

Otherwise the issue is unresolved, with its candidates. `bosun/internal/resolve` does this
as a pure function; the agent triage and the human question that follow
([#196](https://github.com/firefly-engineering/quartermaster/issues/196)) belong to the
dispatch pass.

## Packaging

The flake exports `packages.<system>.bosun` and the overlay attribute `bosun`; `worklog`
stays the default package. Both come from `nix/package.nix`, which builds the one named by
`pname` from a shared `vendorHash`.

`homeManagerModules.default` also provides `programs.quartermaster.bosun`:

```nix
programs.quartermaster.bosun = {
  enable = true;
  package = …;       # default: this flake's
  interval = 300;    # seconds between passes; required, no default
  settings = { };    # → quartermaster/bosun.toml
};
```

`interval` is whole seconds: launchd's `StartInterval` takes nothing else, and one number
gives both platforms the same schedule. It has no default (built-in defaults stay neutral), so
`enable = true` without it fails evaluation with an assertion. The module installs, on darwin,
a launchd agent running `bosun tick` every `interval` seconds, logging to
`~/.local/share/quartermaster/bosun/tick.log`; on Linux, a systemd user service (`Type=oneshot`)
and a timer (`OnBootSec` and `OnUnitActiveSec` of `interval`).

## Auto-merge

[ADR 0016](adr/0016-auto-merge-is-a-per-project-policy.md) is the decision; this is what exists.
`tick` runs the merge pass first, for every project with an `auto_merge` table. A project
without one is never touched, and neither `gh` nor the worklog is looked up when no project has
one. An error on one project is reported on stderr, the others still run, and `tick` exits 1.

```toml
[worklog]                    # optional: how bosun reaches the worklog
command = "worklog"          # an absolute path, or a name looked up on PATH; "worklog" when unset
config = "/abs/worklog.toml" # its --config; the worklog's own default when unset

[projects."owner/repo".auto_merge]
deny = [".github/workflows/**", "**/*.pem"]  # no changed path may match one
allow = ["docs/**", "**/*.go"]               # optional: when set, every changed path must match one
max_files = 10                               # per PR, required, 1 or more
max_lines = 400                              # lines added plus deleted, per PR, required, 1 or more
```

There are no developer-specific defaults: the policy, and `[worklog]` if `worklog` is not on
`PATH`, are the developer's. `gh` is looked up on `PATH`; both run with `tick`'s environment, so
`gh` finds its own credentials. A malformed glob, a missing or non-positive cap, a project key
that is not `owner/repo` or a relative `worklog.config` fails the load.

Globs are matched against the repo-relative, slash-separated path, by whole segment: each
segment is a `path.Match` pattern, and a segment that is exactly `**` stands for any number of
directories (`.github/workflows/**`, `**/*.pem`). A pattern with no `/` matches a top-level name
only, and there is no regex. A rename is checked at both its old and new path.

### Stacks

The pass lists the project's open PRs (`gh api repos/{o}/{r}/pulls`) and the default branch, and
chains them by base and head: a PR on the default branch starts a stack, and the PR whose base
is its head is the next one up. A PR on the default branch with nothing on it is a stack of one.
A chain that forks (two PRs on one base) is no stack: it is reported and left alone, as is a PR
whose base chain never reaches the default branch.

A chain of more than one PR also has to be a GitHub native stack: `merge-async` on the top PR of
a plain chain would merge it into its parent branch, not the default branch. The `native-stack`
gate passes only when `GET repos/{o}/{r}/stacks` lists exactly those PRs, bottom to top, as one
open stack. A single PR whose base is the default branch needs no stack.

### Gates

Every PR of a stack must pass every gate, and one failing PR holds the whole stack, for a human.

| Gate | Passes when |
|---|---|
| `dispatched` | the head is in the repo, and its branch names a checkout a `fresh` dispatch marker (`ws=`) in the project's section of today's note records: `issue-<N>`, a Linear identifier or a batch's item id (spec §9.2). The note is read with `worklog note read`; with no note for today, or no section for the project, nothing is merged |
| `native-stack` | a stack of several PRs is exactly one open GitHub native stack (above); a lone PR passes |
| `checks` | every check run on the head has completed as success, neutral or skipped, and every commit status is success; at least one check is reported. All checks count, not only the branch-protection's required ones |
| `mergeable` | not a draft, and GitHub reports it mergeable (no conflicts); a mergeability GitHub has not computed yet holds the stack until the next pass |
| `deny` | no changed path matches `deny`; a file list GitHub truncated holds the stack |
| `allow` | with `allow` set, every changed path matches one |
| `size` | at most `max_files` files and `max_lines` lines |
| `no-automerge` | neither the PR nor its issue has the label `no-automerge` |
| `ready-for-human` | its issue does not have the label `ready-for-human` |

A PR's issue is the one its branch `issue-<N>` names. A branch of another shape (a Linear
identifier, which bosun cannot read yet, or a batch's item id) has no issue bosun can read, so
`no-automerge` and `ready-for-human` fail with "its issue could not be checked": they fail
closed, never pass blind. The PR's own `no-automerge` label is still read. A stack with a PR failing `dispatched` is judged on that gate
alone, so a stack bosun did not start costs no further call.

### Merging and the note

A stack that passes is merged with `PUT repos/{o}/{r}/pulls/{top}/merge-async` on its top PR,
which answers `{"status":"pending","details":{"uuid":…}}`; then `GET .../merge-async/{uuid}` is
polled (every 5 seconds, 60 times at most) until its status is `merged` (it reads `pending`
before). Both shapes are as GitHub answered. The failure statuses are not observed: `failed`,
`error`, `cancelled` or `conflict`, or no end after the polls, is an error and writes nothing. At most one stack is merged per project and pass: a merge changes what the
others sit on, so they wait for the next pass.

Each merge is then written as a Part with `worklog note part`, numbered after the project's
highest, `Land`, titled `Auto-merged`, icon ✅. Its body names the top PR, then one line per PR,
top first: a link to it, the gates it passed, and its merge commit (`merge_commit_sha`) to
revert. If the merge succeeded but the Part could not be written, the error says so.
