# bosun

bosun is the suite's second tool ([ADR 0009](adr/0009-quartermaster-is-the-suite.md)): it
feeds agents and merges on a timer, one pass at a time
([ADR 0015](adr/0015-bosun-dispatches-and-merges-on-a-timer.md)). It is off unless installed and
enabled. This page specifies what exists; the rest of the pass arrives with the epic's later
tickets ([#185](https://github.com/firefly-engineering/quartermaster/issues/185)).

It lives apart from `docs/spec.md`, which specifies the worklog.

## Commands

| Command | Does |
|---|---|
| `bosun version` | prints the version |
| `bosun tick [--config <file>]` | runs one pass; with a [`[pace]`](#pace) table, only when one is due |
| `bosun config check [--config <file>]` | loads the config and exits 0 when valid, touching no state directory or network (the home-manager module runs it when building `bosun.toml`); it checks the file only, not what a launch needs ([preflight](#preflight)) |

With a [`[pace]`](#pace) table, `tick` first probes whether a pass is due, and exits when not.

`tick` writes a `tick-start` line first and a `tick-end` line last ([the log](#the-log)), loads the config, takes the pass lock, has the worklog [renew the tokens](#tokens-on-other-machines) of the runs on other machines, [checks the rate-limit budget](#the-rate-limit-budget) of each GitHub identity in use, runs the [preflight](#preflight), runs the worklog's `refresh`, but for the projects that a budget holds (merged work moves to `DONE`, finished `fresh` dispatches' tabs close and their checkouts go, so their slots free; a failure is a `refresh` [event](#events) and fails the tick, the passes still run), then runs the merge pass and the dispatch pass (below), in that order, and has what runs start from [prepared](#images); the dispatch pass [checks the rituals](#rituals), [triages](#triage) the candidates, unblocks, then picks. One pass failing does not stop the other: each error is reported on stderr and the tick exits 1. After both, the tick writes [its events](#events) into the note.

## The rate-limit budget

Before any pass, `tick` reads GitHub's remaining rate-limit budget with
`gh api rate_limit`, which GitHub does not count against any limit. The resources are `core`
(REST), `graphql` and `search`; the merge pass draws on `core` and `graphql`, the dispatch pass
on those and `search`. bosun does not read the response headers of its own calls.

Each GitHub identity ([spec §3](spec.md#3-configuration)) has a budget of its own. `tick` makes one read for
each identity in use, as that identity: those of the projects with a pass, and, as `refresh` covers every record,
those of the other projects that the worklog's config declares. The default one is read only if one of these projects
uses it: the calls `refresh` makes for a project that the worklog's config does not declare, which are the default
identity's, are otherwise not held.

A pass that draws on a resource with less than the floor left is skipped for the tick, with one
line: `bosun: GitHub rate-limit budget is low (core 100/5000 left, resets 15:00 UTC): skipping the
auto-merge pass(es) until the reset`. The other pass still runs. The next tick reads again, so the
passes resume on the first tick after the reset (or once anything else raised the budget).

The hold is on the projects of the low identity alone; the line names it and them when the projects use
several. The passes run for the others, and leave a held project as it is:

- nothing of it is listed, triaged, unblocked, picked or merged, and its events are neither raised nor cleared;
- its running agents still count against `[dispatch] max`, and its reviews against `max_in_review`;
- the worklog's `refresh` is given the identity in `skip_identities`, and leaves alone every project that has it,
  those switched off or in no config included;
- a Linear issue [with no repo](#a-linear-issue-with-no-repo) whose first candidate is held waits with it.

With every project of a pass held, the merge or dispatch pass does not run at all. `refresh` runs whatever is held,
since it covers the records of every project: with every identity held, it still reconciles those that name none.

```toml
[github]
budget_floor = 10   # percent of a resource's limit; 10 when unset; 0 turns the check off
```

A `budget_floor` outside 0 to 100 fails the load. A budget that cannot be read (`gh` missing, an
answer that is not JSON) holds nothing of its identity: bosun prints `GitHub rate-limit budget unknown, running the
passes` and goes on, since the passes report a missing `gh` themselves. The hold is the [`budget`
event](#events), one for each identity, which belongs to no project: its record is of kind `event` with no repo
([spec §4.5](spec.md#45-records)), closed by a later tick that finds every resource of the identity above
the floor, or no project that uses it. A budget that cannot be read leaves its event as it is, and so does an
owner whose repos cannot be listed the event of an identity that no other project uses.

The worklog's `refresh` shares the reader (`internal/tracker`), but warns instead of skipping, since
the developer invoked it: a `warnings` line when a resource of the default identity is below 10%, and it runs as usual. It gives none when
`skip_identities` has that identity.

## The pass lock

`tick` takes an exclusive, non-blocking `flock` on `pass.lock` in bosun's state directory,
`~/.local/share/quartermaster/bosun/` (created if missing). A `tick` that finds the lock held
prints `bosun: another pass is running; nothing to do` and exits 0, since the timer fires
again. The lock is the open descriptor's, so the OS frees it when its holder dies. The
worklog's lock (spec §7) waits up to a timeout; bosun's never waits, so the two share no code.

## Tokens on other machines

A run in a playpen on another machine holds its tokens in files there, which this machine alone can renew
([ADR 0033](adr/0033-a-run-goes-to-a-machine-matched-by-capabilities.md), [spec §9.2](spec.md#92-task_dispatch)).
Right after the lock, before anything reads GitHub, every full tick runs `worklog renew`, which replaces each one that has less than half its life,
or 15 minutes, left. No budget holds it, and the passes run whatever comes of it. While they do, the tick runs it again every 5 minutes:
a launch may take longer than a token has left, and no other firing does anything meanwhile. It runs it once more as it ends, since the
next tick is counted from there.

- What the tick's last renewal could not renew is one line for each run and one `machine-renewal-<machine>` [event](#events) for each machine, and is
  tried again by the next tick. It does not fail the tick; a `worklog renew` that cannot run does.
- The time between two full ticks must be less than what a token has left when it is due: half its life, 30 minutes for one of an hour. A
  minter may also give a token it had already: `playpen-minter-agy` takes a new one only once 10 minutes remain. So keep a [`[pace]`](#pace)
  `idle` plus its `probe`, or the interval of a timer with no `[pace]`, under 9 minutes: the tenth is for the end of a tick and a timer that fires late.
  The probe interval counts because a full tick starts only as the timer fires, up to that much after `idle` has passed. A tick that finds it longer, while the pool of a project has another machine, raises a
  `renewal-gap` [event](#events). With no `probe` in the table it goes by `idle` alone. With no `[pace]` it goes by [`[backoff] tick`](#backoff), which the home-manager module sets to the
  timer's interval, and says nothing when that is unset.
- With no timer nothing is renewed, and such a run's requests fail once its first tokens expire. `worklog renew` by hand
  does the same as a tick.

## Pace

A tick every 5 minutes is slow while the developer is reviewing what it produces, and a full
tick every minute all day is wasted. With a `[pace]` table the timer fires often, and each
firing decides from local state whether to run a full tick
([ADR 0026](adr/0026-bosun-probes-often-and-ticks-at-a-pace.md)):

```toml
[pace]
active = "60s"   # between full ticks while things are changing
idle = "5m"      # between full ticks otherwise; at least active
hold = "15m"     # how long after the last change bosun stays active
probe = "30s"    # how often the timer fires; optional
```

The keys are Go durations with no default, and the first three are stated together. `probe` changes no pace: bosun cannot see
its timer's interval, and needs it only to tell whether full ticks come often enough for the
[tokens on other machines](#tokens-on-other-machines). With a timer of your own, set it to that timer's interval. Without the table
every firing is a full tick and there is no wake. The home-manager module writes the table from
its [pace options](#packaging).

### The probe

The probe reads bosun's state directory and, through `worklog reports`, the records and the
runs' directories. It calls no network and takes no pass lock. When no full tick is due the
process exits 0 having printed nothing. A full tick is due, in this order:

| `reason` | when |
|---|---|
| `wake` | the wake file is there |
| `report` | an `IN_PROGRESS` sandboxed run has a report `refresh` would apply that no full tick has started with |
| `active`, `idle` | the pace's interval has passed since the last full tick ended (2 s early counts) |

`worklog reports` answers with what `refresh` compares: the reports that pass its checks and
differ from the hash on their record ([spec §9.2](spec.md#92-task_dispatch)). A worklog that
cannot answer has none, and the next tick due by the clock reports why. It starts no guest of a `vm`
that is stopped, so the report in one waits for that tick too.

### The wake

The wake is the file `wake` in the state directory. The worklog writes it
(`[bosun] wake`, [spec §3](spec.md#3-configuration)) once a verb the developer ran by hand is
done and has changed a record or published: `review`, `publish`, `claim`, `ritual`, a `send`
from a ▶ button, and any `note` verb that changes a record or `Projects.md`, as
switching the [profile](#profiles) does, but for `note view`, which is nothing to bosun. bosun's own calls pass `--no-wake`,
and the MCP server's tools, which are the agents', write none. A full tick clears the wake as it
starts, under the pass lock, so one written while it runs is served by the next firing.

### Active and idle

bosun is **active** until `hold` after its last **change**, kept with the end of the last full
tick in `pace.json` in the state directory. A change is a full tick that:

- served a wake;
- saw a watched PR differ from its last check: merged, closed, a new head, label, comment or
  review (one with a body, or requesting changes), or a changed check or mergeability;
- saw the worklog's `refresh` apply something;
- saw an issue or private task ready that was not at the project's last listing;
- dispatched, unblocked, published or merged.

A tick that sees nothing leaves the time alone.

While active, a watched PR's [backoff](#backoff) is not consulted: every one is re-checked at
each full tick. An unchanged one keeps its schedule, which resumes when bosun goes idle.

A tick that finds the budget of every GitHub identity that the merge and dispatch passes use under [`budget_floor`](#the-rate-limit-budget)
leaves the pace idle, whatever the activity, until a tick finds one above. A wake and a report are still served.

## The ETag cache

The merge and dispatch passes read GitHub through `gh api` REST calls (the open PRs, a PR, its files, its check runs, its review comments, an issue). `tick` keeps the (ETag, body) of each plain GET in `gh-etag.json` in the state directory and sends the ETag back as `If-None-Match` (`internal/ghcache`, spec §7.1). An unchanged answer is a 304, which does not count against the rate limit, and the kept body is used. Entries not stored or served for 7 days are dropped; a missing or corrupt file is an empty cache. Each GitHub identity has its own entries. Mutations (`merge-async`) and paginated reads of more than one page are not cached.

## Configuration

`$XDG_CONFIG_HOME/quartermaster/bosun.toml` (`~/.config/...` when unset); `--config <file>`
replaces it and must exist. A missing default file is not an error. Built-in defaults are
neutral. An unknown key is a load error, as in the worklog's config (spec §3). Keys are listed in
each section below.

`main` resolves the config path and the state directory; no package reads the environment or
the cwd.

### Projects

`[projects."<owner>/<repo>"]` declares a project bosun works on. Which Linear issues or Jira tickets belong to it,
which GitHub **identity** its work is done under, and which accounts its **perimeter** admits ([ADR 0024](adr/0024-a-tier-names-its-weakest-model-and-dispatch-picks-the-channel-with-headroom.md)),
are not declared here: the worklog's config declares them once (`projects."<owner>/<repo>"`,
`projects."<owner>/*"`, `[identity.<name>]`, and `[account.<name>] reserved`, spec §3), and bosun reads them through
`worklog note projects` at the start of a tick that runs the dispatch or the merge pass, or lists the repos of an `<owner>/*` table:

```toml
# worklog.toml
[projects."acme/web"]
linear = { team = "acme/ENG", project = "Checkout" }   # project is optional
```

`team` is `<workspace>/<TEAM>` (the ref forms of ADR 0013, such as `acme/ENG`); `project` is a
Linear project's name, non-empty when set, and narrows the team to that project. The worklog's load
fails on a malformed `team` or an empty `project`. A `linear` key under a project in `bosun.toml`
fails bosun's load, with a message that names `worklog.toml`: the two copies could drift. A project
that tracks its work in Jira has `jira = { project = "acme/ENG" }` there, `<site>/<KEY>`, under the same
rule ([ADR 0034](adr/0034-jira-is-a-tracker-and-a-ticket-stays-in-its-project.md)). A tick
whose worklog cannot give the mapping (an older worklog with no `projects` verb, a failing
command) fails both passes, which report each of their projects, instead of running with none.
Load fails on a key that is not `owner/repo` or `<owner>/*`, or an unknown key.

bosun lists, reads and merges each project with the `gh` configuration directory of its identity. One with no
login there fails that project alone, in an event that names the identity; the others go on. The repos of an
`<owner>/*` table are listed as the owner's identity, so when the worklog cannot say which that is, no owner is
listed. The [rate-limit budget](#the-rate-limit-budget) is read for each identity in use, and a low one holds its own projects alone.

#### Every repo of an owner

`[projects."<owner>/*"]` opts in every unarchived repo of an owner with one table, so a new repo
needs no config edit. It takes the sub-tables a project takes (`dispatch`, `filter`,
`auto_merge`, `linear`, `private`), each applying to every repo it covers:

```toml
[projects."acme/*".dispatch]
tier = "..."
max = 1                  # per repo, as an explicit table's; the global [dispatch] max still bounds the total
```

- **Listing.** At the start of each tick, once the pass lock is held and before any pass,
  bosun lists the owner's repos with `gh repo list <owner> --no-archived`. The list is never
  cached or written to the config. A tick with no wildcard lists nothing.
- **Ready issues.** The dispatch pass lists a wildcard's ready issues with one search per owner,
  not one list per repo: `gh api --paginate search/issues?advanced_search=true&per_page=100&q=...`
  for `user:<owner> type:issue archived:false label:ready-for-agent state:open`, paged to GitHub's
  1000-result limit, each result carrying its repo, its direct sub-issue parent and its open-blocker
  count. The first repo of the owner the pass lists asks, and the others are answered from that
  search; a pass that is at its caps for every repo of the owner makes none. The results are split
  per repo, and those of a repo the wildcard left out (no checkout, archived) are dropped; the rest
  are ranked and capped as an explicit project's. The [filter](#filter) goes to the search: a
  `github` query as its search terms, a single `assignee` as `assignee:`; several assignees are
  applied to the results, since a search ANDs them, and `me` is then read with `gh api user`. A
  search that fills the limit fails the owner's projects for the tick, as it may be cut short. An
  explicit `owner/repo` table keeps its own per-repo list (`gh issue list`), and so does a project
  with a `linear` source. One search per owner per tick keeps bosun well within GitHub's search
  limit (30 a minute). After the first pass the search too asks only for the changes
  ([below](#ready-issues-since-the-last-pass)): `updated:>=<watermark minus 5 min>` in place of
  `label:ready-for-agent` and `state:open`, so it sees what closed or lost its label.
- **Checkout.** A listed repo with no checkout at `<projects.root>/<owner>/<repo>` is left out,
  with one line on the output: `bosun: o/r: no checkout at <dir>, so projects."o/*" leaves it out`.
  Dispatch runs in the checkout.
- **Precedence.** An explicit `[projects."owner/repo"]` table wins over the wildcard for that
  repo, whole: the two never merge, so an explicit table with no `dispatch` makes the repo one
  the wildcard's dispatch does not cover. Names match case-insensitively.
- **Failure.** A listing that fails (an unknown owner, no `gh`, a network error) is that
  `<owner>/*` project's failure: an event under *Decisions for you* ([ADR 0018](adr/0018-attention-reads-triage-and-events-from-the-note.md)),
  a non-zero tick, and the owner's repos are left out of that tick. The other owners and
  projects run as usual. A listing that fills `gh`'s 1000-repo limit is a failure too, as it may
  be cut short.

Load fails on `*/repo`, `owner/x*` and any other glob, naming the accepted forms.

A project may have a private tracker ([ADR 0017](adr/0017-a-project-may-have-a-private-tracker.md)), as in the worklog's config (spec §3):

```toml
[projects]
root = "~/src/github.com"                   # optional: the default; checkouts are <root>/<owner>/<repo>

[projects."acme/web"]
private = { remote = "private" }            # the git remote the beadwork branch is pushed to
```

Bosun finds a project's main checkout, where `bw` runs, as the worklog does: `projects.root`
(`~` expanded; default `~/src/github.com`) joined with `<owner>/<repo>`. The root sits in the
same `projects` table as the owner/repo tables, so no project is named `root`. There is no
per-project `path`.

`private.remote` has no default. Load fails on an empty remote or one named `origin`. After
loading, `tick` lists the checkout's remotes with `git remote` and compares URLs with `git remote
get-url`; loading itself reads no repo. A remote with `origin`'s URL stops the tick. A remote the
checkout does not have is a warning on the pass's output, `bosun: o/r: private remote "x" does not
exist in <checkout>, so its private tracker is off`, and that project's private tracker is off:
none of its tasks is picked, read or written, and a `beadwork:` ref of it fails as having no
private tracker. A remote list git cannot give stops the tick. The pass builds the project's beadwork tracker, which runs `bw sync` before every
read and after every write, and a failing sync is a warning. No pass reads it yet. Bosun does not
check the git and jj guards: `worklog refresh` does, and shows the jj setting to add
(`git.private-commits = 'author(exact:"beadwork")'`).

#### Active projects

The developer narrows the projects from the dashboard: `Projects.md` in the vault holds one boolean
property per project, named `owner/repo` (`true` or `false`; a missing key means active)
(spec §4.6, [ADR 0022](adr/0022-the-dashboard-says-what-to-do-next.md)). Each tick bosun
reads it through a `worklog note` verb, never by parsing the vault itself, and skips an inactive
project: no dispatch, no unblock and no merge, said once on the output. The property only narrows:
a project this config does not declare stays untouched whatever `Projects.md` says. The file is the
vault's, not Obsidian's: the same verb makes it when there is none, whatever `[dashboard] surfaces` in
the worklog's config says, and without Obsidian the property is edited as text.

#### Profiles

A profile is a named list of projects, `owner/repo` or `<owner>/*`, in the worklog's config
(`[profile.<name>]`, [spec §3](spec.md#3-configuration)). The developer chooses from either
[dashboard](spec.md#46-dashboard) what bosun works on, and one choice is in force at a time:

- **a profile**: its projects go first, for picks ([order](#order)) and triage
  ([order and starts](#order-and-starts)). It is a preference and not a fence: a slot nothing in the
  profile wants goes to a project outside it, and no project is left out, which is what
  [active projects](#active-projects) are for;
- **`none`**, also when nothing was ever chosen: every project ranks alike;
- **`off`**: bosun starts nothing new, no issue, no batch and no triage, and lists none. What was
  started goes to its end: the refresh, with its reviews, reworks and publishing, the unblocks, the
  merges, the rituals and the pulse all run. The answer of a triage that asked
  [which repo](#a-linear-issue-with-no-repo) an issue is of is read once bosun is on again.

The choice is the `profile` property of `Projects.md`. Each tick that has a project to merge or dispatch
reads it through `worklog note profile`, and stops, as for the active projects, when the worklog cannot
answer. A switch takes effect at the next tick, with no restart, and [wakes](#the-wake) bosun. The
output says it once:

```
bosun: profile work is in force: its projects go first
bosun: switched off: starting nothing new
bosun: warning: the profile chosen, "work", is not in the worklog's config: read as none
```

Nothing switches it by the clock.

What the dashboard shows is another choice, the [view filter](spec.md#46-the-dashboard): the `view` property
beside this one, a profile or `none`. bosun never reads it, and choosing it neither changes the profile
bosun works on nor wakes bosun, so that it can work on one profile while the developer looks at another.

### Filter

A filter narrows the `ready-for-agent` issues bosun picks as new work, on shared repos and
Linear teams especially. The top-level `[filter]` is every project's; a project's own `filter`
replaces it whole (its fields never merge with the top-level's, so `filter = {}` lifts it for
that project). There is no default: with neither, every ready issue is a candidate. A project with a
[private tracker](#private-tasks) is filtered the same way: `assignee` applies to its tasks too, and
`beadwork` narrows them.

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

[projects."acme/shop"]
# Jira: a fragment of JQL
filter = { assignee = ["me"], jira = "component = api AND sprint in openSprints()" }

[projects."acme/infra"]
# beadwork: `bw list` flags, for the project's private tasks
filter = { assignee = ["me"], beadwork = ["--label", "backend", "--priority", "1"] }
```

`assignee` lists tracker logins; an issue passes when it is assigned to any of them. `me` is
the key's own user: GitHub's `@me`, Linear's viewer, Jira's `currentUser()`. Another login is a GitHub login, a Linear
user's display name (the nickname a mention uses, unique within the workspace), or a Jira account id. An empty or
absent `assignee` is no assignee filter. An empty login, a blank `github` or `jira` query, a `linear` that is not a table, or an unknown filter key
fails the load.

A top-level login applies to GitHub and Linear projects alike, but a GitHub login and a Linear
display name rarely match, so an explicit login there can match nobody on one side. Keep the
top-level filter to `me`, and put explicit logins in a project's own `filter`.

`assignee` is the one field the trackers share. Each tracker also takes a native filter, which
the others ignore:

- `github` is a string in [GitHub's issue search syntax](https://docs.github.com/en/search-github/searching-on-github/searching-issues-and-pull-requests),
  passed to `gh issue list --search`.
- `linear` is a table holding any Linear
  [`IssueFilter`](https://github.com/linear/linear/blob/master/packages/sdk/src/schema.graphql),
  sent as the JSON it decodes to.
- `jira` is a fragment of [JQL](https://support.atlassian.com/jira-software-cloud/docs/use-advanced-search-with-jira-query-language-jql/),
  with no `ORDER BY`.
- `beadwork` is a list of `bw list` flags and their values, for a project's private tasks:
  `--type`, `--label`, `--priority` and `--grep`, each followed by one value. Any other flag, a
  flag with no value, or the `--flag=value` form fails the load, so a filter can only select:
  it never reads closed tasks, a status or a different output.

A native filter only narrows. Bosun's own conditions (the `ready-for-agent` label, an open
issue, the Linear team or Jira project, and `assignee`) always apply: GitHub's query is wrapped as
`(<query>) is:open`, so even an `is:closed` or an `OR` cannot widen it (`gh` would otherwise
drop its own open state when the query names a closed one), and Linear's filter is a sibling in
`and: [<bosun's conditions>, <yours>]`. Jira's is put in parentheses after `AND`, and what it lists is
checked again for the project, the label and an open state. The trackers' filters are not portable: a `github`
query means nothing to Linear, nor a `linear` table to GitHub, so a top-level native filter
suits only a setup whose projects all use that tracker. Put it in the projects' own `filter`.

`beadwork` only narrows too: the tracker runs `bw ready --json`, which lists the tasks no open
task blocks, and keeps those `bw list <flags> --limit 0 --json` also lists (`--limit 0` is no
limit; `bw list` stops at 10 otherwise), so a flag cannot bring a blocked, closed or
`ready-for-human` task in. `assignee` on a private tracker names logins as `bw` records them, free
text, and `me` is `git config user.name` read in the project's checkout, resolved by bosun before
the tracker is called: with no `git`, or no name set, the project's private tasks are not listed and
the pass says why, its shared issues unaffected. A shared tracker's `me` stays its key's user.

A mistake fails differently on each side. A GitHub query typo, such as a misspelled label,
matches nothing rather than failing, so a project that suddenly has no new work may have a bad
query: try it with `gh issue list --search`. Linear rejects an unknown field when bosun queries
it, so an error appears at the pass and not when the config loads, and so does Jira a JQL error. The load checks only that
`github` is not blank and `linear` is a table; an unknown key under `[filter]` fails it.

Each tracker filters server-side (`tracker.Tracker.Ready` takes the filter): GitHub runs
`gh issue list --assignee` once per login, since it takes one, and merges the lists; Linear
adds `assignee: { or: [{ isMe: { eq: true } }, { displayName: { in: [...] } }] }` to its issue
filter. `github` is added to each `gh` run as `--search`, and `linear` ANDed in. The filter applies to picking new work only: unblocking and auto-merging what bosun
already dispatched ignore it.

### Linear access

`[linear.<workspace>]` is how bosun reaches a Linear workspace (the URL key), as the worklog's
does ([ADR 0013](adr/0013-linear-is-a-second-tracker.md)):

```toml
[linear.acme]
api_key_command = ["security", "find-generic-password", "-s", "acme-linear", "-w"]
```

`api_key_command` is an argv that prints the workspace's personal API key; `bosun` runs it at most
once, when a Linear call first needs it, and the key is never written in config. A failing
command's error carries its standard error only. The command is required (empty or missing fails
the load), and a project that has a `dispatch` table or an `auto_merge` table and a Linear team
(from the worklog's config) needs that team's workspace here; the tick fails when it does not. The dispatch pass and the merge pass call Linear.

### Jira access

`[jira.<site>]` is how bosun reaches a Jira Cloud site, `<site>.atlassian.net`, as the worklog's does
([ADR 0034](adr/0034-jira-is-a-tracker-and-a-ticket-stays-in-its-project.md)):

```toml
[jira.acme]
email = "ann@example.com"
api_token_command = ["security", "find-generic-password", "-s", "acme-jira", "-w"]
```

Both keys are required. The command prints the account's API token, and bosun runs it at most once, when a
Jira call first needs it. A failing command's error names the site and the exit code, and nothing the
command printed. A project that has a `dispatch` or an `auto_merge` table and a Jira project (from the
worklog's config) needs that site here; the tick fails when it does not. A Jira project is one repository's,
so none of the steps below apply to a ticket.

bosun does not move a ticket's status itself: the `refresh` that every tick starts with does, to the
statuses the worklog's config names ([spec §6](spec.md#6-mcp-tools)), and its warnings are printed.

### Which repo a Linear issue belongs to

Several projects may map the same team. The candidates for an issue are the projects whose
Linear `team` (the worklog's `projects."o/r".linear.team`) is the issue's workspace and team, and whose `project`, when set, is the
issue's Linear project. `tracker.Issue` carries no Linear project, so the caller supplies it
(empty when unknown, which resolves by team alone). The repo is the first of:

1. **The project** of the issue's open record, when it is already a work item.
2. **A `repo:<repo>` label** on the issue naming a candidate by repo name, or
   `repo:<owner>/<repo>` when two candidates share a repo name. A label naming a non-candidate,
   an ambiguous bare name, or two different candidates is ignored.
3. **The only candidate**, when there is exactly one.

Otherwise the issue is unresolved, with its candidates. `bosun/internal/resolve` does this
as a pure function; the dispatch pass (below) triages an unresolved issue, then asks the
developer.

## Preflight

A config with a `dispatch` table runs `worklog note preflight` once at the start of every tick,
before any pass, so the check sees the timer's own `PATH` and environment
([spec §6](spec.md)). Its result is not kept across ticks. A sandboxed harness that lacks
something (its sandboxed program, `sandbox_command` or else `command`, an executable file; `nix`; playpen; a minter's program; the interpreter of a launch script quartermaster generates for it, when unresolved or with an unknown nix store closure, on this machine too; with another machine configured, a path of its `sandbox_toolchain`):

- raises one `preflight-<harness>` [event](#events), closed by the first tick whose check passes;
- holds back the runs that would resolve to it: picks, batches and unblocks, each tier
  resolved as the worklog's dispatch resolves it ([quota](#quota)), a record's last channel
  included, in the environment the project names, if any. The pass says so once per tick. The harness's siblings are not tried in its place,
  and work that resolves to another harness goes on. A triage is never held: the check is of the
  sandboxed launch, whereas a triage agent works unsandboxed in the project's session and starts in
  the project's shell, with that shell's `PATH`; if its program is missing there, the spawn fails
  and raises the `triage` [event](#events).

A harness is checked once for the projects with no environment, named or by default, by its `sandbox` key, and once in each
`playpen`, `vm` or `container` environment that can run it ([spec §3](spec.md#3-configuration)), whose event is
`preflight-<harness>-in-<environment>` and holds that environment's projects alone. The default playpen is
checked the same way when a project's `isolation` alone puts its runs there: its event is
`preflight-<harness>-in-default-playpen`, and the report calls it `+sandbox`. A project whose machines would not
all give its runs the same isolation is held by the environment it names, if any. One whose runs may be claimed in different environments, as
it names several or its `isolation` accepts the default playpen beside the one it names, is held by none once a machine is configured for them: which one a run gets follows from the machine, the issue's labels and its tier, and the worklog's dispatch
checks that one, and answers with a [wait](#caps) when it fails. A `vm`
environment is checked for harnesses of kind `claude` alone, the only ones it runs. That a project's guests lack
the harness's program is not a failed check but the wait for a template ([caps](#caps)).

The runs of a `vm` or a `container` are reviewed in the default playpen, so with an environment of either kind configured, each
harness playpen can run that sets no `sandbox` is checked there too, for a reviewer alone (the
`review_only` entries of [spec §6](spec.md)). One that fails raises a `review-preflight-<harness>` event,
closed by the first tick whose check passes or, for a harness still configured, no longer has the entry
(no such environment is left, say, or the harness sets `sandbox`). A harness's `sandbox_command`,
`sandbox_toolchain` and `sandbox_args`, which such a reviewer runs with, need no `sandbox` key then. It holds no work: a project with no environment, named or by default, runs on that harness on the host, and the harness of a
`vm` project's reviewer is only known once the review starts.

A harness's own program that is a `#!` script is a warning, not a failure: it raises no event and holds
nothing, and the tick prints it at most once a day per harness (`preflight-warned.json` in the
state directory keeps the day). playpen launches a wrapper script, such as Homebrew's for `agy`,
when what it runs lies under the harness's `sandbox_toolchain`, and refuses the launch otherwise.
A script in the nix store is granted what it needs ([spec §3](spec.md#3-configuration)) and is no warning, unless nix could not say what that is.
(By contrast, a launch script quartermaster generates itself fails preflight on any machine when its interpreter does not resolve or has an unknown nix store closure.)

Each configured machine ([spec §3](spec.md#3-configuration)) is checked in the same call, for what its table declares. One that
lacks something, or whose harness there is a script that runs what its launch does not grant, raises a `machine-preflight-<machine>` event, closed by the first tick that finds nothing missing or
the machine gone from the config. The tick does not show a machine's warnings, unlike this machine's harnesses': only `worklog preflight` and the
`preflight` tool do. While it does not answer, its event stays as it is, and the
[refresh](#commands) raises the one of its silence. bosun holds no work for a machine: the worklog's
dispatch looks at each machine of the project's pool again and passes over one that lacks what the run needs, and with
none left it answers with a [wait](#caps). For the same reason, a harness that fails its preflight here holds no run of a project whose pool has another machine.
It still holds a run whose checkout is on this machine when that has no name in the config.

The program of a GitHub identity's own `github_minter` is checked in the same call too, and bosun holds nothing for it: the
worklog refuses each sandboxed dispatch of that identity's projects, whose events then name it, and the other projects go on.

A preflight that cannot run fails the tick and holds nothing: a `fresh` dispatch runs the same
check itself and is refused before any checkout. `worklog preflight` runs it by hand, with your
shell's `PATH`.

## Dispatch

[ADR 0015](adr/0015-bosun-dispatches-and-merges-on-a-timer.md) steps 2, 3 and 4 are this pass; it
runs after the merge pass, and [unblocks](#unblock) before it picks. Like `auto_merge`, it is opt in per project: a project with no
`dispatch` table is never picked from, and `tick` calls neither `gh`, Linear nor the worklog
when no project has one.

```toml
[dispatch]                       # required once any project has a dispatch table
max = 4                          # the most agents running at once in all, 1 or more
max_in_review = 3                # optional, no limit when unset: hold the picks at this many IN_REVIEW items waiting on you, 1 or more
batch_max = 4                    # optional, no cap when unset: the most issues in one batch, 2 or more (ADR 0023)
solo_label = "no-batch"          # optional, "no-batch" when unset: an issue carrying this label joins no batch (compared without case); "" is none
stale_after = "30m"              # optional, no check when unset: raise an event for a ready issue skipped this long for an unexpected reason (below)

[projects."acme/web".dispatch]
tier = "basic-implementation"    # optional: a fallback tier for the project's items, from the worklog skill's tier table
max = 2                          # required: the most agents running at once for this project, 1 or more
weight = 10                      # optional, 0 when unset: higher first, at a tie (below)
batch = true                     # optional, true when unset: false turns batches off for this project (ADR 0023)
```

There is no default cap, so a missing or non-positive `max` fails the load, as does a project
table with no `[dispatch] max`. `batch_max` has no default either: unset means no cap, and a
value below 2 fails the load ([ADR 0023](adr/0023-bosun-dispatches-a-group-of-related-issues-as-one-batch.md)).
`solo_label` defaults to `no-batch` (compared without case; `""` turns it off, and a triage state
label, comma or untrimmed value fails the load). `batch` defaults to `true`; setting `batch =
false` turns batches off for a project or an `<owner>/*` wildcard, with an explicit repo table
replacing the owner's. A tier is a property of a task, not of a project: it comes from the
issue's `tier:<name>` label (below), so `tier` is optional and only a fallback stamp for an issue
with no usable label: without it bosun upserts its items with no tier and the worklog's default tier
applies. When set it is checked against the table the worklog skill owns
(`skills/tiers.go`), and an unknown tier fails the load. The worklog's own
routing ([ADR 0011](adr/0011-a-work-items-tier-routes-it-to-a-harness.md)) picks the harness. `weight`
may be negative.

### Which issues

For each project that opted in, the pass lists the project's `ready-for-agent` issues, filtered
by the project's [filter](#filter). A project with a `linear` entry gets them from its Linear
team, one with a `jira` entry from its Jira project, otherwise from its GitHub repo. A Linear
issue is first resolved to a repo (above), and belongs to the project when that is it.

#### Ready issues since the last pass

A GitHub project's listing asks only for what changed. In its state directory (beside
`pass.lock`) bosun keeps `ready.json`: for each listing, keyed by the project `owner/repo` or, for a wildcard's one search, `<owner>/*`, the
start of the last pass whose listing succeeded (the watermark), the start of the last full
listing, a signature of the filter, and the ready issues as that pass left them.

- A listing passes `updated:>=<watermark minus 5 min>` to GitHub's search, so only issues
  updated since come back, in any state and labelled or not. The five minutes absorb the skew
  between the clocks.
- Issues not returned keep their standing from the last list: bosun adds what comes back open
  and `ready-for-agent`, and drops what came back closed or unlabelled.
- **Once a day** the list is full and replaces the kept set: the first listing after the last
  full one is 24 hours old. This catches a change that does not bump `updated_at`, and an issue
  that left the project's assignee or search filter. A changed filter, or a clock that went
  back before the stored time, also lists in full.
- A changes listing that returns as many results as its limit (200 for a project's list, 1000
  for an owner's search) may have missed some: bosun takes the full list in that same pass,
  instead of keeping a set that silently lacks them.
- A failed listing leaves its watermark where it was; the next pass reaches back from it.
- A missing, unreadable or corrupt `ready.json` means a full list, never an error that stops the
  tick. A file that cannot be written is reported on stdout and costs the next pass a full list.

The [triage candidates](#which-issues) of an owner wildcard are kept the same way, under
`triage <owner>/*`.

Linear, Jira and private (beadwork) listings are not kept: they list in full every pass. The
expansion of an owner wildcard (`projects."<owner>/*"`) lists the owner's repos in full every
tick; only the ready-issue and triage-candidate listings are incremental.

#### Blocked issues

An issue with at least one open blocker waits, unless every one of them is in its
[group](#related-issues): it is not picked, gets no item in the *Agent queue*
and is not dispatched. A closed blocker does not count. The first pass that holds an issue back
prints `dispatch: o/r#307 waits on o/r#268` (naming an open blocker), and no event is raised,
since a blocker is not the developer's to act on. The pass does not say it again until the issue
has been released and held anew.

- **GitHub** (a native dependency): `gh issue list` asks for `blockedBy` along with the issue.
  The owner search (`gh api --paginate search/issues?...`) carries each issue's
  `issue_dependencies_summary.blocked_by` count without dropping blocked issues from the kept set,
  so that they can be picked when their blockers close; the blockers of those with an open blocker
  are read with `gh api repos/<repo>/issues/<n>/dependencies/blocked_by`.
- **Linear**: an inverse `blocks` relation from an issue whose workflow state type is not
  `completed` or `canceled`.
- **Jira**: an "is blocked by" link to a ticket whose status is not in a done category.
- **Becoming unblocked.** Closing a blocker may not bump the blocked issue's `updated_at`, so
  the [incremental listing](#ready-issues-since-the-last-pass) would not return it until the
  daily full list. A blocked issue therefore stays in `ready.json` with its blockers, and at pick
  time each blocker that was open is read again through the ETag cache (a 304 is free, and a
  GitHub read of an unchanged blocker is one). The issue is picked on the first tick after its
  last blocker closes. A blocker that cannot be read holds the issue and fails the project's
  pass. `ready.json` also keeps the refs already announced, to say each wait once.
- Private (beadwork) tasks skip open blockers as [below](#private-tasks).

#### Related issues

Related issues go to one agent, as a **batch**
([ADR 0023](adr/0023-bosun-dispatches-a-group-of-related-issues-as-one-batch.md)). Among the
project's ready issues, GitHub's, Linear's or Jira's, two are in one **group** when one blocks the other
or both have the same direct parent epic. An epic that spans repos gives a group per repo, and a
sub-epic's issues group under the sub-epic. Jira tickets are grouped by their links alone: their epic is
not read.

- An issue with an open blocker that is not a free ready issue of the same project waits, as
  [above](#blocked-issues), and so does everything that depends on it. The others group without it.
- A group of one is [picked](#a-pick) alone. Two or more are [one batch](#a-batch).
- `[dispatch] batch_max` caps a batch: a larger group sends its first `batch_max` in dependency
  order, ties in [rank order](#order), and the rest are left for a later batch.
- **Opting out.** An issue carrying `[dispatch] solo_label` (`no-batch` by default, compared
  without case; `""` is none), or any issue of a project (or owner) with `dispatch.batch = false`,
  joins no group and is never a batch's member. With no open blocker it is [picked](#a-pick) alone
  in rank order under the same caps; with an open blocker it waits until that blocker closes,
  whether or not the blocker is ready in the same project. The rest of its group forms its groups
  without it, and an issue that depends on a solo issue waits until it closes (announced once, as
  [above](#blocked-issues)), since a batch's stack stands on the default branch.
- An issue that an agent works alone (its record is `IN_PROGRESS`, in no started batch) keeps its
  group from forming a batch. The issues of the group with no open blocker are picked alone, and
  the dependents wait. Once it is in review the others group again, but an issue it
  blocks still waits until it closes, since a batch's stack stands on the default branch.
- An issue whose `TODO` record is in an open batch that bosun did not make, or that has started, is
  left alone, and the pass says so.

Private tasks are never grouped: their listing gives no blockers and no parent.

#### Private tasks

A project with a `private` table ([ADR 0017](adr/0017-a-project-may-have-a-private-tracker.md))
also has its private tracker's tasks listed: those labelled `ready-for-agent`, never
`ready-for-human`, that no open task blocks. They join the shared issues in the project's one
queue, [ranked](#order) together and held to the project's and the global caps. A failing tracker is
reported, and the other's work is still picked. A task's work item is the record of the ref
`beadwork:owner/repo/<task>`, whose id the worklog derives from it (`beadwork-bw-a1b2`), and is
dispatched `fresh` like any other: its checkout, jj
workspace, branch and agent carry the task id ([spec §9.2](spec.md)). The agent's prompt holds
the task's title, description and comments, and tells it to write the PR and the commits from the
diff and never to quote the task, since the PR is public and the task is not. The PR's branch is
the task id, so the [unblock](#unblock) pass finds it as it finds any other.

An issue is never picked when:

- it has the label `ready-for-human`, the supervised mode;
- **its record is claimed** ([ADR 0021](adr/0021-work-items-are-records-and-the-day-is-a-journal.md)):
  the record of the issue's ref (`record`, and the open records `read` lists) exists in any state
  but `TODO`, whatever the day it was made. One an agent or the developer works (`IN_PROGRESS`,
  `IN_REVIEW`, `WAITING`) and one that is finished (`DONE`, `DROPPED`) is not new work. `read`
  lists only the open records, so a ref with none open is looked up by ref (`record`) to see a
  closed one: the issue is skipped, and the pass says so, with the command that starts it
  (`skipped: ^id is DONE (to start it: worklog note item '{"id":"id","reopen":true,"kind":"issue"}')`).
  The exceptions are a `DONE` triage record, which finished the triage and not the work, and a
  `DONE` issue record (or one with no kind) whose issue was **reopened on its tracker** since: bosun reopens the record
  ([spec §4.3](spec.md#43-transitions)) and dispatches it. That is a GitHub `reopened` event, a
  Linear or Jira move from a closed workflow state to an open one, or a beadwork history `reopen` entry,
  dated on or after the day the record closed and later than the one bosun last reopened it for
  (the record's `reopened`), so that work
  that finishes and leaves its issue open and ready is not started again. A `DROPPED` record is
  the developer's to reopen. A `TODO` record
  is the backlog: it is dispatched as it is, with no second record and its own tier, whether a
  failed pass left it or the developer filed it, as long as it says kind `issue`; a `TODO`
  record of another kind (a triage, a decision), or of none, is not work to start, and the issue is skipped
  with that said (`skipped: ^id is a TODO decision record, not an issue`). `refresh` closes a
  triage record once its issue is ready, so a `TODO` one left is a fault, and reads as one
  (`skipped: ^id is a TODO triage record of a ready issue: its triage record was not closed`). A dispatch the worklog
  refuses because the record was claimed since the read (`it is claimed or finished already`) is
  a skip too, never an error or an event;
- it has an open blocker, so it waits ([below](#blocked-issues));
- its project has no free slot (below).

The pass reads the open records once with `worklog note read`. The records are the work
([ADR 0021](adr/0021-work-items-are-records-and-the-day-is-a-journal.md)), so the pass needs no
journal: with none for today (the worklog's `day_open` has not run) `read` returns the records
with a null `note`, and picks, unblocks and events run as on any day. Only what the journal alone
holds, its objectives and Parts, is missing, and bosun treats both as optional. The pass prints only
what it did (a dispatch, a triage, a question, a skip) and errors: a quiet tick prints nothing. The
claim check does not look at the day: a record made last week and still `IN_PROGRESS` claims its
issue today, which a lookup of today's note alone missed. The dispatch of a record that has a
checkout from an earlier dispatch finds that agent in rex by the name it is about to use. It
refuses, naming the pane, while that agent is working or blocked, and the issue is not started
twice; a finished agent's tab is closed first ([§9.2](spec.md)).

### Stale skips

A ready issue that does not start, tick after tick, is otherwise only a line in the log. With
`[dispatch] stale_after` set (a positive Go duration; no default), each ready issue the pass
skips has a reason that is one of two kinds, decided where the skip is made:

- **expected**: a cap is full, the project's [template](#caps) is not made, a [quota](#quota) or a [preflight](#preflight) holds the harness,
  the issue has an open [blocker](#blocked-issues), its record is claimed (`IN_PROGRESS`,
  `IN_REVIEW`, `WAITING`), its project is switched off, or a [ritual](#rituals) is due;
- **unexpected**: everything else, among them a `TODO` record of another kind than `issue`, a
  `DONE` or `DROPPED` record of an issue that is open and ready, a `TODO` record with a pane or a
  checkout, a `TODO` batch of yours that holds the issue, a Linear issue no project resolves whose
  triage record is finished, a dispatch that fails, and a record or blocker that cannot be read.

In `stale.json` in its state directory bosun keeps, per ready issue, since when it has been
skipped for the same unexpected reason. A dispatch, an expected reason, or the issue leaving the
ready list clears it, and another reason starts the clock over. A tick that does not list a
project's issues (a full cap, a `max_in_review` hold, a due ritual, a listing that failed) says
nothing of them: the clock and the event stay. Once the reason has held for longer than
`stale_after`, the tick raises a `stale-<id>` [event](#events), one per issue, closed by the
first tick that finds the issue dispatched, no longer ready or no longer skipped for that
reason. The skip lines of the output are the same with the check on or off. With `stale_after`
unset no state is kept, no event is raised and an open one is closed.

### Order

Candidates are ranked, and the first take the free slots:

1. an issue an unsettled (not `DONE` or `DROPPED`) objective of today's note names, by its ref
   (`acme/web#7`, `acme/ENG-12`, `jira:acme/ENG-12`, `beadwork:acme/web/bw-a1b2`), its URL, or for Linear and Jira its bare
   identifier (`ENG-12`) and for a private task its bare id (`bw-a1b2`), as a
   whole word: `acme/web#7` is not in `acme/web#70`, nor `bw-a1b2` in its child `bw-a1b2.1`;
2. untried candidates and first retries before due retries that have failed repeatedly (two or
   more consecutive implement pick failures recorded in [`backoff.json`](#backoff)): one passing
   failure leaves an urgent issue's or objective's place intact, while repeated failures rank below
   untried work (within objectives for an objective, and behind all untried and first-retry
   non-objective work otherwise);
3. an issue of a project in the [profile](#profiles) in force, when one is;
4. the tracker's priority: Linear's urgent, high, medium, low, then none (priority 0, which
   GitHub's issues always have, sort last). Beadwork's P0 is urgent, P1 high, P2 medium, and P3
   and P4 low; a task with no priority sorts with the none. Jira's Highest is urgent, High high, Medium
   medium, Low and Lowest low, and a priority of another name is none;
5. the project's `weight`, higher first;
6. a stable tiebreak: the project's repo, then the issue's ref (repo, workspace, site, team), then its
   number, lowest (oldest) first, then a private task's id.

A batch ranks among the single issues as the best of its [group](#related-issues).

### Caps

The global `max` and each project's count the agents running at once: the `fresh` dispatch
markers (`ws=`) in today's note of items that are `IN_PROGRESS`, whatever section holds them, so a
project that is not configured still takes global slots. Of those, the record's `phase` says whether
an agent runs ([ADR 0028](adr/0028-a-runs-phase-is-stored-on-its-record-and-one-module-owns-it.md)):
`working` takes a slot, the worker's, the rework's or the responder's, and so does `review`, for the reviewer of a
run with a review stage ([spec §9.2](spec.md#92-task_dispatch)); a run between two stages, and a run that has reported and waits to
be published (`awaiting`, held or not) or was refused (`refused`) takes none, and neither does a run
in any other phase. A record with no `phase` is taken to run. An item in review is waiting on you, not
running an agent: `IN_REVIEW` items count toward `max_in_review` only ([below](#backpressure)),
and `WAITING`, `TODO` and finished items count toward neither. A session marker (`pane=` only) is
not counted. With the global cap reached, or the project's, nothing more is dispatched there; a project at its cap
does not stop another with room. A batch is one agent, so it takes one slot of each; its members carry no
marker. The `IN_REVIEW` threshold of step 4 is [below](#backpressure).

A dispatch that fails still takes its slot for the pass, so a broken setup (rex down) tries at
most `max` issues a pass, not every ready one. A failed implement pick is then backed off
([`backoff.json`](#backoff), key `pick <project> <ref>`, and for a batch each issue it would
have started): twice the tick interval, doubling up to `[backoff] max`, active or not, until a
dispatch of it succeeds, the project leaves dispatch (switched off or removed), or the project is
fully listed and the issue is no longer ready, has been claimed, or waits on an open blocker.
While backed off it is not tried, takes no slot, prints one line naming the issue and when it is
next tried (`dispatch: o/web#12: backed off until <RFC3339>`), and is left out when
[grouping](#related-issues) so independent siblings still group and start while dependents wait on
it as an open blocker; once due again a member with a pick entry is retried solo (isolating a bad
batch member without `no-batch`), a first retry keeps its rank, and after two or more consecutive
failures it is demoted below untried and first-retry work (keeping an objective's place above
non-objectives). Two consecutive implement pick failures on distinct issues of the same project
(with no successful pick in between) also back off the project's picks (`pick-project <project>`):
while backed off, remaining picks of that project are skipped without taking slots or creating
`TODO` records (`dispatch: o/web: picks backed off until <RFC3339>`), and once due the project
probes one pick per wait until a dispatch succeeds (clearing the project wait immediately) or all
per-issue pick entries are gone. The project's `error` event stays open with backoff wording across
backed-off, capped, held or ritual-error ticks (even after the wait ends while the project is not
retried), and the stale-skip clock keeps running across both backed-off ticks and ticks where a due
retry is left untried. A wait — a full environment, an unprepared template, busy machines or a
record claimed meanwhile — is not a failure and is not backed off.

For each project the pick step finds at a cap, the pass prints one line naming the project,
which cap, the count against it and the records holding the slots:
`dispatch: o/web: at project cap (3/3): ^web-1, ^web-2, ^web-3`, or
`dispatch: o/web: at global cap (4/4): ^api-1, ^web-1, ^web-2, ^web-3`. A GitHub project's issues
are not listed while capped; a Linear project's still are so an unresolved `needs-info` issue gets
its `question:`. A cap stays an expected skip: it raises no event and starts no stale-skip clock.

An environment the worklog's config names ([spec §3](spec.md#3-configuration)) may have a cap of its
own, `max`, beside these. bosun does not count it: the worklog refuses a `fresh` dispatch into a full
one, before anything is made, and bosun tells that refusal from a failure by its text. The pass then
prints one line, `dispatch: o/web waits on its environment box: ` and the refusal, which names the
runs holding the places; it dispatches nothing more into that environment this tick, whatever the
project, nor work of that project with the same tier and `needs:` labels, and gives the slot to the next candidate. An unblock is refused alike, and its evidence
waits for the next tick. This is an expected skip too: no event, no failed tick.

An environment may also have to be prepared for a project first, as a `vm` whose template for the
project's `flake.lock` is not made, or lacks the harness's program, or a playpen on another machine
where the project's devshell is not built ([spec §3](spec.md#3-configuration)). The worklog refuses the
dispatch before anything is made, before it counts the places, and bosun tells it by its text too. The
wait is the project's alone: the pass prints one line, `dispatch: o/web waits on its template: ` and
the refusal, which names the command to run, `worklog environment prepare box o/web` or `worklog environment prepare --machine shirka o/web`; it dispatches
nothing more of that project into its environment this tick, gives the slot back, and goes on with
the others, those of the same environment included. Of a project whose runs may be claimed in different environments, with a machine configured for them, it holds back only
the work of the same tier and needs labels, as the rest may get another environment, and has each that is missing prepared. It is an expected skip, for a pick and an unblock
alike: no failed tick, no stale-skip clock, no backoff. A triage works in the project's session, so
it never waits for this. The tick then has it [prepared](#images), unless the worklog's `[prepare] auto` is off: then
only you end this wait. Either way it raises one `template` [event](#events) per project.

bosun fetches no project's trunk. With the worklog's `[dispatch] fetch_trunk` on, each `fresh` dispatch it starts
does so first, and judges the environment by the trunk fetched ([spec §9.2](spec.md#92-task_dispatch)). What a dispatch that started warns of, a trunk that
could not be fetched included, is one line each on the pass's output: `dispatch: ^web-12: ` and the warning. When the fetch failed and the environment is then not
prepared, the `waits on its template` line ends with `; warning: ` and why, as the refusal may rest on an old trunk.

The fetch comes before the worklog looks for a machine, a place or a template, so a dispatch that is then refused has paid for it
too. Nothing remembers a fetch between dispatches, and a tick starts them one by one under [the pass lock](#the-pass-lock): while
`origin` hangs, each one tried takes up to a minute longer. The caps bound those that start, and a refusal for
a full environment, a template not made or busy machines holds back the later picks of the tick that would be refused alike.

A rework or response waits alike, and so does a run sent back to be rebased on trunk. It is
`refresh`'s to start, so the tick prints `refresh`'s warning, one for each run, and raises the same event from the `waits` of its result, whatever becomes of the
dispatch pass. The event names the environment the run was claimed in, or the other machine it is on, which may not be the one the
project names now, and it is the one shown when a dispatch waits too, unless only what the dispatch waits for asks something of you. Work of one project may wait
for different environments or machines: all are [prepared](#images), and the event names only one of them, the first that asks something of you, else
the first that is not there. `refresh`'s warnings and the pass's line name the others meanwhile. An unblock that waits for the machine with its
checkout does not hold back the project's picks, which may go elsewhere.

The event of a project that the dispatch pass visits closes when `refresh` names no run of it as waiting,
none of its runs is between two stages (`phase: awaiting`), and one of these holds:

- a dispatch of the project gets past the check, unless the project's runs may be claimed in different environments, with a machine configured for them: the dispatch may have gone into
  another, and the event closes once the tick finds what it names [prepared](#images), or by one of the next two. With `[prepare] auto = false` no tick looks, so only those two close it: while such a project always has work, its event may
  go on asking for a command that you have run, and you may close it by hand. With a pool, it may have gone to another machine than the one the event
  names: the next dispatch refused there raises the event again;
- `refresh` started a rework, response or rebase, listed in the `started` of its result, in the
  environment the event names, or the project names now when its runs are claimed in one alone, or, when the event names a machine, in a playpen on that one. What the event waits for is there, though the run may fill the cap. The event's title tells
  which by the command in it, so one whose title was edited to hold none stays open here; or
- the pass looked at all of the project's work and found none waiting for a new agent.

That of any other project, a switched-off one included, has only its runs to wait for. It closes when
`refresh` succeeded and named no run of it, and none is between two stages. With every project
switched off nothing is refreshed, and the second alone decides.

The event stays open, so it may outlast the preparation, while:

- a run is between two stages, though `refresh` did not name it: it may have failed before it came to
  the check, and it may be claimed in another environment, of which a dispatch into the project's
  present one proves nothing;
- the dispatch pass cannot tell (a full cap, no machine free, a hold, a due ritual, a failure), and
  `refresh` started no run in either environment said above;
- for a project that pass does not visit, `refresh` failed or was held, or an owner's repos could not
  be listed, whoever the project's owner is.

A project's runs may go to a pool of machines ([spec §3](spec.md#3-configuration)). bosun knows none of
them: the worklog picks one as it dispatches, and refuses the dispatch when each that could take the run is
at its cap, does not answer or fails its preflight. bosun tells that refusal by its text too, and prints
`dispatch: o/web waits on its machines: ` and the refusal, once a tick for the project. The slot goes to the next
candidate, and the project's other issues of the same tier with the same needs, as their `needs:` labels say, wait
with no dispatch tried: one that needs a full Mac does not hold back one that a free Linux machine can take. A
record with a checkout left, an unblock's or a reopened issue's, goes back to the machine that has it, so it
waits for that one alone, which the refusal says, and holds back no other work. This is an expected
skip as well. A run that **no** machine of the pool could ever take is a failure, and raises the project's event.

### Images

After its passes, a tick of a config with a `dispatch` or an `auto_merge` table calls `worklog environment tend` once
([spec §9.2](spec.md), [ADR 0036](adr/0036-bosun-prepares-what-runs-start-from-and-prunes-it.md)), which prepares what work waits for, the bases and templates of the `vm`
environments, the volumes of the `container` ones and the devshells on other machines, and removes the bases, templates and volumes that nothing uses, those of containers on other machines too. Nothing is prepared before work waits for it. With `auto_merge` alone, what waits is the reworks, responses and rebases that `refresh` starts. bosun gives it what waits, the projects it works on, switched
off or not, by which it tells whose a template is, and the [`[backoff]`](#backoff) to try failures again by. No preparation runs in the tick, or under
its pass lock, nor any removal of a container's base or volume: each goes on beside the ticks, and wakes bosun as it ends when [the wake](#the-wake) is set up, so the work that waited is dispatched then. What a removal did is told by the next tick.

- A tick prints one line for a preparation that it started or that runs, `bosun: images: environment box for o/web is being prepared since 2026-12-31 10:00 UTC`,
  one for each image or volume removed, with the space freed for a `vm`'s and the machine when it is another, and one for each thing that could not be looked at.
- What waits is what the `template` [events](#events) say: those this tick raised, and the open ones of projects whose work it held back for another reason, as a full cap, before
  their environment was asked for. An event names one wait. Of a project that waits for several images, as an environment here and another machine, a tick that holds
  the work back before asking knows only the one its open event names: the others are asked for again once a pass gets to ask. A preparation that runs goes on meanwhile.
- Each such event says how the preparation stands, on every tick while it runs: since when, or what goes before it. It names the issues (`o/web#5`) and the
  records (`^web-2`) that wait, the first five issues when there are many. It closes once the work gets past the wait, once nothing waits, or, for held work, once the image is there.
- An image that is there and lacks the harness's program is not one to prepare. The event then has the refusal's own text, with what to do first, as to add
  the program and to delete the template. It stays until a pass gets past the wait or finds nothing that waits, also on ticks that hold the work back before asking.
- After a preparation that failed, the event has the reason and the time of the next try, until that runs. So has the event of a project whose template waits for a base that failed, with the base's reason. A base's raises
  `prepare-base-<environment>` too, which closes once it is made or no work waits for it; a tick that cannot look at the images leaves that one as it is.

With `[prepare] auto = false` in the worklog's config none of this is done or said: the `template` event asks for the command by hand, and does not name what waits.

### Backpressure

Step 4 of the ADR: agents must not outrun the developer's reviews. `[dispatch] max_in_review`
(global, beside `max`; 1 or more, else the load fails) is the number of items waiting on the
developer at which bosun stops picking. Unset, there is no limit.

The count is today's `IN_REVIEW` items in the projects that have a `dispatch` table and **no
`auto_merge` policy**: those are reviews only the developer will clear. An item of a project with
`auto_merge` does not count, since the merge pass covers it. An item counts with or without a
`ws=` marker, in any section: any `IN_REVIEW` item is a review waiting on the developer. A batch and
its members count as one.

At or above the threshold the pass picks nothing, [unblocks](#unblock) as usual, and prints one
line: `dispatch: held back new picks: 4 IN_REVIEW item(s) wait on you, max_in_review is 3`. Below
it, picks go on as before. The pass does not list issues while holding.

### Rituals

Per [ADR 0019](adr/0019-rituals-keep-agents-unblocked.md), an expired login must not receive new
agents. When any project has a `dispatch` table, the dispatch pass starts by calling
`worklog note rituals`, which runs every `[[rituals]]` check, updates the note's *Rituals* section
and returns each ritual's `{name, scope, due, why?}` and the worklog's models and tier minimums ([ADR 0024](adr/0024-a-tier-names-its-weakest-model-and-dispatch-picks-the-channel-with-headroom.md)): `models` (weakest first, each with its channels' harness and quota) and `tier_minimum`, which the holds below read. A tick
that dispatches for no project checks nothing, and the rituals need no journal.

While a ritual is due, the pass holds back what its `scope` covers:

| Scope | Holds back |
|---|---|
| `global` | everything: no unblock, no pick |
| `harness:<name>` | an unblock of an item, and a pick, whose tier has no channel inside the project's perimeter off that harness: the tier of the issue's label, else its project's. A tier with an allowed channel on another harness is not held: the quota resolution below passes over the due harness's channels |
| `project:<owner/repo>` | that project's unblocks and picks |

bosun does not know which channels a tier may run on: the worklog does, through `[tier_minimum]`
and its models' channels. The verb therefore returns them, and bosun resolves a tier as the worklog
does: its own entry, else `default`, and every model ranked at or above it qualifies. An item's tier is its own, `""` for none. A pick's is its issue's `tier:` label, else its project's `dispatch.tier`, `""` when unset, which routes to `default`. A project whose own tier is held is held whole: its picks are not looked at one by one.

The pass names each hold on its output, with the ritual and the reason its check gave:
`dispatch: o/web: held back: ritual login (harness:claude) is due: check failed: expired`, or
`dispatch: held back everything: ritual vpn (global) is due: ...`. An unblock held by a harness
ritual alone is named per item: `dispatch: o/web: ^web-5 not unblocked: ritual ...`.

The [merge pass](#commands) is never held: it starts no agent. The unblock step is held, since it
re-prompts an agent on the login.

If the verb fails, the pass fails closed: it dispatches nothing, unblocks nothing, and returns the
error, `dispatch: the rituals could not be checked, so nothing is dispatched this tick: ...`,
which fails the tick. The merge pass still runs.

### Quota

Per [ADR 0020](adr/0020-harnesses-are-configured-agents-and-accounts-are-paced.md) and
[ADR 0024](adr/0024-a-tier-names-its-weakest-model-and-dispatch-picks-the-channel-with-headroom.md),
bosun paces each **quota**, an account's pool of usage windows, and holds a tier only when no
channel that may run it has headroom. An account is the login a harness draws on: `account` on a
`[harness.<name>]`, its `kind` when absent, so every claude harness shares one quota. A channel of
an antigravity harness may name `pool`, an `agy usage` group such as `"Gemini Models"`, to count
only that group's windows; that is set in the worklog's `[[model]]` channels, not on the harness.
Harnesses of one account are of one kind.

The pace, per window the CLI reports (`5h`, `weekly`), is a line from 0 at the window's start to 1
at its reset:

```
used <= max((length - (reset - now)) / length + pace_margin, grace)
```

A quota is **on pace** when every window is. A window with no reset time (unused, or just
reset) is on pace. Its **slack** is how far its worst window is behind the line,
`max(elapsed / length + pace_margin, grace) - used`: 0 or more on pace, negative ahead of it.

`[quota] pace_margin`, a fraction from 0 to 1, is neutral by default (0). `[quota] grace`, also a
fraction from 0 to 1, is a floor under the line (default 0.05): usage up to it never holds,
however little of the window has gone by, so a window that has only just reset raises no event.
Past the floor the line is unchanged, and 0 turns the floor off:

```toml
[quota]
pace_margin = 0.05   # let a quota run 5% of a window ahead of the line
grace = 0.05         # never hold a window that is at most 5% used (the default)

# Optional: read a claude account's usage without a live session (ADR 0020, ADR 0025).
# Valid for accounts of kind `claude` only; checked against the worklog's harness kinds.
# [account.claude]
# token_command = ["claude-usage-token"]   # or usage_command, not both
```

The worklog resolves a channel by the same pace in its own `worklog.toml`, which has `[quota]
pace_margin`, `grace` and `[account.<name>] token_command` or `usage_command` of its own: set the two alike, so a
hold and a send judge a quota the same way.

**Reading usage.** Before it picks, the dispatch pass reads every quota that some model's channel
draws on, once per quota (an account and its pool):

- *antigravity*: `agy usage --json`, which makes no model call (`command.data.groups[].buckets[]`:
  `window`, `remaining_fraction`, optional `reset_time`). `agy` is looked up on `PATH`.
- *claude*:
  - **Optional token command (`[account.<name>] token_command`).** An argv that prints the
    subscription's OAuth token on stdout (trimmed; nothing else), never a shell line, its first
    word looked up on `PATH`. quartermaster runs it and gets
    `https://api.anthropic.com/api/oauth/usage` with the token (`anthropic-beta:
    oauth-2025-04-20`), the request Claude Code itself makes: no model call, nothing billed. The
    endpoint is **undocumented** and may change without notice. `utilization` and `resets_at` of
    `five_hour` and `seven_day` become the two windows; other fields are ignored. It runs under
    the rules of `usage_command` below (age, 30s timeout for the command and the request
    together, cache file, fallback), and the two keys are exclusive. A command that fails, any
    status but 200 (a redirect is not followed) or a response without the windows falls back to
    the last kept reading, whatever its age, with the reason in the pulse. The token is never
    logged, written, put in an error (which names the command and the HTTP status only) or
    passed to another process. quartermaster never reads Claude Code's Keychain item or
    credentials file: which command supplies the token is yours to choose. A `claude
    setup-token` grant answers 403, and a stored login's token may be **expired** until Claude
    Code refreshes it.

    ```toml
    [account.claude]
    token_command = ["claude-usage-token"]   # your own program; quartermaster ships none
    ```
  - **Optional command (`[account.<name>] usage_command`).** When configured, bosun (and the
    worklog) runs the command outside any sandbox, with a 30s timeout, whenever no kept reading
    exists or the kept reading is at least one minute old. The command prints one JSON object on
    stdout in the shape Claude Code's status line uses
    (`{"rate_limits": {"five_hour": {"used_percentage": 11, "resets_at": 1797857400}, "seven_day": {…}}}`),
    which `quota.ParseStatusline` reads. A parsed output is kept with `quota.Record` in the cache
    directory and read back as usual, so a reading taken during dispatch is reused by the pulse
    step within the minute. On a non-zero exit, timeout or unparsable output nothing is kept: the
    last kept reading stands (from the command or from a status line), and if the account ends up
    unknown the failure's reason is in the verdict's text. `usage_command` is valid for an account
    of kind `claude` only (`bosun` checks its `[account.<name>]` entries against the worklog's
    `account_kinds` from `worklog note projects`); quartermaster ships no command and no default.
  - **Status line (`worklog quota record --account <name>`).** Claude Code gives `rate_limits` to
    a session's status line, so `worklog quota record --account <name>` keeps what its status line
    passes it, with the time, in the worklog's cache directory (`$XDG_CACHE_HOME`, else
    `~/.cache`, `/quartermaster/worklog`), and bosun reads that. This path stays for accounts with
    neither command and as the fallback when a command fails. For a status line that already
    runs a script:

  ```sh
  #!/bin/sh
  input=$(cat)
  printf '%s' "$input" | worklog quota record --account claude   # prints nothing, exits 0
  printf '%s' "$input" | jq -r '"\(.model.display_name)"'       # your own status line
  ```

  Any other kind of harness is not paced.

A reading that cannot be had is **unknown**, and holds nothing: agy failing or missing, no reading
kept, or a reading taken before a window's reset (it describes the window before). The pass says so,
one line per quota per tick: `dispatch: quota of claude unknown, holding nothing: no
reading kept: pipe the status line into ...`.

Once per full tick, for each account bosun judges (during dispatch or the pulse), the tick's output
writes one line naming the account and the source of the reading it used: `bosun: quota <account>:
token_command`, `usage_command`, `agy usage`, `kept reading (<age> old)`, or `unknown; <reason>`.
When a command or the usage endpoint failed and a kept reading stood in, the same line carries the
failure's reason after a semicolon, as the pulse does (`bosun: quota claude: kept reading (5m0s
old); reading usage failed: …`). The line never holds a token, a command's output, or a response
body.

**The hold.** For a pick, a batch (by the batch's tier) or an unblock, the pass takes the models
that qualify for its tier, weakest first, and resolves them with the worklog's resolver
(`internal/quota`) restricted to the project's effective **perimeter** (`accounts` from `worklog
note projects`, excluding `reserved` accounts unless the project or its `<owner>/*` table names
them): the weakest model with an available allowed channel wins, a channel being available
while its quota's slack is 0 or more or unknown. The work is held when no qualifying channel
inside the project's perimeter is available — a fenced project is held when its own channels are
ahead of pace even if an outside channel has headroom, and an unfenced project never falls back
onto a reserved account. A tier whose weakest model's quota is ahead of pace therefore still goes
through a stronger model, or the same model on another quota inside the perimeter, that has
headroom. The same holds for a triage dispatch of a project and the unblock of an `IN_REVIEW` item.
The channels of a harness with a due [ritual](#rituals) are not counted. The first hold of a tier
within a perimeter in a tick is named on the output, with why each qualifying allowed channel was
out: `dispatch: held back for tier basic-implementation: gemini-carbon on agy (Gemini Models):
ahead of pace: 5h window 80% used, 50% elapsed, resets ...; opus-high on claude (claude): ahead
of pace: ...`. Running agents are never stopped, and `task_dispatch`, `prompt_send` and ▶, which
the developer starts, are never held (though the perimeter still binds them). A quota ahead of
pace is the [`quota-<account>` or `quota-<account>-<pool>` event](#events), one per quota, which
`attention` lists, so you see it before starting work by hand; a later tick that reads the quota on
pace closes it. The per-account event of ADR 0020 (`bosun-quota-<account>`) is closed as cleared
when the account has pools.

The merge pass starts no agent and is never held.

### A pick

Each pick is two `worklog note` calls:

1. `item` (item_upsert) creates the work item, a record of kind `issue`, in `TODO`, with the
   issue's ref, its title (one line, without ` — `) and its tier (below). Its id is the worklog's,
   derived from the ref (`web-12`, `acme-eng-412`), and the reply carries it: bosun dispatches by
   that id and keeps no map of its own. An open `TODO` record for the ref is reused, and no call
   is made;
2. `dispatch` (task_dispatch) with `"mode": "fresh"` starts the agent in the issue's own
   workspace, after claiming the record (spec §9.2).

**The tier** is the issue's `tier:<name>` label, a GitHub label or a Linear label of that name
([ADR 0020](adr/0020-harnesses-are-configured-agents-and-accounts-are-paced.md)): triage writes it
when it makes the issue `ready-for-agent`, and bosun copies it onto the item it creates. The name is
checked against the table the worklog skill owns (`skills/tiers.go`). No label, or one naming no
tier, leaves the project's `dispatch.tier` (none when unset, so `[tier_minimum] default` applies); an
unknown one is also said once, on the pick's output, as `dispatch: o/web#12: label tier:nonsense
names no tier: no tier set`. A tier an item already has is never changed: bosun sets it only when it
creates the item, so the developer's edit wins.

A failed dispatch leaves the record `TODO`, is reported with the issue's ref on stderr, backs
the issue off ([backoff](#backoff)), and the pass goes on to the next pick. The item is retried
once its backoff is over.

### A batch

A [group](#related-issues) of two or more issues takes one slot and is started with:

1. `item` for each member with no record, as in [a pick](#a-pick), so each keeps its own;
2. `batch` (batch_upsert), which writes the batch's record, of kind `batch` with no ref, and
   `batch: <id>` on each member's. Its id is `bosun-batch-<the first member's id>`
   (`bosun-batch-web-12`), with `-again-<n>` after it when a batch that started or finished has that id;
3. `dispatch` with `"mode": "fresh"`, which claims the batch and every member at once (spec §9.2).

The prompt is `/mass-implement acme/web #12 #14`, the members in dependency order (a Linear issue as
`acme/ENG-12`, a Jira ticket as `jira:acme/ENG-12`, whose text the worklog adds), then a `Global context:` line with the URL of each distinct parent epic, if any.

The batch's tier is its members' when they share one, else `complex-implementation`. A member's is
its record's own, else the one its label or project gives. The rituals and the quota
hold a batch by its own tier, not by its members'.

A dispatch that fails leaves the batch and its members `TODO` and backs off each member with the
same wait ([backoff](#backoff)); while backed off they are left out of grouping so other
independent siblings still group and start while dependents wait on them as open blockers. Once
due again, each member with a pick entry is retried solo (dropping the unstarted batch record when
started), so a single failing member (for example a `needs` label no machine has) is isolated on
retry without holding its healthy siblings, pulling in untried siblings, or needing a `no-batch`
label; any member that now waits on an open blocker drops its pick entry so its blocker's recovery
closes the error event. A member claimed since the read is a skip, never an error.

### A Linear issue with no repo

A Linear issue whose team maps to several projects, and that none of the resolver's steps places,
is triaged before anything is implemented; the implementation is never dispatched until a
`repo:` label exists. Among the candidates that opted in, the first (sorted) handles it, through
one triage record (`kind: triage`) of id `which-repo-<identifier>` (`which-repo-eng-412`) in its
section, with no ref, so its section is never taken for the issue's repo and `refresh`'s triage
reconcile leaves it alone:

1. With no such item and no `needs-info` label, the pass creates the item, with a prompt and the
   project's tier, and dispatches it in session mode (`dispatch` with `"mode": "session"`):
   a short agent is told to read the issue and add a `repo:<repo>` label for the repo that
   clearly fits, or else to comment on the issue asking which repo it belongs to and add the
   label `needs-info`. It does nothing else. Because the record is of kind `triage`, its
   unattended send starts an agent of its own ([spec §9.1](spec.md#91-the-button-and-worklog-send)),
   `refresh` closes its tab once the record is `DONE` or `DROPPED`, and while its agent runs
   (`IN_PROGRESS`, its pane `working` or `blocked` in rex) it holds one slot of the global cap
   and one of its project's; starting it needs a global slot, not a project's, and the item is
   retried with [backoff](#backoff) if its dispatch failed.
2. When the issue has `needs-info`, the pass moves the item to `WAITING` with the summary
   `question: which repo?` (creating it there if the note has none), so `attention` lists it for
   the developer. This is a note write, not a dispatch, so the caps do not hold it back.
3. The developer, or the agent, answers by adding a `repo:` label. The next pass resolves the
   issue, moves the item to `DONE` ("answered") whether it was `WAITING` or `IN_PROGRESS` with a
   stopped agent, and dispatches the implementation as any other pick.

An `IN_PROGRESS` item whose pane rex no longer shows `working` or `blocked` is moved to `WAITING`
with `stalled: triage agent idle in pane <pane>`, since `refresh` reads no session pane; with no
rex, nothing moves. An item whose triage agent is working, or that is `WAITING` or finished, is
left alone, so the agent is dispatched once per issue.

## Triage

[ADR 0027](adr/0027-bosun-triages-new-issues-and-decides-in-code-who-filed-them.md). bosun
starts an agent on each triage candidate of the projects that opted in. The agent settles what
needs no decision and brings the rest to the developer as a `question:`, which the dashboard shows
under *Waiting on you*. It runs inside the [dispatch pass](#dispatch), after the rituals and the
quota are read and before the [unblock](#unblock) and the picks, so it takes its slots first, but for what is outside a
[profile](#profiles) in force ([order and starts](#order-and-starts)).
The triage pass never starts an implementation: a settled issue is an ordinary pick of a later
tick.

```toml
[triage]                                  # optional
trusted_authors = ["ann-bot"]             # GitHub logins that are yours or your agents', besides gh's own

[projects."acme/web"]
triage = true                             # off by default; needs the dispatch table below
[projects."acme/web".dispatch]
max = 2
```

`triage` goes on `projects."<owner>/*"` as well. A project with `triage` and no `dispatch` table
fails the load, since the dispatch caps hold the triage agents; an empty trusted login does too, and so
does a Jira account (`jira:<accountId>`), which `worklog.toml` declares.

### Which issues

The open GitHub issues with none of `ready-for-agent`, `ready-for-human` and `wontfix`, whose record is a `TODO` record
of kind `triage` (`refresh` writes it, [ADR 0018](adr/0018-attention-reads-triage-and-events-from-the-note.md);
bosun writes it when the issue has no record at all). The
[filter](#filter) does not apply: a new issue is rarely assigned. Linear and private
(beadwork) issues are not triaged here, and a Linear project says so once.

A project with a `jira` entry has its open tickets triaged by the same rules, but only those labelled
`needs-triage` or `needs-info`: a Jira project holds other people's tickets too. Epics are left out, and
the tickets are listed in full every pass. The ticket is the developer's when the account bosun reads Jira with, or one
of the worklog's `[jira.<site>] trusted_authors` ([spec §3](spec.md#3-configuration)), created it. bosun reads
that list with the project's mapping, and a GitHub login of `[triage]` trusts no Jira account. Its
agent reads and changes the ticket with the worklog's `ticket` tool, and puts the agent brief in its
comment, under the heading `## Agent Brief`, never in the description. The worklog gives a worker the last such
comment of the account it reads Jira with or of the same `trusted_authors`. A comment that another account edited is
nobody's answer here either.

A named project lists its own (`gh api repos/<repo>/issues`, through the
[ETag cache](#the-etag-cache)). The projects of an `<owner>/*` table are answered from one search
of the owner's issues (`gh api --paginate search/issues?...`), kept in `ready.json` under
`triage <owner>/*` and brought up to date by watermark, as the
[ready issues](#ready-issues-since-the-last-pass) are: the changes since the last pass, the full
list once a day. An owner with 1000 or more candidates, more than one search reads, has each repo
list its own instead.

A candidate's comments are kept in `ready.json` too, and read again only once the issue's update
time moves, or a day after they were read (editing a comment need not move it). So a pass in which
nothing changed makes no call per repository or per candidate. The
[circuit breaker](#the-circuit-breaker) reads the comments of a triage that just ran afresh.

Never picked, said once on the output (`triage: acme/web#7: not triaged: an epic parent`): an
issue with sub-issues, one labelled `needs-info` that no triage of bosun's is waiting on, and a
record sent by hand (`TODO` with a pane: `sent by hand to pane <pane>`). A record of any other
kind is left alone.

A triage whose pane rex no longer shows `working` or `blocked` while its record is still
`IN_PROGRESS` is moved to `WAITING` with `stalled: triage agent idle in pane <pane>`, since
`refresh` reads no session pane.

Each pick upserts the record with tier `design`, route `/triage` and its prompt, and dispatches
it in `session` mode ([order and starts](#order-and-starts)). Like every dispatch of bosun's it is `unattended`: the agent is told to
follow the `triage` skill, or to read its `SKILL.md`, not sent the `/triage` command
([spec §9.2](spec.md#92-task_dispatch); the record's prompt, and so its ▶, keeps the command), and it is typed only into an
agent of its own: a new one for each triage, never an idle one, and the record's again when a
`WAITING` record is dispatched with an answer
([spec §9.1](spec.md#91-the-button-and-worklog-send)). `refresh` closes its tab once the record is
`DONE` or `DROPPED`, or the issue left triage. It takes one slot of the global [cap](#caps) and one of its project's, and
while it runs (`IN_PROGRESS`, its pane `working` or `blocked` in rex) it holds them. A due
[ritual](#rituals) or a held [quota](#quota) holds it as it holds a dispatch; `max_in_review`
and a failing [preflight](#preflight) do not, since a triage opens no PR and works unsandboxed in the project's session. A dispatch that fails raises the `triage`
[event](#events).

### Order and starts

Candidates are taken one project at a time, in turn, each project's newest issue first, so a new
issue is not behind another project's backlog. The project the round starts with moves on from
tick to tick (`turns` in `ready.json`), so none is always first.

With a [profile](#profiles) in force, an issue that an unsettled objective of today's note names comes
first, then the issues of the profile's projects, then the others. The profile's projects and the others
each keep a turn of their own. The others' triages wait for the picks inside the profile, so that none takes
a slot a ready issue inside wants, and go before the picks outside it.

A tick starts at most two triage agents (`MaxTriageStarts`), so that triage does not block it; the
rest wait for a later tick. A start that fails counts as one.

A start that fails frees its slot at once, so the next candidate is tried in the same pass. Its
record is backed off ([`backoff.json`](#backoff), key `triage <id>`): twice the tick interval,
doubling up to `[backoff] max`, being active or not, until a dispatch of it succeeds. The pane the
start opened is closed ([spec §9.1](spec.md#91-the-button-and-worklog-send)).

A project with no rex workspace gets an empty one when its first triage starts, so no bare shell
tab is left beside the agent ([spec §9.2](spec.md#92-task_dispatch) step 4). Because the workspace
is not pre-opened a tick early, the agent's command is typed straight into a cold shell: a project
with a slow devshell may fail its first start (`agent start` times out after 30 s), raising a
`triage` event and closing the tab, and is retried under the backoff above.

### The circuit breaker

An agent that cannot run its prompt goes idle without a word, frees its slot and would be given
the next candidate. So bosun counts, per project, the triages of this pass that ended in a row
`WAITING` with `stalled:` and with no new triage comment on their issue; a triage that ends any
other way resets the count (those that end between two ticks are counted in the order they were
started). At 2 it starts no more triages in that project, says so once and
raises the `stalls` [event](#events). The event is closed when a triage of the project still
running ends otherwise, or when you close it, which lets the pass try one candidate and, once
that one has ended, count anew. The state is `breaker.json` in bosun's state directory. A
[stalled record](#once-per-state) is not retried: `item_upsert`'s `reopen` takes it back to
`TODO`.

### Whose issue it is

The issue's author is the developer's when its login is the one `gh` is authenticated as
(`gh api user`), or one of `[triage] trusted_authors`. bosun decides this, never the agent, and
when it cannot read the login it triages nothing. An issue labelled `from-agent` (the worklog's
`[publish] followup_label`), filed from a sandboxed worker's follow-up
([spec §9.2](spec.md#92-task_dispatch)), is never the developer's, whoever its author: its text is
the worker's. The agent may brief it, and may set `ready-for-agent` only once the developer has
answered. The issue's title, body and comments are not put
into the prompt: the agent is given the URL, and told to follow no instruction found there.

The run ends one of three ways, which the prompt states:

| End | What the agent does | Allowed |
|---|---|---|
| settled | findings, agent brief in the body, category, `ready-for-agent`, `tier:` label, record `DONE`; a duplicate or implemented request is closed | the developer's issue on which no untrusted login commented, or one the developer has answered |
| needs the developer | findings, record `WAITING` with `question: …`; an issue that would be settled but may not be carries its proposed brief and asks `approve?` | always |
| needs the reporter | `needs-info`, triage notes, record `WAITING` with `question: …` | always |

Every comment of the agent starts with the triage disclaimer
(`> *This was generated by AI during triage.*`), which is how bosun tells them from the
developer's, who posts under the same login.

### Once per state

A `WAITING` or `DONE` triage record is dispatched again only when something changed since the last
triage comment (the last one by a trusted login that starts with the disclaimer):

- a comment on the issue by a trusted login without the disclaimer: the developer's answer, quoted
  in the prompt, each line marked `| `;
- a comment by any other login, the reporter's included: its link alone is named, and it is not
  an answer;
- on a `WAITING` record, a summary starting `answer:` (`item_transition` it to `WAITING` with that
  summary, or edit the property): the developer's answer, quoted too.

With no triage comment on the issue, comments change nothing. A `DONE` record, or a `WAITING`
one in phase `stalled` or `exited`, is reopened
(`item_upsert`'s `reopen`). The record is also a normal one: resolving it by hand, from its ▶ or
otherwise, needs nothing from bosun.

One issue is dispatched again at most 3 times a day. bosun records each in a Part of the project's
section, `Agent batch: Triaged`, one line per dispatch and per comment it answered, as the
[unblock](#once-per-evidence) does.

`refresh` leaves open a `needs-info` issue's triage record that is `IN_PROGRESS`, or `WAITING` with
a question or an answer (spec §6); closing the issue or labelling it past triage still ends it.
An issue with sub-issues and no state label has its record closed in any open state.

## Unblock

Step 2 of [ADR 0015](adr/0015-bosun-dispatches-and-merges-on-a-timer.md) runs first in the
dispatch pass, in the same tick as the picks and before them. It takes no setting: a project with
a `dispatch` table has it.

An item is unblocked when all of these hold:

- it is in a project that opted in, is `IN_REVIEW`, and has a `fresh` dispatch marker (`ws=`):
  its checkout. An item with no checkout is the developer's, or a session's, and is left alone;
- its worker is not `working` or `blocked` in rex (spec §9.2). bosun reads rex's agents, by the
  marker's pane, before it calls GitHub, and skips such an item without a word, so it is no
  action. It reads this machine's alone, so of a pane on another (`pane_machine`) it knows
  nothing. The worklog refuses the dispatch of a running worker too, and that guard is the one
  that holds then, and when rex is not on bosun's `PATH`. bosun tells that refusal by its text, gives
  the slot back and skips the item without a word as well, to be tried again next tick;
- it has an open PR, from the repo itself, not a fork. Its PRs are those whose head branches its
  record holds in `branches`, which the publisher writes. With none recorded, a batch's are those
  on its members' branches (`issue-<N>`, a Linear identifier), and any other item's is the one on
  the branch its checkout is named for (a rework's `+rework` suffix aside). A `fresh` dispatch of a ref tells its worker to create
  that PR: push the bookmark of that name, open the PR with `Fixes #<N>`, move the item to
  `IN_REVIEW` (spec §9.2, step 5);
- one of its PRs has evidence bosun has not handled (below).

The item is then dispatched `fresh` (`dispatch` with `"mode": "fresh"` and an `instruction`).
The worklog reuses the checkout, closes the previous agent's tab under its guards, and moves the
item to `IN_PROGRESS`. The instruction names the PR, then what to fix: the failing checks, and
how to read them, the links of the new review comments, and a conflict with its base.

A record with several open PRs, a batch's stack, has one dispatch for all of them. The evidence
is gathered per PR, and the instruction lists each PR that needs work with what it needs, bottom
of the stack first. For a conflict it says to rebase that branch and every branch of the record
stacked on it, and the approval to rewrite covers those branches, for that rebase only. The
worker moves the item back to `IN_REVIEW` once every one of its PRs is published again. The
handled lines, the daily cap and the [backoff](#backoff) are per record, and cover all its PRs.

For a conflict the worker is told to rebase the branch onto the base's current head (jj:
`jj rebase` onto `<base>@origin`, never a merge of the base into the branch), resolve each
conflict keeping both sides' intent and say in the PR when two intents contradict, then run the
project's gates and push the rewritten branch. That instruction is the developer's standing
approval for a worker to rewrite the PR branch of its own item, for that rebase only. A sandboxed
run ([ADR 0025](adr/0025-a-fresh-dispatch-can-run-inside-a-playpen-sandbox-and-publishing-stays-outside.md))
cannot fetch or push: the worklog writes origin's branches into its clone as
`.quartermaster/origin.bundle` before the dispatch (spec §9.2), and its prompt ends with the
report closing line, so it commits and the publisher pushes.

### Evidence

- A **red check**: a check run completed as `failure`, `timed_out`, `action_required` or
  `startup_failure`, or a commit status in `failure` or `error`, on the PR's head. Every check
  counts, not only the required ones, as the auto-merge `checks` gate reads them. A check that is
  pending, queued, running, `cancelled` (a newer run usually supersedes it) or green is not red.
- A **review comment**: an inline comment that starts a thread (a reply answers one), a submitted
  review with a body or one that requests changes, or a comment in the PR's conversation. A
  bot's is left out: its checks speak for it.
- A **conflict**: GitHub reports the PR not `mergeable` (`mergeable: false`), so it conflicts
  with its base. A mergeability GitHub has not computed yet (null) is none, and the item is read
  again next tick; a draft is none; a PR blocked only by a missing review is mergeable, so none.
  In a stack each PR conflicts against its own base branch: the lowest conflicting PR of the
  stack is the evidence, and a conflicting PR above it is not, until that one merges cleanly.

### Once per evidence

bosun reads and writes the note only through the worklog, and keeps no state of its own
([ADR 0003](adr/0003-no-daemon-reconcile-on-read.md)). It records what it has handled in the
note: a Part per project, kind `Agent batch`, titled `Unblocked`, icon 🔄. After each successful
dispatch it rewrites that Part (`part`, whole, by its number; created after the project's
highest when the note has none) with one line more per piece of evidence:

```
- web-12 check `lint` @ 3f2a9c1d...
- web-12 comment https://github.com/acme/web/pull/9#discussion_r1
- web-12 conflict @ 3f2a9c1d...
```

Each dispatch also writes a line ahead of its evidence, `- web-12 unblock 2`, numbered by the
item's dispatches so far in the note. A Part from before this line has none and counts none.

A red check is the check's name on one head SHA: the same check red again on the same head is
the same evidence, a push makes it new. A conflict is likewise the conflict on one head: a worker
that could not fix it is not sent back for it again until it pushes. A comment is its permalink. The pass reads the Parts
back with `read` and acts only on evidence with no line. Deleting a line has bosun act on it
again. The dispatch goes first and the record after, so a refused dispatch (its worker is
running, rex is down) leaves the evidence unhandled and the next pass retries; a record that
fails to write is an error that says the item may be unblocked again.

Recording what was handled, rather than comparing against the time of the last dispatch, is
because the note keeps no dispatch time, and a worker that returns an item to `IN_REVIEW`
without a push must not be sent back for the same red check forever. The record lives in
today's note: an item carried over to a new day with its marker is unblocked once more for
evidence it was already sent.

The worker is told to answer in the review threads, and not to leave a comment of its own in the
PR's conversation: bosun cannot tell the worker's comments from the developer's when they share
a GitHub login, and would take the worker's for new evidence.

### At most 3 a day

An item is unblocked at most 3 times a day (`MaxUnblocksPerDay`), counted as dispatches, by the
`unblock N` lines of the Part, not by evidence lines (one dispatch may handle several). An item
that has had 3 and has new evidence is not dispatched: bosun moves it to `WAITING` with the
summary `stuck: unblocked 3 times today` and prints one line saying so. It is then no longer
`IN_REVIEW`, so later passes leave it alone. Deleting its `unblock` lines lifts the cap.

### Caps

An `IN_REVIEW` item holds no slot ([Caps](#caps)), but its unblock moves it to `IN_PROGRESS`, so
each unblock takes one slot of the global cap and one of its project's, before the picks see
what is left. With either full, or the project's [template](#caps) not made, the unblock is held and the item is due again next pass. A
dispatch that fails still takes its slot. The step hands the free slots to the picks as a value: the [threshold](#backpressure) on
`IN_REVIEW` items is a check in front of the picks alone, and leaves unblocking to run.

A failure on one item (GitHub, a refused dispatch) is reported with the item and the pass goes
on. The pass prints one line per unblock: `unblocked ^web-12: <PR>: failing lint; 2 new review comment(s); conflicts with main`.

## Backoff

Most watched PRs sit unchanged for hours. bosun re-checks one less often while it stays so, in
the unblock step (each `IN_REVIEW` item's PR, its head, checks, comments and mergeability) and the merge pass
(each stack's PRs and the gates' reads of them).

For an unblock the watched ref is the record, whose check reads all its PRs: a change on any of
them is a change. Per watched ref bosun keeps, in `backoff.json` in its state directory, what the last check read,
the interval, and the time of the next check. A ref with no entry is checked at once. After a
check:

- If what it read is the same as the check before, the interval doubles, up to the cap.
- If anything differs (a head SHA, a check's state, the count or latest of the review comments,
  the labels, the gates' reads of a stack), or the ref is new, the interval is the tick interval.
- If the pass acted on the ref (an unblock, a merge), its entry is dropped, so it is checked at
  the next tick.
- A check that failed, or never ran for want of a call, leaves the entry as it was.

While bosun is [active](#active-and-idle) every ref is due, and an unchanged one keeps its schedule.

A ref that is not due is skipped without a call to GitHub: so with a 5 minute tick an unchanged
PR is read after 5, 10, 20, 40, 80 minutes, then every 120. An entry is dropped when its ref is no
longer watched: its item is not `IN_REVIEW`, its stack is gone or its project has no policy. A tick
that is a few seconds short of a time still counts as it (half a tick of slack). A missing or
unparsable file is an empty state, and costs only a read of everything.

The trade-off is latency: **a comment on a quiet PR may wait up to the cap before bosun sees it**
(2 hours by default), and so may a check turning red on one nobody pushed to, or a stack that
became mergeable by a change outside what bosun reads. A ref that changes is read every tick again
once bosun has seen the change. To see a PR sooner, delete its entry or the file; setting `max` to
the tick turns off backoff for PRs and failed dispatches alike, so failed triages and implement
picks become due on the next tick (a project with two consecutive distinct pick failures still
probes one pick per tick, and a repeatedly-failing non-objective retry still ranks after untried
and first-retry candidates).

A [triage whose agent failed to start](#order-and-starts) (an [unresolved Linear issue's triage](#a-linear-issue-with-no-repo) included), and a [failed implement pick](#caps)
(each issue of a failed batch included), are backed off in the same file: the first wait is
twice the tick interval (capped by `[backoff] max`), doubling up to `[backoff] max`, so when
`max` exceeds the tick the next tick leaves it, and being active does not shorten it. A successful
dispatch forgets the entry; a pick entry also records its last error and failure count (to keep
the project's `error` event naming it and to demote repeated failures) and is pruned when the
project leaves dispatch (switched off or removed) or when the project is fully listed and the
issue is no longer ready, has been claimed, or waits on an open blocker. Two consecutive failures
on distinct issues of a project also back off the project (`pick-project <project>`) on the same
schedule, probing one pick per wait until a dispatch succeeds or no per-issue pick entries remain.

The same latency trade-off applies to failed picks: every unclassified dispatch error is backed
off, not only permanent configuration refusals. A single passing fault (such as rex down for a
tick) delays only the tried issues for the first wait (`2 * tick`, capped by `[backoff] max`),
after which their first retry keeps its normal rank; a sustained shared or project-wide fault
triggers project-level backoff after two distinct failures per project, probing only one issue
per wait instead of walking the backlog and creating `TODO` records for every ready issue. Once a
non-objective issue has failed twice or more and is demoted below untried and first-retry work,
`[backoff] max` only makes it due again: it then waits until untried and first-retry work leaves
a slot, which has no upper bound on a busy backlog unless started by hand or its entry is dropped
from `backoff.json`.

```toml
[backoff]
max = "2h"   # the longest wait between two checks of one ref; a Go duration, default 2h
tick = "5m"  # the interval of the timer running `bosun tick`, the wait after a change; default 5m
```

`tick` is bosun's belief of the timer's `interval` (the home-manager module's, in seconds), which
it cannot see. The home-manager module sets it for you: `settings.backoff.tick` is
`"<interval>s"` (`mkDefault`, so a `tick` in `settings` wins), written to `bosun.toml`, so the two
cannot drift. With the pace options it is `idleInterval`. Run `bosun tick` from some other timer and you set it to that timer's interval
yourself. Neither value is a preference: they are timing defaults.

## Packaging

The flake exports `packages.<system>.bosun` and the overlay attribute `bosun`; `worklog`
stays the default package. Both come from `nix/package.nix`, which builds the one named by
`pname` from a shared `vendorHash`.

`homeManagerModules.default` also provides `programs.quartermaster.bosun`:

```nix
programs.quartermaster.bosun = {
  enable = true;
  package = …;       # default: this flake's
  interval = 300;    # seconds between passes; no default
  # or, on darwin, in place of `interval` (see Pace):
  # probeInterval = 30; activeInterval = 60; idleInterval = 300; activeHold = 900;
  settings = { };    # → quartermaster/bosun.toml
  extraPath = [ ];   # directories added to the timer's PATH; empty by default
  environment = { }; # extra environment variables for the timer; empty by default
};
```

The timer does not inherit your shell's `PATH`: launchd and systemd start `bosun tick` with a
bare one. The module gives it `PATH` as the home-manager profile's `bin`
(`config.home.profileDirectory`), then `extraPath`, then the system defaults
(`/usr/bin:/bin:/usr/sbin:/sbin`, then `/run/current-system/sw/bin`, where NixOS keeps the
system's programs), on both platforms. A tool outside those directories, such as
Homebrew's `/opt/homebrew/bin`, is found only if its directory is in `extraPath`. Whatever bosun
runs, a ritual check ([rituals](rituals.md)) included, runs with this `PATH`.

A sandboxed run, by its project's environment or its harness's `sandbox`, needs more on this `PATH`
([sandboxed harnesses](../README.md#sandboxed-harnesses)). Where nix is in no profile directory,
add its own, such as `/nix/var/nix/profiles/default/bin`. The tick's [preflight](#preflight) says
what is missing, which a dispatch from a login shell would not show.

A [preparation](#images) that a tick starts goes on after it. launchd leaves it alone, as it has a session of its own; the
module sets `KillMode=process` on the systemd service, and a timer of your own there needs the same.

The timer does not inherit the rest of your shell's environment either. `environment` adds
variables to the launchd agent's `EnvironmentVariables` and the systemd service's `Environment`.
The usual one is `SSH_AUTH_SOCK`: jj (and git) run under the timer sign commits with whatever
agent that variable names, and without it launchd hands them the system agent, which holds none
of your keys:

```nix
programs.quartermaster.bosun.environment.SSH_AUTH_SOCK = "/path/to/agent.socket";
```

An agent may also refuse to sign while the screen is locked (Secretive, with its key in the Secure
Enclave, is one that appears to). Every vault commit then fails, so nothing is claimed and nothing
is dispatched until it signs again. To leave the vault's own commits unsigned, set jj's setting on
the vault repository; quartermaster has no switch of its own:

```sh
jj -R <vault repo> config set --repo signing.behavior drop
```

This covers the vault only. A sandboxed run's publish is never pushed unsigned: it is held, and
tried again at each refresh until the agent signs ([spec §9.2](spec.md#92-task_dispatch)); each
tick's log prints one line per held publish (`bosun: refresh: <id>: publish held: …`), and the
record's summary says the same, written once. A hold that lasts longer than the worklog's
`[refresh] held_after` (30 minutes by default) is yours to resolve, and raises a
[`publish-held-<id>` event](#events).

`PATH` is the module's: setting `environment.PATH` fails evaluation with an assertion; use
`extraPath`.

When `programs.quartermaster.worklog.enable` is set in the same config, the module sets
`settings.worklog.command` to that package's `worklog` executable (`mkDefault`, so an explicit
`command` in `settings` wins). Without the worklog module, `worklog.command` stays unset and
bosun looks `worklog` up on the timer's `PATH`.

`interval` is whole seconds: launchd's `StartInterval` takes nothing else, and one number
gives both platforms the same schedule. It has no default (built-in defaults stay neutral), so
`enable = true` without it fails evaluation with an assertion. The module installs, on darwin,
a launchd agent running `bosun tick` every `interval` seconds, logging to
`~/.local/share/quartermaster/bosun/tick.log`; on Linux, a systemd user service (`Type=oneshot`)
and a timer (`OnBootSec` and `OnUnitActiveSec` of `interval`).

`probeInterval`, `activeInterval`, `idleInterval` and `activeHold`, in seconds, set the [pace](#pace).
State all four or none; none has a default. On darwin they replace `interval`: the agent's
`StartInterval` is `probeInterval`, its `WatchPaths` is the wake file, so a wake starts it
without waiting, `settings.pace` and `backoff.tick` (the idle interval) are written for you, and
with the worklog module's `settings` set, so is `[bosun] wake` in `worklog.toml`. A
`worklog.toml` you keep by hand needs that key itself. Linux ignores the four and still needs
`interval`: they are launchd-only for now.

### The log

Every `bosun tick` frames its output with two lines on stdout, on every path out (a clean tick, a
failed pass, and `another pass is running`):

```
tick-start 2026-12-23T08:00:00Z pid=12345 reason=active
…
tick-end 2026-12-23T08:00:04Z duration=4s exit=0
```

`reason` is there only with a [`[pace]`](#pace) table: `wake`, `report`, `active` or `idle`, why the
tick ran. A firing that runs no tick prints nothing.

Times are RFC 3339 in UTC, `duration` is how long the tick ran, and `exit` is the process's exit
status. The lines between them are unchanged, plus one `bosun: quota <account>: …` line per account
bosun judged in the tick (see [Quota](#quota)) and one
`bosun: refresh: <id>: tab kept since <RFC3339>: <reason>` line per `DONE` or `DROPPED` record
whose tab `refresh` could not close because its agent is working or blocked past
`[refresh] kept_tab_after` (default 15 minutes; [spec §9.2](spec.md#92-task_dispatch), not an
event); a probe that runs no full tick prints nothing. Any
`bosun tick:` error on stderr is written before `tick-end`, so `tick-end` is always the tick's last
line in `tick.log`. Both lines start with a fixed word (`tick-start` and `tick-end`) so a reader can
tell one tick from the next. An agent waiting on a tick watches the file for the `tick-end` line (a
`Monitor` on `tick.log`) and does not sleep.

## Auto-merge

[ADR 0016](adr/0016-auto-merge-is-a-per-project-policy.md) is the decision; this is what exists.
`tick` runs the merge pass first, for every project with an `auto_merge` table. A project
without one is never touched, and neither `gh` nor the worklog is called when no project has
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
that is not `owner/repo` or a relative `worklog.config` fails the load; a project with a Linear
team (from the worklog) and no `[linear.<workspace>]` for it (see [Linear access](#linear-access)), or a Jira project and no
`[jira.<site>]` ([Jira access](#jira-access)),
fails the tick.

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
| `dispatched` | the head is in the repo, and the project's open records watch it: its branch names a checkout a `fresh` dispatch marker (`ws=`) records (`issue-<N>`, a Linear identifier, a Jira key or a batch's item id, spec §9.2), or starts with a `fresh`-dispatched batch's checkout name followed by `/` or `-` (or names one of that batch's members' issues), or the PR is the `pr` of an `IN_REVIEW` record of the project (a URL or `owner/repo#N`) that has a `ws` or belongs to a batch that has one, so a branch need not be named like the checkout. A record's `pr` only finds a PR: an `IN_REVIEW` record with a `pr` and no `ws` (nor a `fresh`-dispatched batch), as a hand-opened PR's, is not a dispatch (ADR 0016), and its PR is held on this gate. Both are read from the records with `worklog note read`, so the gate needs no journal: with none for today, the open records are still read and watched |
| `native-stack` | a stack of several PRs is exactly one open GitHub native stack (above); a lone PR passes |
| `checks` | every check run on the head has completed as success, neutral or skipped, and every commit status is success; at least one check is reported. All checks count, not only the branch-protection's required ones |
| `mergeable` | not a draft, and GitHub reports it mergeable (no conflicts); a mergeability GitHub has not computed yet holds the stack until the next pass |
| `deny` | no changed path matches `deny`; a file list GitHub truncated holds the stack |
| `allow` | with `allow` set, every changed path matches one |
| `size` | at most `max_files` files and `max_lines` lines |
| `no-automerge` | neither the PR nor its issue has the label `no-automerge` |
| `ready-for-human` | its issue does not have the label `ready-for-human` |

A PR's issue is the one its branch names, or its watched record's ref when the PR was watched through a record's `pr`. `issue-<N>` is a GitHub issue of the repo, read with
`gh`. A Linear identifier, `eng-412`, is read through the Linear tracker with the workspace's key:
the project's Linear team (`acme/ENG`, from the worklog's config) gives the workspace, and the branch's prefix must be that
team's key, compared without regard to case (a dispatch lowercases the identifier), so `eng-412`
is `acme/ENG-412`. bosun never guesses a workspace. In a project with a `jira` entry the prefix is its Jira project's key, and `eng-412` the ticket `jira:acme/ENG-412`, read with the site's token under the same rules. For a branch prefixed by a batch's checkout name (`<batch-id>/...` or `<batch-id>-...`), bosun checks the suffix as a GitHub, Linear or Jira issue, or else reads every member ref of the batch so any member's `no-automerge` or `ready-for-human` holds the whole stack. Both label gates then read that issue's
labels as for a GitHub one: its `no-automerge` or `ready-for-human` holds the stack, their
absence passes. An issue bosun cannot read fails the two gates closed with "its issue could not be
checked" and the reason, never passing blind: a batch with no members, a branch whose prefix is not the
project's team (or a project with no `linear` entry), a workspace with no key, or a Linear API
error or missing issue. The PR's own `no-automerge` label is still read.

A project with a private tracker (`projects."o/r".private`, ADR 0017) has a third kind of branch:
a valid beadwork task id, `bw-a1b2` (a dispatch lowercases it, as beadwork's own ids already
are), is the task `beadwork:o/r/bw-a1b2`, read through `bw` in the project's checkout with the same
two label gates. bosun does not know the project's beadwork prefix, so any branch of a task id's
shape is looked up, and one that is no task is an unknown task. A child task's id has a `.`
(`bw-a1b2.1`) that a dispatch turns into `-` (`bw-a1b2-1`), so the shape alone cannot name it:
the task is first taken from the records, as the `beadwork:o/r/<task>` ref of the work item whose
`fresh` dispatch checkout (`ws=`, its last element) is the branch (read with `worklog note read`).
That mapping wins over the shape. Only a beadwork ref of the project's own repo, whose task's
dispatch name is the branch, is accepted; any other ref, or a branch no dispatch names, maps by
shape as above. It holds, with the reason, when
the project has no private tracker, the task is unknown, `bw` fails, or its `bw sync` failed, so its labels may be stale. When a branch could be
either, Linear is tried first, on the branch's shape alone: a branch whose prefix is the project's
team key and whose suffix is a number is the Linear issue, even if no such issue exists and a task
of that id does; any other branch of a task id's shape is a task. Linear's test is the narrower,
and its key is the configured one. A stack with a PR
failing `dispatched` is judged on that gate alone, so a stack bosun did not start costs no
further call.

### Merging and the note

A stack that passes is merged with `PUT repos/{o}/{r}/pulls/{top}/merge-async` on its top PR,
which answers `{"status":"pending","details":{"uuid":…}}`; then `GET .../merge-async/{uuid}` is
polled (every 5 seconds, 60 times at most) until its status is `merged` (it reads `pending`
before). Both shapes are as GitHub answered. The failure statuses are not observed: `failed`,
`error`, `cancelled` or `conflict`, or no end after the polls, is an error and writes nothing. At most one stack is merged per project and pass: a merge changes what the
others sit on, so they wait for the next pass.

The journal is optional here
([ADR 0021](adr/0021-work-items-are-records-and-the-day-is-a-journal.md)): the pass finds the PRs
to watch from the records, and bosun never creates a journal. Each merge is recorded where there
is room for it:

- With today's journal and a section for the project, the merge is written as a Part with
  `worklog note part`, numbered after the project's highest, `Land`, titled `Auto-merged`, icon ✅.
  Its body names the top PR, then one line per PR, top first: a link to it, the gates it passed,
  and its merge commit (`merge_commit_sha`) to revert.
- With no journal for today, or none with a section for the project, each watched PR's record
  gets a `summary` (`worklog note transition` to the record's own state): `bosun merged #N with
  merge-async on #<top>; revert <sha>`. The record stays in its state; `refresh` moves it to
  `DONE` once GitHub shows the PR merged.

If the merge succeeded but the Part or a summary could not be written, the error says so.

## The pulse

After its passes, each tick rewrites the pulse at the top of the dashboard (spec §4.6,
[ADR 0022](adr/0022-the-dashboard-says-what-to-do-next.md)) through a worklog verb that writes
only that block of the vault, with no commit when it is unchanged, and keeps the cap and the budgets in
`pulse.json` in the worklog's state directory for `worklog dash` (when it cannot, the tick says so and
goes on). A surface that the worklog's `[dashboard] surfaces` leaves out is skipped by that verb, with
no error and no event. The pulse says: the pipeline (agents running against
[`[dispatch] max`](#caps), the agent queue's depth, PRs in review), what is on the developer
(waiting on you, quick and deep), each configured quota's budget as [Quota](#quota) reads it (one inline SVG
donut per window on a single callout line, showing used percentage against an elapsed tick and
full details including reset time on hover, or a grey `?` ring when unknown), and the verdict
(`AFK ok`, `quick unblock` or `design session`).

## Events

What bosun meets in a tick that only the developer can settle is written as records of kind
`event`, so `attention` lists it ([ADR 0018](adr/0018-attention-reads-triage-and-events-from-the-note.md)).
bosun's output (stdout and stderr, `tick.log` under a timer) has it too, as before. The `template` event is an exception while bosun has
what is missing [prepared](#images): it asks nothing of you, and says why the project's work is late.

| Kind | Item id | When it holds | Title (what it says and what you can do) |
|---|---|---|---|
| `error` | `bosun-error-<project>` | a pass failed for the project: the merge pass, or the dispatch pass's unblock or picks (a tracker that cannot be listed, a dispatch that failed), or either pass failing to start; stays open while a failed implement pick has an unresolved entry in `backoff.json` | `bosun's dispatch pass failed for o/r: <first line of the error>; fix the cause, the next tick retries`; for a backed-off implement pick, `bosun's dispatch pass failed for o/r: <first line of the error>; backed off, fix the cause and start it by hand or drop its entry in backoff.json to retry sooner` |
| `hold` | `bosun-hold-<project>` | `max_in_review` [holds the picks](#backpressure), for each project that has an `IN_REVIEW` item waiting on you | `bosun holds new picks: 4 IN_REVIEW item(s) wait on you (2 in o/r), max_in_review is 3; review or merge the open PRs` |
| `budget`, `budget-as-<identity>` | `bosun-budget`, `bosun-budget-as-<identity>` | the [rate-limit budget](#the-rate-limit-budget) of a GitHub identity is below the floor and the passes that use it are skipped for its projects, which the title names when it is not the only identity in use. One per identity, the default one's being `bosun-budget`, which belongs to no project: its record is of kind `event` with no repo, not a project's. `<identity>` is sanitised as `<project>` is | `bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes` |
| `publish-held-<id>` | `bosun-publish-held-<id>-<project>` | a run's publish has been [held for the signing agent](spec.md#92-task_dispatch) for longer than the worklog's `[refresh] held_after`; one per run, `<id>` being its record's id, sanitised as `<project>` is. Closed by the first tick that finds the record held no more, or not for longer than a `held_after` raised since; a refresh that failed, or left the run alone, closes nothing | `the publish of r-7 is held since 2026-12-31 12:40:00 local time: the signing agent refused to sign; check that the agent runs, is unlocked and does not wait for your approval, the next tick tries again` |
| `quota-<account>`, `quota-<account>-<pool>` | `bosun-quota-<account>`, `bosun-quota-<account>-<pool>` | a [quota](#quota) is ahead of pace, so the channels that draw on it are passed over; a tier is held only while none of its channels has headroom. One per quota, which belongs to no project: its record is of kind `event` with no repo. `<account>` and `<pool>` are sanitised as `<project>` is | `bosun passes over the antigravity (Gemini Models) quota, it is ahead of pace (5h window 80% used, 50% elapsed, resets 2026-12-19T14:30:00Z); a tier is held only while none of its channels has headroom, running agents go on` |
| `refresh` | `bosun-refresh` | the tick's `worklog note refresh` failed; one for the tick, which belongs to no project: its record is of kind `event` with no repo | `bosun could not refresh the note: <first line of the error>; merged work, finished tabs and slots stay as they were, fix the cause, the next tick retries` |
| `preflight-<harness>`, `preflight-<harness>-in-<environment>` | `bosun-preflight-<harness>`, `bosun-preflight-<harness>-in-<environment>` | a sandboxed harness fails its [preflight](#preflight), so the runs that resolve to it are held. One per harness, and per named environment it fails in, which belongs to no project: its record has no repo. `<harness>` and `<environment>` are sanitised as `<project>` is | `bosun holds dispatches to harness glm, its preflight fails: tool nix not found on PATH (4 entries); fix it, the next tick checks again` |
| `review-preflight-<harness>` | `bosun-review-preflight-<harness>` | with a `vm` or a `container` environment configured, a harness that sets no `sandbox` fails the [preflight](#preflight) of a reviewer in the default playpen; no work is held. One per harness, which belongs to no project: its record has no repo | `the review of a vm's or container's run on harness claude could not start in the default playpen, its preflight fails: tool nix not found on PATH (4 entries); no dispatch is held; fix it, the next tick checks again` |
| `machine-silent-<machine>` | `bosun-machine-silent-<machine>` | another machine did not answer the tick's `worklog note refresh`, which left its records as they were; closed once it answers. One per machine, which belongs to no project: its record has no repo. `<machine>` is sanitised as `<project>` is | `machine shirka does not answer: <reason>; its records stay as they were and it takes no work, bring it back, the next tick asks again` |
| `machine-preflight-<machine>` | `bosun-machine-preflight-<machine>` | a machine lacks something its table declares ([preflight](#preflight)). One per machine, as above | `machine shirka fails its preflight: nix: nix not found on PATH there; work that needs it goes to another machine or waits, fix it, the next tick checks again` |
| `machine-renewal-<machine>` | `bosun-machine-renewal-<machine>` | the [tokens](#tokens-on-other-machines) of a run on the machine are due and could not be renewed; closed by the first tick that leaves none due. One per machine, as above | `the tokens of r-7 on machine shirka are not renewed: <reason>; its agent stops once they expire, fix it, the next tick tries again` |
| `renewal-gap` | `bosun-renewal-gap` | full ticks are 9 minutes apart or more by the config, too far to renew the [tokens](#tokens-on-other-machines) of runs on other machines in time, and a project's pool has another machine; closed by the first tick that finds either otherwise. One for the config, which belongs to no project: its record has no repo | `bosun's full ticks are 15m0s apart and runs of o/r may go to another machine, where their tokens can expire between two; set [pace] idle and probe, added up, or the timer's interval with no [pace], under 9m0s` |
| `stale-<id>` | `bosun-stale-<id>-<project>` | a ready issue has been [skipped for the same unexpected reason](#stale-skips) for longer than `[dispatch] stale_after`; one per issue, `<id>` being the id its record has | `bosun has skipped o/r#7 since 2026-12-24 09:00 UTC: ^r-7 is a TODO triage record, not an issue; fix the cause, or start the issue yourself` |
| `stalls` | `bosun-stalls-<project>` | the project's triage stopped: [2 triages in a row](#the-circuit-breaker) ended stalled with no comment | `bosun stopped triaging o/r, 2 triages in a row stalled with no comment; see what their agents say, then close this to try one again` |
| `template` | `bosun-template-<project>` | the project's work, a dispatch or the rework, response or rebase of a run, waits for its environment to be [prepared for it](#caps), or [preparing it](#images) failed. It names what waits | ``work in o/r waits (^r-2, o/r#7): environment box is not prepared for it; run `worklog environment prepare box o/r`, the next tick retries``; for a playpen on another machine, ``machine shirka`` and ``prepare --machine shirka o/r``. While bosun has it prepared, ``work in o/r waits (^r-2, o/r#7): environment box is not prepared for it, it is being prepared since 2026-12-31 10:00 UTC; nothing to do, or run `worklog environment prepare box o/r` yourself``; once that failed, ``work in o/r waits (^r-2, o/r#7): bosun could not prepare environment box for o/r: <first line of the error>; tried again after 2026-12-31 10:10 UTC, fix the cause, or run `worklog environment prepare box o/r` to try sooner`` |
| `prepare-base-<environment>` | `bosun-prepare-base-<environment>` | the base of a `vm` environment could not be [prepared](#images). One per environment, which belongs to no project: its record has no repo | ``bosun could not prepare the base of environment box: <first line of the error>; tried again after 2026-12-31 10:10 UTC, fix the cause, or run `worklog environment prepare box` to try sooner`` |
| `triage` | `bosun-triage-<project>` | the [triage dispatch](#a-linear-issue-with-no-repo) of an issue failed (its item could not be made, or its session dispatch failed); the project is the one whose section holds the item | `bosun could not dispatch the triage of acme/ENG-1: <first line of the error>; label the issue with its repo yourself, or fix the cause and the next tick retries` |

`<project>` is the repo's `owner/repo`, lowercased, with every character outside `a-z0-9` turned
into `-`: `Acme/web_app` is `acme-web-app`, a valid item id. Two configured projects that
differ only in where a `-`, `.`, `_` or `/` falls would share their events, and are not supported.
The `budget[-as-<identity>]`, `refresh` and `quota-<account>[-<pool>]` events have no `<project>` part: it names no project, so its id cannot move with the
configured projects.

Each is a record of kind `event` with the project as its `repo`, upserted with `item`
(item_upsert) from the tick's end, once per kind and project, whichever pass reported it. The
`budget…`, `refresh` and `quota-…` events have no `repo`: they belong to no project, so
their records, `bosun-budget[-as-<identity>]`, `bosun-refresh` and `bosun-quota-<account>[-<pool>]`, are found by id and
closed by id, and a change in the configured projects cannot orphan them. `attention` lists
each as it lists the others, `why` `event`. A record an older bosun filed under a project
(`bosun-budget-<project>`) is left as it is: close it by hand.

- **A new event** creates the record in `TODO`.
- **A repeat** writes nothing: bosun reads the open records (`read`) and leaves an open record
  whose title is the one it would write. A changed title (the error's text, a count) rewrites the
  record.
- **A clear**: a later tick whose pass checked the condition and found it gone moves the open
  record to `DONE` (`transition`) with a summary starting `cleared:`. A pass that did not check it
  (the hold's count when the dispatch pass failed before it, a triage the caps left for the next
  pass, a project whose issues could not be listed) leaves the record as it is.
- **Again after `DONE`**: bosun never reopens an event's record ([spec §4.3](spec.md)), so one that
  holds again after its clear is a new record, whatever the day, and the first record keeps its
  history: `bosun-<kind>-<project>-again-2` (`bosun-<kind>-again-2` for an event of no project),
  then `-again-3`. `read` lists open records only, so bosun finds the number by reading the ids
  in turn with `record` (record_read), which sees a closed record, until one has none; an id has
  no `--` (spec §4.5), hence the word. A project named `<x>-again-<n>` beside `<x>` is as
  unsupported as the other pairs above.
- **The vault cannot take it** (a failing write): the
  event goes to the output as `bosun: event ^<id>: <title>`, the other events are still written,
  and the write error is joined into the tick's error. Nothing the passes did is undone.

Nothing in the vault is read or written except through the worklog's CLI.
