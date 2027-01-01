# quartermaster — specification

quartermaster is a suite of MCP servers, skills and tools
([ADR 0009](adr/0009-quartermaster-is-the-suite.md)). This specifies its first tool,
`worklog`: a single Go binary that keeps the work of the day in an Obsidian vault, one
**record** per work item and one **journal** note per day, and dispatches the work to agents
running under rex. It serves their operations as MCP tools, so every harness (Claude Code,
oh-my-pi, any MCP client) mutates the vault through the same state machine instead of
rewriting markdown by hand ([ADR 0021]).

It grows out of the hand-written `worklog` skill and its `worklog-send` script. Terms in
**bold** are defined in [`GLOSSARY.md`](../GLOSSARY.md); decisions are recorded in
[`docs/adr/`](adr/).

## 1. Goals and non-goals

Goals:

1. **One state machine for the records.** Agents submit transitions (`start`, `review`,
   `complete`, `block`), never free-form edits. The server refuses an illegal one. A record's
   state is the claim on its issue, whatever the day.
2. **Lower the barrier to action.** The dashboard is led by its pulse and *Next*, every open
   record has an action a click starts ([ADR 0022]), and the day's journal is led by its
   objectives.
3. **Human edits stay first-class.** The user edits records and the journal in Obsidian at any
   time. A manual action is a record with a checkbox property the user ticks; the server reads it
   and never undoes it ([ADR 0001]).
4. **Safe under concurrency.** Several agents and Obsidian write the vault at once without
   losing an edit ([§7]).
5. **Self-describing.** The workflow rules ship once, as the `worklog` skill, and are also
   served as an MCP prompt ([ADR 0005]).
6. **Nix-native.** A flake exports the package, the skill bundle and a home-manager module
   ([§10]).

Non-goals for v1: a long-lived daemon or heartbeat ([ADR 0003]); editing notes other than
records, the dashboard and the daily journal; a GUI; an issue tracker other than GitHub, Linear, Jira and, privately, beadwork ([ADR 0013], [ADR 0034], [ADR 0017]).

## 2. Architecture

```
 Obsidian ──edits──► vault/items/<id>.md, vault/YYYY-MM-DD.md ◄──flock + rename + jj commit──┐
    │ ▶ link (obsidian://shell-commands)                                                    │
    ▼                                                                                       │
 worklog send <vault> <date> <id> ──prompt through rex──► project session                   │
                                                                                            │
 Claude Code ─┐                                                                             │
 oh-my-pi    ─┼─ stdio MCP ─► worklog serve ── record store + note engine ───────────────────┘
 other       ─┘                 │
                                ├── tracker → gh (issue / PR / milestone state)
                                ├── jj / git (workspaces for dispatch)
                                └── rex (workspaces, tabs, agent start, prompt, status)
```

One binary, several subcommands:

| Command | Role |
|---|---|
| `worklog serve` | stdio MCP server: tools ([§6]) and prompts ([§8]); checks the configuration file's content before each tool call, reloads it when it changes (keeping the last good configuration and warning on tool results and stderr if reload fails or a previously loaded file disappears), and warns `restart to run the new version` once the binary on its invocation path has been replaced (which requires starting it through a stable path such as `PATH` or a profile symlink rather than an immutable `/nix/store` path like `lib.getExe`) |
| `worklog send [--config <file>] [--vault <repo>] <vault> <date> <record-id>` | ▶ button handler; replaces the skill's `worklog-send` script ([§9]) |
| `worklog jump <record-id \| pane-id>`, `worklog jump --back` | focus a pane in rex, or return to where focus was ([§6], [ADR 0014]) |
| `worklog dashboard [--force]` | write `Work items.base`, `Dashboard.md`, `Projects.md` and the dashboard's CSS snippet, or bring them up to date; refused with the `obsidian` surface off ([§4.6], [ADR 0021], [ADR 0022]) |
| `worklog dash` | the dashboard in a terminal, live: its sections, the pulse, a record's detail, and every action a row offers; refused with the `terminal` surface off ([§4.6], [ADR 0031]) |
| `worklog migrate [--date <date>]` | one-off: turn the open work of the latest note of the old layout into records ([§4.7], [ADR 0021]) |
| `worklog ritual [--date <date>] [--run] <name>` | open a rex tab running a ritual's action, and re-check it once the action exits; the ▶ of a ritual record ([§6], [ADR 0019]) |
| `worklog review [--date <date>] [--hold] <record-id>` | the program of the tab a ▶ opens on an `IN_REVIEW` record, or on a run to review before it is published: tuicr on its PR, or on the run's change, then the comments to the worker, or a merge, or the publish, asked for. `--hold` keeps a failure or a warning on screen until enter ([§9.1], [ADR 0022]) |
| `worklog quota record --account <name>` | keep an account's usage, read from a status line's JSON on stdin ([§6], [ADR 0020]) |
| `worklog environment prepare [--from-scratch] <name> [<owner/repo>]` | build what the runs of a `vm` or a `container` environment on this machine start from, its base and a project's template or volume, each from the one before it unless `--from-scratch`, and print what it did and how long each phase took ([§9.2], [ADR 0032]) |
| `worklog environment prepare --machine <machine> <owner/repo>` | build a project's devshell on another machine, for its runs in a playpen there, or its volume, for those in a container, and print what it did ([§9.2], [ADR 0032]) |
| `worklog environment tend [<json input>]` | start preparing what of those is missing and work waits for, remove the `vm` images nothing uses, and start the removal of such bases and volumes of containers, waiting for neither process; bosun's every tick calls it ([§9.2], [ADR 0036]) |
| `worklog decisions` | print this month's spend and today's calls of the decision module, with the caps ([§9.4], [ADR 0030]) |
| `worklog note <subcommand>` | the same operations as the tools, for scripts and tests |
| `worklog version` | prints the version |

Each process is **stateless**: every call reads the vault, does its work under the vault's
lock, and exits or waits for the next call. All durable state is the records and the journal, GitHub and
rex ([ADR 0003]), and the count of what decisions cost ([§9.4]).

## 3. Configuration

TOML, loaded in this order, later wins: built-in defaults, then the user file, then
`--config` / `--vault` flags. The user file's path defaults to
`$XDG_CONFIG_HOME/quartermaster/worklog.toml`, resolved once in `main` and passed down: no
package reads the environment or cwd.

A user's file may name several harnesses, rank models and give each tier its weakest model;
this one runs well-specified implementation on a cheaper model, and serves opus on two quotas:

```toml
[vault]
repo = "~/src/github.com/sigma/worklog"   # jj repo holding the vault
dir = "worklog"                           # Obsidian vault, relative to repo
name = "worklog"                          # Obsidian vault name, for obsidian:// URIs

[dashboard]
surfaces = ["obsidian", "terminal"]       # where the dashboard is shown and acted on (§4.6); one left out is off, and these two are on with no key

[dispatch]
workspace_root = "~/.local/share/quartermaster/worklog/workspaces"  # <root>/<owner>/<repo>/issue-<n>, <team>-<n> for a Linear issue or a Jira ticket, or <item-id> for a batch
# unattended_label_prefix = "🤖"  # optional: implementer's prefix (§9.1, §9.2); "" turns it off; unattended_label_prefixes.implement wins if set
# [dispatch.unattended_label_prefixes]  # optional: per-role prefix on unattended tabs (§9.1, §9.2); "" turns one off
# implement = "🤖"
# rework = "♻️"
# review = "🔍"
# respond = "💬"
# triage = "🏷️"
# needs_label_prefix = "needs:"  # in [dispatch]: an issue's label needs:<capability> adds a need to its project's (the default); "" reads none
# fetch_trunk = true             # in [dispatch]: fetch the default branch from origin before a fresh dispatch or a preparation reads trunk; a new unsandboxed checkout then starts at trunk, not where the main checkout stands, so without your unpushed work there, even when the fetch failed (§9.2, ADR 0035); off by default

[review]                        # optional: `worklog review`; no default, a reviewer is the developer's choice (§9.1)
# command = ["tuicr"]           # tuicr's argv, never a shell line; its first word is looked up on PATH

[harness.claude]                # a named harness: the program an agent runs and the arguments every model shares
kind = "claude"
sandbox_args = ["--dangerously-skip-permissions"]  # optional: arguments added only to a sandboxed launch, after args and before the channel's
sandbox_command = "/opt/homebrew/bin/claude"        # optional: the program of a sandboxed launch alone, on this machine, a Mac; command when absent
sandbox_toolchain = ["/Applications/Xcode.app"]     # optional: read-only roots beside the program, on this machine

[harness.agy]
kind = "antigravity"            # the process name rex reports for it
command = "agy"                 # optional: the word typed to start it, when not the kind
trust_file = "~/.gemini/antigravity-cli/settings.json"  # optional, antigravity: where agy keeps its trusted folders (§9.2)
# account = "work"              # optional: the login it draws on, which bosun paces (ADR 0020); its kind when absent

[account.claude]                # for a sandboxed run, the account a harness draws on names its two minters (ADR 0025)
model_minter = ["playpen-minter-anthropic"]   # argv: the model-API token, as playpen's minter contract has it
github_minter = ["mint-gh-read-only"]         # argv: a read-only GitHub token
# usage_command = ["claude-usage"]  # optional, claude only: prints status-line JSON (rate_limits) on stdout
# token_command = ["claude-usage-token"]  # or this, not both: prints the OAuth token for the usage endpoint

# Optional: the environments a project's runs may work in (ADR 0032); none by default, and nothing is sandboxed then.
[environment.box]               # a name of your own, which a project or an owner gives as its `environment`, or in the list of them
kind = "playpen"                # "playpen", "vm", "container" or "host", no boundary at all
# command = "~/bin/playpen"     # optional, playpen and container only: playpen's executable; [playpen] command when absent

[environment.open]
kind = "host"

# Optional: what runs start from is prepared by bosun's ticks once work waits for it (ADR 0036).
# [prepare]
# auto = true                   # false leaves it to you: `worklog environment prepare`; do so when you run no bosun
# keep_unused = "24h"           # how long an image or a volume stays once nothing can use it

# Optional: the machines runs may go to (ADR 0033); none by default, and every run works on this one.
[machine.ash]                   # a name of your own; with no `rex` it is this machine, the one the worklog runs on
capabilities = ["macos", "aarch64", "nix", "playpen", "host", "claude"]  # what it has, as declared; `worklog preflight` checks it
max = 3                         # optional: the most runs with an agent running there at once; 0 or absent is no cap
max_by = { playpen = 2 }        # optional: the same for the runs of one kind of isolation, beside `max`

[machine.shirka]
rex = "shirka"                  # the label of a rex host
workspace_root = "/home/you/quartermaster" # the directory there for its runs' checkouts: an absolute path, on that machine
capabilities = ["linux", "x86_64", "nix", "playpen", "host", "claude"]
max = 3

# playpen_command = "/run/current-system/sw/bin/playpen" # optional: the playpen executable there; when absent, that of [playpen] or of the environment, an absolute one by its name on the PATH there

[machine.shirka.harness.claude] # optional: what a sandboxed launch there runs and is granted, never this machine's paths
sandbox_command = "/etc/profiles/per-user/you/bin/claude" # there, on NixOS; when absent, the name of the harness's program, looked up on the PATH there
# sandbox_toolchain = ["/opt/claude/libexec"] # absolute paths there; none when absent

# Optional: sets of projects bosun may be told, from the dashboard, to work on first, and the dashboard
# to show alone; none by default.
[profile.work]                  # a name of your own; `none` and `off` are choices beside the profiles
projects = ["acme/*", "me/tool"] # owner/repo, or <owner>/*

# Optional: a Linux guest of Tart's for each run, with nix inside (ADR 0032, §9.2).
# [environment.guest]
# kind = "vm"
# base = "github:you/guests?rev=…#agent" # <flake>#<name>: a NixOS configuration made with quartermaster's lib.mkGuest
# ssh_key = "~/.ssh/guest"      # the private key that reaches a guest; its .pub half is installed in the base
# ssh_user = "devbox"           # the guest's user, lib.mkGuest's `sshUser`
# memory_gb = 8                 # a guest's memory
# disk_gb = 80                  # optional: the size of its sparse disk (the default)
# builders = ""                 # optional: nix's `builders` for the base's build; "" is this machine alone, absent is nix's own setting

# Optional: a Docker container for each run, with nix inside, on a Linux machine (ADR 0037, §9.2).
# [environment.ship]
# kind = "container"
# base = "github:you/images?rev=…#agent" # <flake>#<name>: an image made with quartermaster's lib.mkContainer

# Optional: a work harness drawing on a reserved account (ADR 0024).
# [harness.claude-work]
# kind = "claude"
# command = "claude-work"
# account = "work"
#
# [account.work]
# reserved = true               # used only by projects whose `accounts` lists it
# usage_command = ["claude-usage", "--account", "work"]

# Optional: a GitHub identity that a project's work is done under, beside your default one ("Identities", below).
# [identity.work]               # a name of your own, which a project or an owner gives as its `identity`
# gh_config_dir = "~/.config/gh-work" # the gh configuration directory of its login: `GH_CONFIG_DIR=~/.config/gh-work gh auth login`
# name = "Your Name"            # the name and email its commits carry
# email = "you@work.example"
# signing_key = "~/.ssh/work.pub" # the key they are signed with, as jj's `signing.key`
# github_minter = ["mint-gh-work"] # optional: replaces the account's github_minter for its projects' runs

# Optional: antigravity in playpen, on the session phantom (ADR 0025, §9.2).
# [harness.agy-boxed]
# kind = "antigravity"
# command = "agy"
# sandbox = "playpen"           # deprecated: every fresh dispatch on the harness runs in playpen, unless its project has an environment, named or by default
# sandbox_toolchain = ["/opt/agy/libexec"]  # read-only roots beside the program, for a launcher that execs another binary
# account = "agy"
#
# [account.agy]                 # an antigravity account names its two minters too
# model_minter = ["playpen-minter-agy", "--agy", "/opt/homebrew/bin/agy"]  # argv: reads the host's own agy login
# github_minter = ["mint-gh-read-only"]
#
# [bosun]                       # optional: the bosun a verb run by hand wakes (bosun.md, "Pace")
# wake = "~/.local/share/quartermaster/bosun/wake"
#
# [refresh]                     # optional: `refresh` settings (§9.2)
# kept_tab_after = "15m"        # how long a DONE or DROPPED record's tab may stay open for a working or blocked agent before refresh reports it (default 15m)
# blocked_after = "2m"          # how long a sandboxed, unattended record's pane must stay blocked before refresh marks it blocked and attention lists it (default 2m)
# held_after = "30m"            # how long a publish may stay held for the signing agent before it is yours to resolve: listed in Waiting on you, with an event of bosun's (default 30m)
#
# [playpen]
# command = "playpen"           # the executable, a path or a name on PATH; "playpen" when absent
#
# Optional: the publisher's gates for every project's sandboxed runs (§9.2).
# [publish]
# deny = ["**/*.pem"]           # path globs no published change may touch; .github/workflows/** always is
# max_files = 50                # the most files a run's changes may touch; 0 or absent is no limit
# max_lines = 2000              # the most lines they may add and remove
# conflict_rounds = 2           # how many times a run that conflicts with trunk goes back to be rebased before its first publish (the default); 0 never
# coauthors = ["pal@example.com"] # addresses a published commit's Co-authored-by: may name; none by default
# mentions = ["me", "pal"]      # logins a published commit's message may @mention; ["me"] by default
# followup_label = "from-agent" # marks the issues filed from a worker's follow-ups (§9.2); "from-agent" by default

[[model]]                       # weakest first: the order is the rank (ADR 0024)
name = "gemini-carbon"
channels = [{ harness = "agy", args = ["--model", "gemini-4-carbon-medium"], pool = "Gemini Models" }]

[[model]]
name = "opus-high"              # a channel is a harness, the arguments that select the model on it, and its quota's pool
channels = [
  { harness = "claude", args = ["--model", "claude-opus-5-5", "--effort", "high"] },
  { harness = "agy", args = ["--model", "claude-opus-5-5-high"], pool = "Claude and GPT models" },
  # { harness = "claude-work", args = ["--model", "claude-opus-5-5", "--effort", "high"] },
]

[tier_minimum]                  # a work item's tier to the weakest model that may run it
default = "opus-high"           # every tier not listed, and every item with no tier
basic-implementation = "gemini-carbon"
refactoring = "gemini-carbon"

[quota]
pace_margin = 0.05              # optional: how far a quota may be ahead of pace and still have headroom; set as bosun's
grace = 0.05                    # optional: usage up to this always has headroom (the default); set as bosun's

[projects]
root = "~/src/github.com"       # every project's checkout is <root>/<owner>/<repo>
environment = "box"             # optional: the default environment, of every project that neither names one nor has an owner that does

# Optional: an owner table applies to every repo of that owner; a repo's own entry overrides it key by key.
# [projects."arbora-partners/*"]
# accounts = ["work"]           # perimeter: only these accounts may run this owner's work (ADR 0024)
# identity = "work"             # its GitHub work is done as [identity.work]; as your default login when absent, and for a repo of its own entry with ""
# sandbox_checkout = "clone"    # a sandboxed run's checkout: "clone" (the default) or "workspace", jj and macOS only (ADR 0025)
# stages = { review = {} }      # a reviewer agent reads a sandboxed run before it is published (§9.2); off by default
# sandbox_devshell = ["go"]     # a playpen run's devshells: [sandbox_devshell] names or flake references, over its own flake
# devenv = true                 # its flake's devshell is made with devenv: a `vm` guest evaluates it impurely; false by default

[projects."firefly-engineering/*"]
environment = "box"             # where its runs work; the default above when absent, and with none, each harness's `sandbox` says

[projects."firefly-engineering/toolbox"]
environment = "open"            # the repo's replaces its owner's; a list, as ["guest", "ship"], names one of each kind at most
needs = ["nix"]                 # optional: the capabilities a run needs of its machine and its environment

[projects."firefly-engineering/turnkey"]
pool = ["ash", "shirka"]        # optional: the machines its runs may go to; this one alone when absent
needs = ["claude"]              # `nix` here would cost its runs on ash their playpen (below)
isolation = ["playpen", "host"] # optional: the kinds of environment it accepts, preferred first; the kinds of its environments when absent

# Optional: a second implementer reworks a run before it is reviewed or published (§9.2); off by default.
# [projects."arbora-partners/IaC".stages.rework]
# tier = "complex-implementation"              # the second implementer's (the record's own by default)
#
# Optional: the review stage in full.
# [projects."arbora-partners/IaC".stages.review]
# tier = "quality-review"                       # the reviewer's tier (the default)
# rounds = 2                                    # reviews per run; the last is never answered (the default, §9.2)
# docs = ["DESIGN.md", "AGENTS.md", "GLOSSARY.md", "docs/adr"] # the design documents it is given, as trunk has them (the default)

# [stages]
# opt_out_label = "no-stages"   # an issue with this label runs no optional stage (the default); "" is none

# Optional: an override, only for a project that breaks the convention.
# [projects."arbora-partners/IaC"]
# path = "~/work/IaC"           # its checkout, instead of <root>/<owner>/<repo>
# workspace = "infra"           # its workspace's label, instead of finding it (§9.2)
# accounts = ["claude", "antigravity"]  # overrides the owner table's perimeter for this repo
# publish = { deny = ["nix/**"], max_lines = 500, format = ["nix", "run", "{trunk}#formatter.aarch64-darwin", "--"] }

# Optional: the developer's library of devshells, for a sandboxed run of a project with no flake (ADR 0025).
# [sandbox_devshell.go]
# flake = "github:firefly-engineering/toolbox#go"   # any flake reference; its fragment names the devshell
# markers = ["go.mod"]                               # picks it when one is a file at the root of the project's trunk
# [sandbox_devshell.base]
# flake = "github:firefly-engineering/toolbox#base"  # no markers: when no entry with markers matches
# always = true                                      # every sandboxed run but a reviewer's gets it too, behind the others

# Optional: a cheap model that decisions about a run are put to (§9.4, ADR 0030); off by default.
# [decisions]
# backend = "claude"            # "gemini" or "claude": the one of the two tables below that is used
# timeout = "1m"                # of one decision (the default)
# worth_reworking = 0.8         # ask it before a rework: the least probability an answer needs; not asked when absent
# nothing_new = 0.8             # ask it after a review that answers a response, likewise
#
# [decisions.gemini]            # a Gemini Decision model, billed by the token; every key is required
# model = "gemini-decision-2"
# api_key_command = ["op", "read", "op://Work/Gemini/api-key"]  # prints the API key
# usd_per_million_tokens = 0.10 # the model's price for input tokens, by which the spend is counted
# max_usd_per_month = 5.0       # the cap
#
# [decisions.claude]            # a one-shot of a Claude model on the subscription; every key is required
# command = ["claude"]          # the claude command, an argv; the one-shot's own flags follow it
# model = "haiku"
# max_calls_per_day = 50        # the cap

# Optional: one table per Linear workspace, keyed by its URL key (linear.app/<workspace>).
# [linear.acme]
# api_key_command = ["op", "read", "op://Work/Linear/api-key"]  # prints its personal API key

# Optional: one table per Jira Cloud site, keyed by its name (<site>.atlassian.net).
# [jira.acme]
# email = "ann@example.com"                                      # the account the token belongs to
# api_token_command = ["op", "read", "op://Work/Jira/api-token"]  # prints its API token
# trusted_authors = ["jira:712020:0a1b"]                          # optional: accounts besides email's whose words are yours; bosun reads them from here
```

`[dashboard] surfaces` lists the **surfaces** that are on ([ADR 0031]), from `obsidian` (the
dashboard's files, the day sections and the ▶ links) and `terminal` (`worklog dash`). What a surface
that is off leaves out is in [§4.6]. An empty list turns both off, for a developer who has `attention`
and the tools only. With the key absent both are on, and `worklog config check` of a file says once, in a
`notice:` line that fails nothing, that the key can state it; nothing else mentions it. An unknown
name, and one listed twice, are load errors.

Rex is the multiplexer agents run under ([ADR 0012]), and every section describes it: a
**workspace** is a rex session, a **tab** a window and a **pane** a block.

A **harness** is `[harness.<name>]`: a `kind`, the name rex reports for its agent's
foreground process; an optional `command`, the one word typed to
start it, `kind` when absent or empty (a wrapper such as `agy`, which execs the process
`antigravity`); its `args`, which every model it serves shares; an optional `account`, the login
it draws on, `kind` when absent, so the quota of every harness of an account is paced together
([ADR 0020]); and, for kind `antigravity`, an optional `trust_file`, the settings file agy keeps
its trusted folders in, to which a `fresh` dispatch adds its checkout ([§9.2]); it has no default,
and unset, agy asks about each new checkout and its agent waits on the answer. `sandbox =
"playpen"`, deprecated, runs inside playpen ([ADR 0025], [§9.2]) every `fresh` dispatch on the harness
whose project names no environment, with no default one (below); only
kinds `claude` and `antigravity` may set it, nothing is sandboxed by default, and a session's agents
are never wrapped. `worklog config check` and `refresh` warn of it, in one line that names every harness that sets it, and `[projects] environment` as what takes its place for every project. A sandboxed antigravity harness runs on playpen's session phantom ([§9.2]);
its account needs a `model_minter` and a `github_minter`, as a claude one does, and
quartermaster names no minter itself. Its `trust_file`, if set, is not edited by a sandboxed dispatch:
the checkout is trusted in the profile's own settings file ([§9.2]).
`sandbox_command`, optional with `sandbox` or an environment of kind `playpen`, `vm` or `container` only (the runs of the last two are reviewed in the default playpen, below), is one word, as `command` is: the program of a
launch inside the sandbox (a worker's or a reviewer's). Absent or empty, `command` serves both.
With it set, `command` is what every unsandboxed launch runs (a session dispatch, a send that
spawns an agent, a `fresh` dispatch that is not sandboxed, the review tab), so it can be
the developer's wrapper that loads their plugins while the sandbox runs the bare binary, whose
grant does not cover what a wrapper execs. The preflight, the policy's grant of the program and
`sandbox_toolchain` apply to the sandboxed program. rex waits for an agent by the foreground
process's status, not by the word typed, so a wrapper must `exec` the agent, as `agy` does.
`sandbox_args`, optional likewise, is a list of arguments added only to a sandboxed
launch of the harness (a worker's or a reviewer's), after the harness's `args` and before the
channel's `args`; nothing unsandboxed (a session agent, a `fresh` dispatch that is not
sandboxed, the review tab) ever gets them. It has no default, and quartermaster adds no permission
flag of its own. `sandbox_toolchain`, optional likewise, is a list of absolute paths (`~` expanded)
every policy generated for the harness grants read-only as toolchain roots, beside its program:
for a launcher, as Homebrew's `agy`, whose real binary lives elsewhere. It has no default. A program or a path of `sandbox_toolchain` that leads into the nix
store needs no such list: it is granted with its closure ("What a program needs of the nix store", below). Both keys are of
this machine: a sandboxed launch on another takes neither path from here ("What a playpen on another machine runs", below). `[playpen] command` is the playpen executable, a path or a name looked up on `PATH`,
`playpen` when absent; on another machine it is what that same paragraph says.

An **environment** ([ADR 0032](adr/0032-a-run-works-in-an-environment-and-playpen-is-one-kind.md)) is
`[environment.<name>]`, a place a run's agent works, which a project or an owner names with
`environment = "<name>"`, the repo's replacing its owner's. `[projects] environment = "<name>"` is the
**default environment**: that of every project that neither names one nor has an owner that does, a repo no
table covers included, so none is left on the host by being left out. Each of the three takes a list too,
`environment = ["<name>", "<name>"]`, with at most one environment of each kind, and replaces the level below it
whole: a run works in the one of the kind it is isolated as ("machine", below), so that one project can have guests on one machine and
containers on another. It holds on every harness, where a
`sandbox` key speaks for its own alone: with a default of any kind but `host`, a run of such a repo no longer starts on a
harness that kind cannot run (one of kind `omp`, say), which ran it on the host before. A repo or an owner that
needs such a harness names an environment of kind `host`. All that is said below of the
environment a project names holds for one it takes by default, but for one thing: an owner's `isolation`
is not dropped for it. None is configured or named by default.
Its `kind` is one of four:

- `playpen`: the sandbox above. Its one key, `command`, is its playpen executable, `[playpen] command`
  when absent. What else it takes stays where it is: a harness's `sandbox_args`, `sandbox_command` and
  `sandbox_toolchain`, its account's minters, a project's `sandbox_checkout` and `sandbox_devshell`.
- `host`: no boundary. The agent runs as the developer, publishes its own work, and goes through no
  optional stage; on another machine than this one it is published from here instead, and goes through them all (below). It has no key of its own.
- `vm`: a virtual machine for each run, a Linux guest of [Tart](https://tart.run)'s, with nix inside and
  an open network ([§9.2]): what runs there can send its two tokens anywhere, so it is a weaker boundary
  than playpen ([ADR 0032]). It runs harnesses of kind `claude` alone. Its keys are `base`,
  `<flake>#<name>`, the `nixosConfigurations` entry, made with `lib.mkGuest` (below), that its guests are installed from;
  `ssh_key`, the absolute path (`~` expanded) of the private key that reaches a guest, with its
  public half beside it as `<ssh_key>.pub`; `ssh_user`; `memory_gb`; and, optional, `disk_gb`, 80 when
  absent, and `builders`, nix's option of that name for the base's build, `""` for this machine's own
  builder, nix's own setting when absent. The first four have no default, and `worklog config check`
  names each one missing. A flake on this machine is named in `base` by its absolute path, with no `~`.
  A changed `base`, key or `disk_gb` makes a new base, and so does a worklog that installs one another way; `base` is compared as
  it is written, so pin a revision in it and change that to take a new one: `worklog environment prepare`
  warns of one with none as it makes the base ([§9.2]).

  This flake's `lib.mkGuest { sshUser, modules ? [ ] }` makes that configuration, in a flake of yours:
  [`examples/guest/flake.nix`](examples/guest/flake.nix) is one, whole. `sshUser` is the
  environment's `ssh_user`, and `modules` are NixOS modules. It calls the
  [devbox](https://github.com/firefly-engineering/devbox) that this repo's `flake.lock` pins, the one the
  worklog is written against, with that devbox's nixpkgs, for `aarch64-linux` under Tart, and
  adds the user, git, jj, nix's flakes, NetworkManager and the caches of `devbox.nix.substituters` and
  `devbox.nix.trustedPublicKeys`. **A guest is that whole configuration**, your modules included: devbox's
  installer first installs a small system of its own, which the base is then switched from ([§9.2]).
  `ssh_key` is the only way in: the configuration lets in the public key whose path is in
  `DEVBOX_PARENT_PUBKEY`, which the worklog sets as it builds, under `--impure`, and it has no password login,
  for root neither, and no mutable users, so a password is one your modules configure, for the console or sudo. Its user has sudo with no password. A base whose sshd takes passwords, or whose sudo asks for one, because a module of yours says so or the `lib.mkGuest` is an older one, is not kept ([§9.2]). Evaluated without that variable, it lets nobody in.
  `devbox.vm` is not read: `memory_gb` and `disk_gb` are.

  **The harness is the guest's own**: the worklog installs none. A harness's program (the last part of its
  `sandbox_command`, else of its `command`, or its kind's) must be on the `PATH` of the project's devshell in
  a guest, from the devshell itself or from the guest's system: the example adds one through `modules`, from a
  `nixpkgs-unstable` of its own. **It must report its status by OSC 7501** ([ADR 0012]): rex sees an agent behind
  `ssh` by that alone. One that reports none is given up on after the start patience, though it may sit at its
  prompt, and the dispatch fails with `did not start` and a hint that this may be why. Nothing checks it before:
  Claude Code 2.1.220 reports none, and 2.1.358 does. What a template can run is listed once, as it is made, and
  a new agent whose harness is not in the list is refused as one whose template is not ready (below).

- `container`: a Docker container for each run, with nix inside, on a Linux machine, this one or another ([ADR 0037](adr/0037-a-container-is-a-kind-of-environment-that-playpen-supervises.md), [§9.2]). playpen starts it and
  stays outside as its supervisor, so the agent has phantoms for its tokens, and playpen's proxy is its only way out, to any
  destination but the machine itself. It shares the machine's kernel, so it is a weaker boundary than a `vm`: accept it on a machine that holds no private
  data. It runs harnesses of kind `claude` alone. Its keys are `base`, which has no default, and `command`, as `playpen`'s.
  `base` is `<flake>#<name>`, a package of the flake, for the system of the machine that the runs are on, which builds it: a flake on a disk is named by its absolute path there. It is
  compared as it is written, as a `vm`'s is, so pin a revision in it.

  This flake's `lib.mkContainer { pkgs, packages ? [ ], nixConf ? "" }` makes that image, in a flake of yours:
  [`examples/container/flake.nix`](examples/container/flake.nix) is one, whole. `pkgs` is a Linux package set, `packages` is what a container has beside
  nix, git and jj, and `nixConf` is more lines for its `nix.conf`. **The harness is the container's own**, as a guest's is: its program, by the last part of
  its `sandbox_command` or `command`, must be in `packages` or in the project's devshell, as must git, and jj for a jj project. What a container can run is
  listed as its volume is made, and an agent whose program is not in the list is refused as one whose volume is not ready. A harness's `sandbox_toolchain` and a project's `sandbox_devshell` say nothing of a container.

  The machine declares `container`, and `nix` for a project that needs it, as nix there builds the image. Its Docker must be a rootful daemon, as playpen's proxy can listen
  on the networks of no other, which its user may use, and playpen must be on it. Its firewall must let containers reach the machine itself, where that proxy listens on a port of each run's own: NixOS's drops this by default. The worklog installs none of these. Its preflight fails for `container` when one is missing,
  when Docker does not answer (within ten seconds on this machine) or is rootless, and when the machine is no Linux one, and a run goes to another machine of its pool meanwhile.

The environment a project names, of several the one of the kind that a dispatch gets, decides for its `fresh` dispatches, whatever a harness's
`sandbox` says: under `playpen` every one is sandboxed, on the channels whose harness playpen can run
(kind `claude` or `antigravity`, its account with both minters) and no other; under `vm` likewise, on
those of kind `claude`, as `antigravity`'s token lasts an hour and nothing renews one in a guest; under `container` on the same, as `antigravity` starts through a wrapper that names programs of the machine; under `host` none is, not
even on a harness that sets `sandbox`. A project that names none, with no default environment, has each run follow its harness's
`sandbox`. A session's agent is in no environment, and records none.

**An open run keeps the environment it was claimed in**, whatever the config says later. Every `fresh` claim
writes it on the record as `environment` ([§4.5]): the name, or, with none named, `+sandbox` for a run its
harness's `sandbox` put in the default playpen, or `+none` for one with no boundary. No environment can be
named so. Whether the run is sandboxed, where its later agents (rework, response, and a refused run sent
back) are prepared, where its work is collected and its checkout removed (a spare one, `spare_ws`, by its own
`spare_environment`), and whose `max` counts it, all go
by that value; its project's `needs` are not asked of it again. A new `fresh` dispatch of the record, any
but a send back, writes the environment it gets by the config as it is then. Only the name is recorded, so an edit of the
`[environment.<name>]` table reaches the open runs. The stages a run goes through are its project's in the
config as it is, but for a review: **a sandboxed run claimed with a review stage keeps it**, whatever the config
says later. The claim records that alone, as `review_owed` ([§4.5]); the review's `tier`, `rounds` and `docs` are the
config's, or the built-in defaults when the stage is gone. So the open runs of a project moved to the host, which has
no stages, are reviewed but not reworked. A new `fresh` dispatch decides it anew; a send back keeps it, and
owes one too when the refused run was at its review, or answering one, with no `review_owed`. When the
reviewer cannot be started the run is not published, and `refresh` says why at each look; `worklog publish --force`
publishes it, and the opt-out label spares it the review as any other. A record with no `review_owed` follows the
config; one that was at its review, or answering one, when the stage went is refused at gate `review`
([§9.2]). A `+sandbox` run
does not depend on the `sandbox` key: like every run whose record says it is sandboxed, its later agents and
its reviewers run on any harness playpen can run.

A recorded name the config no longer has is refused: no other environment takes its place. Its agents are not
started, its report is not read, its changes are not published and its checkout is not removed. `refresh`
warns of it once per environment, naming the record, the environment and what is held up (the report, the changes
and the checkout of an open run, the checkout alone of any other), until the table is back or a new dispatch
replaces the run. So it is on another machine too, where such a run's tokens are not renewed either, and `worklog renew` says so.

A record with no `environment`, from before the key, has its run follow the config as it is. When the config
no longer sandboxes such a run, or the recorded environment of any is made `kind = "host"`, its report is not
read, and `refresh` warns once it has a report not applied yet, or waits on the publisher.

A **reviewer** (§9.2) always works in a local playpen, as it only reads: its run's own environment
when that is a playpen, named or by a harness's `sandbox`, else the default playpen, of `[playpen]
command`, which is there whatever the config names. When the run or its project names an environment,
the reviewer runs on the channels whose harness playpen can run, whatever a harness's `sandbox` says.
The project's `needs` are not asked of it. No key chooses its environment.

`max`, for any kind, is deprecated: a machine's `max` (below) takes its place, and nothing reads it once a
`[machine.<name>]` is this machine; `worklog config check` and `refresh` warn of each, naming the machine's `max` and `max_by`.
Until then it caps the runs with an agent running in the environment, whatever their projects:
the records bosun's caps count ([bosun.md](bosun.md#dispatch)). A `fresh` dispatch over it is refused
before anything is made, naming the runs that hold the places. Such dispatches are made one at a
time ([§7]), so two never take the last place. The later agents of a run (rework, review, response) are counted
while they run and are never refused, as the run they finish is in already; so a run between two
agents, which holds no place, may bring the environment over its cap when it goes on. A reviewer is counted in the
environment it works in. When its run's environment is not a playpen, that is the default one,
which has no cap, and the run holds no place in its own meanwhile.
A `vm`'s cap counts runs so too, and not the guests that are up. A guest is stopped once its run is published, or waits on you with its tab closed, and no agent is
in it ([§9.2]), so open pull requests and such waits hold none of the host's memory. One whose run waits on you with its tab open, or is being reviewed or
waits for its publisher, is up with no place, as is a first implementation's while it is reworked: nothing bounds how many of those there are.

`[prepare]`, optional, is how what runs start from is kept up with nobody asking ([§9.2], [ADR 0036]). `auto` (true by default)
has bosun's ticks prepare it once work waits for it and remove what nothing uses; false leaves both to the developer, and the other key does nothing.
Set it to false when you run no bosun: nothing else acts on true, so nothing would be prepared by itself, and the old templates that the end of a guest
deletes with it off would stay until a preparation by hand.
`keep_unused` (`"24h"`), a
positive Go duration, is how long an image, or a container's volume, that nothing can use stays.

An environment may have to be prepared for a project first: a `vm` whose template for the
`flake.lock` of the project's trunk is not made ([§9.2]), whatever older one there is, is not ready for it, nor is a `container` whose volume for it is not, nor a playpen on
another machine where the devshell of the project's own flake is not built for that `flake.lock`. A playpen on this machine and the host
always are, and so is a playpen elsewhere for a project whose devshells are all flake references, which the launch builds. A new agent there, of a `fresh` dispatch or of a later stage of a run, is refused before
anything is closed, made or claimed, and before the environment's cap, or the place on the chosen machine, is counted, with an error that names `worklog
environment prepare <name> <owner/repo>`, or for a playpen elsewhere `worklog environment prepare --machine <machine> <owner/repo>`.
Another machine is asked whether the closure kept for that lock and its store path are there, and runs no nix for that (what a program needs of its nix store is asked by the preflight and the launch, below); one that does
not answer is refused as not reachable, never as not prepared. A pool with no machine free is refused for that first. It is a wait, not a failure: bosun holds that project alone
([bosun.md](bosun.md#caps)), and a run whose rework, response or rebase is refused so stays as it was, is named in the `waits` of
`refresh`'s result (`item`, `ref`, `repo`, `environment`: the one it was claimed in, `machine`: the one to prepare, when it is another than this, and `reason`: the refusal) and in a warning, and is tried again by
each one; bosun raises the project's `template` event from it, as for a dispatch. One whose agent starts in the
environment its record names is in the result's `started`, with the same fields (`machine` is the record's, left out for a bare host), and bosun may close the event from it. A reviewer, always in a playpen, never waits for it. Should
the lock change after that check, the agent's preparation refuses with the same error. A `vm` is not ready
either when its template lacks the harness's program: the error then says how to add it. This is asked here
and not by `preflight`, which is given no project, while each project has a template of its own. A run that
has its guest already waits for neither. Its guest must have the program all the same, by the list of the template it was cloned
from: a later agent whose channel is another harness's, which it lacks, is refused at the same point, and no preparation changes that.

A project's `needs`, likewise inherited, lists the **capabilities** a run must have, from a closed list:
the systems `linux` and `macos`, the architectures `x86_64` and `aarch64`, `nix`, the kinds of environment
and the names of the configured harnesses. One question answers a need, of the machine and the environment
together: the machine has to declare it, and the environment to let it through. So `nix`, to evaluate and build
with nix, is not had in playpen, which does not allow it, and is on the host; and a kind of environment is
had only by a run in one of that kind. A harness that is needed is one the machine must have, and does not
choose what the run starts on. What a machine declares does: a run, and each later agent that works in its
checkout, starts only on a harness its machine declares. A machine that declares no harness has not said,
and any may start there. A reviewer, which always works on this machine, is not held to it. With no machine configured this one has nix, every kind of environment and every
harness, and no known system or architecture, so a need of one is refused until a `[machine.<name>]` declares it.
Without an environment, a run that its harness sandboxes is held to playpen's allowances. A
dispatch whose environment lacks a need is refused before anything is made.
`worklog config check` reports each lack, for every configured project and owner and, with a default environment,
for a repo that no table covers, which it names `"*/*"`: that is no table to look for. A run whose record has no
`environment`, left from before its project named a `vm` environment, is not taken for playpen's: `refresh` keeps its checkout, and says why. Every other command still
loads such a config, so one project's mistake does not stop the others' work.

A **profile** is `[profile.<name>]`, a list of `projects` that bosun works on first when the developer
chooses it from the dashboard ([§4.6], [bosun](bosun.md#profiles)), and that the dashboard's views show alone
when the developer chooses that, apart ([§4.6], the view filter). A project may be in several, or in
none, and need not be declared here.

A **machine** ([ADR 0033]) is `[machine.<name>]`, a place runs happen: `rex`, the label of the rex host that
reaches it, absent for this machine, which one table at most is; for any other its `workspace_root`, the
absolute path of the directory there that holds its runs' checkouts; its `capabilities`, declared, and only ever checked, never
added to; and `max`, the most runs with an agent running there, whatever their environments and projects,
counted as an environment's are. A reviewer always works on this machine and holds a place there, none on its
run's. Its `max_by` caps the same runs by the kind of isolation, `playpen`, `vm`, `container` or `host`, as
`max_by = { vm = 1 }`: a run needs a place under both, and a kind left out, or 0, has no cap of its own. A run counts under the
kind it works in there, whatever named it, its project's `isolation`, its environment or its harness's `sandbox`, and a
reviewer under `playpen`. One whose environment is configured no longer counts under every kind's cap, as its kind is not
known, until its table is back or its agent ends. As `max`, these count runs with an agent at work, not guests that are up: with
`vm = 1`, a guest whose run is being reviewed, waits for its publisher, or waits on you with its tab open is up and holds no `vm` place, so a second
`vm` run may start beside it, and take its memory too. A kind's cap refuses new `fresh` dispatches alone: no reviewer, no agent of a later stage and no run sent back. A project's `pool` lists the machines its runs may go to, and its `isolation` the kinds of environment it accepts,
preferred first; each is inherited from the owner's table and replaced whole, and a project that names an
`environment` of its own and no `isolation` accepts that one's kind alone, or, of a list, the kinds of all in the list's order, whatever its owner's says. With no `pool`, or an empty one, that is this
machine, by its table when it has one, whose capabilities and cap then hold for every such project. With
no `isolation` it is the kinds of the `environment` the project names, and with neither each run's
harness says, by its `sandbox`. The project's `environment` of a kind is what a run isolated as that kind works in; with none of
that kind, `playpen` is the default playpen and `host` no environment, recorded as `+sandbox` and `+none`. A project
whose `isolation` leaves out its `environment`'s kind never works in that one. `vm` and `container` each need an `environment` of their kind, so a project that works in guests on one
machine and in containers on another names both: `environment = ["guest", "ship"]`, with both machines in its `pool`. A project that names several
environments has a dispatch choose, as one with an `isolation` does (below), when no machine is configured too.

A `fresh` dispatch chooses the machine and the isolation, before the channel and before anything is made:

1. **What it needs** is the project's `needs` and what the issue's labels add, each `needs:<capability>`, by
   `[dispatch] needs_label_prefix`, compared ignoring case; for a batch, those of every member that is not finished. The labels
   are read from the tracker then, and a dispatch that cannot read them is refused. They are not read when no
   machine is configured for the project's runs.
2. **Which machines can take it:** those of the pool that have every need under an isolation the project
   accepts, and a harness the run's tier may start on there. The run gets the first such isolation, so a
   project that needs nix and accepts `["playpen", "host"]` works on the host, and one that accepts
   `["playpen"]` alone never does. On one machine, only the project's own `needs` move a run from a boundary
   to the host: where a boundary gives those, a label it does not satisfy, or a harness it cannot run, makes
   the machine unfit instead. A label may still choose another machine, and one that offers only `host` then
   runs it bare. A project with a GitHub identity is never given `host` ("Identities", below). When none can, the dispatch fails, and says of each what it lacks.
3. **Which of them is free:** a machine at its cap is passed over, whether `max` or that of the isolation the run would
   get there, and so is one whose rex server does not
   answer within ten seconds, or whose preflight fails: its `workspace_root` is not there, or it lacks something
   it declares that the run needs, a need, its isolation or every harness the run may start on. A lack the run does not
   need holds nothing back, and a boundary that is gone is waited for, never left for the host. This machine is
   looked at in the same way when it has a name. A cap never changes how a run is isolated: with its kind full, a
   machine is full for the run, which does not take the next isolation its project accepts there, and the machine still takes
   runs of its other kinds. When the harness alone says the isolation, that kind's cap is asked once the harness is chosen, and a
   dispatch over it waits. The one with the most free slots, the lower of what the two caps leave the run, takes it, the first in the pool's order
   when several have as many, and one with neither cap on the run counts as the freest. When none is free the dispatch
   is refused with `no machine of its pool is free`, or, for a record with a checkout left, `the machine with
   its checkout is not free`, naming each machine, the kind when it is that one's cap, the count against it and the runs in the way: that is a wait, and bosun
   tells it from a failure ([bosun.md](bosun.md#caps)).

The machine's name goes on the record as `machine` ([§4.5]), and the run stays there: a run sent back goes to its own
machine, whose `max` alone is asked, and a new `fresh` dispatch of a record with a checkout left goes to the
machine that has it, in the pool still or not and whatever else its project's table says by now, and is
refused when that one can no longer take it. A run whose
machine is configured no longer cannot be sent back, and counts as one on this machine meanwhile.

**On another machine a run works in a playpen, in a container or on its bare host**, whichever its project's `isolation` names: a
dispatch that chooses one is refused, and makes nothing, when the project has no `isolation`, or would get
`vm` there. Its harness's account must have both minters, which run on this machine and never there. In a container it starts on a `claude` harness, and is otherwise as in a playpen. In a
playpen it starts on a `claude` or an `antigravity` harness, as playpen's proxy authenticates its agent; on the bare host on a
`claude` one alone, whose agent is handed minted tokens in its environment. On the bare host the harness's
`command` must be on the `PATH` of that machine's rex tabs. For a playpen `nix` must be on that `PATH`, and so must `playpen` and the harness's
program, unless that machine's table names them by an absolute path, as the next paragraph says. A playpen there never shares the project's store. Such a run goes through its project's stages as a sandboxed one does, which a bare run on
this machine does not. So a project with a `rework` or a `review` stage may accept `host` only when this machine is not in
its pool or does not declare `host`, whatever the project needs: any other config does not load. One with a GitHub
identity may accept it anywhere, as its new runs never get it ("Identities", below). A record whose checkout was left on this
machine's host goes back to it all the same, and that run goes through none. [§9.2] says how the run is made, collected and removed.

**What a playpen on another machine runs** is that machine's to say, as its paths are not this one's.
`playpen_command` in `[machine.<name>]`, optional, is the playpen executable of every playpen launch there, whatever the environment: a name
looked up on that machine's `PATH` or an absolute path there. Absent, it is the environment's `command` here, else `[playpen]
command`: a bare name as it is, an absolute path by its last element, looked up by that name.
`[machine.<name>.harness.<harness>]`, optional, has two keys, each replacing the harness's own of the same name for the
sandboxed launches there, a later stage's included. `sandbox_command` is the program, a name looked up on that
machine's `PATH` or an absolute path there; absent, it is the last element of the harness's program here (`sandbox_command`, else
`command`, else its kind), looked up by that name. `sandbox_toolchain` is the absolute paths there that the policy
grants read-only beside the program; absent, there is none. So an absolute `sandbox_command` and every
`sandbox_toolchain` path of a `[harness.<name>]` hold on this machine alone. Nothing here knows the other's home, so a `~` is refused. A table for a harness of
a kind that playpen cannot run is refused too. This machine's table has
neither a `playpen_command` nor a `harness` table, and a reviewer, which works here, always takes the harness's own. A launch on a bare host there still types the harness's `command`.
The preflight of a machine that offers `playpen` fails for a harness it declares whose program, or a path of its toolchain, is not there, naming both, and for the
playpen executable that a launch there would run, and
a run goes to another machine of its pool meanwhile. On this machine the toolchain's paths are checked so only when
its table declares the harness and `playpen` and another machine is configured. Another machine's preflight fails too for a program that is a script which runs something
the launch does not grant, naming that path: its interpreter, by its `#!` line, or, in a shell's script that only sets variables before a last, plain `exec` of an absolute path,
that path. When what the program needs of the nix store is not known (below), the failure says why, and what to mend first. What lies in the system's directories (`/bin`, `/usr` and the like) is never said to be missing, nor is what the script runs in
any other way. On this machine such a script is a warning, as every other is.

**What a program needs of the nix store.** On NixOS, or with a harness from nixpkgs, the harness on the `PATH` is a
wrapper in the nix store, whose interpreter and target are other store paths. So when the program of a playpen launch, or a path of
its `sandbox_toolchain`, leads into `/nix/store`, links followed, the policy grants the whole closure of that store path, read-only, for a worker and a reviewer
alike. The same holds for the interpreter of any launch script quartermaster generates for a playpen launch (such as `agy-phantom`'s `/bin/sh` for antigravity, [§9.2]): the policy grants it as it resolves on the machine where the run works when it lies outside the system's directories, and its whole closure when that leads into `/nix/store`, with no `sandbox_toolchain` needed (naming `/bin/sh` there is still harmless); a system `/bin/sh`, as on macOS, adds nothing. The closure is asked of nix on the machine where the run works, this one or another, with `nix path-info -r` (the paths `nix-store --query
--requisites` gives), by whichever of the preflight and the launch comes first, and is kept with the devshells' closures: each store path is asked for once, as its closure
never changes. A machine whose table declares no `nix`, or whose store does not answer within 30 seconds, is granted the program and its toolchain alone, and
the preflight warns that what the program needs is not known; on another machine, a wrapper whose interpreter or target is a store path then fails it, as above. For a generated launch script that runs on the launch machine, preflight fails on any machine when its interpreter (`agy-phantom`'s in a playpen, or the bare-host token wrapper `launch`'s on another machine) cannot be resolved there or, in a playpen, leads into `/nix/store` with an unknown closure unless the launch already grants it (as by `sandbox_toolchain`), naming the script and the path; the `#!/bin/sh` launch scripts written for a `container` or a `vm` guest run inside the image or guest under its own `/bin/sh`, so host grants and host preflight do not apply to them. A program that is in no store is granted as it is, with its `sandbox_toolchain`.

`worklog config check` names each project whose needs no machine of its pool could give, each with a tier no
machine of its pool has a harness for, and each whose runs another machine would isolate by none of `playpen`, `container` and `host`: a
dispatch there is refused rather than given the next isolation. It names each machine with a `rex` and no
`workspace_root` too. It warns of each machine on which a
project's own `needs` cost its runs a boundary that its `isolation` prefers to `host` and the machine offers, of each
harness whose sandboxed program is an absolute path here and which another machine that offers `playpen` would look up by its name, as its
table names none, of each playpen command, `[playpen]`'s or an environment's, of which the same holds, of each `playpen_command` and
`[machine.<name>.harness.<harness>]` that nothing reads, as that machine offers no `playpen` (nor, for the first, a `container`) or starts no
sandboxed launch of that harness, and of each
project whose identity has its fresh dispatches refused, with the tiers ("Identities", below).

`[dispatch.unattended_label_prefixes]`, optional, maps each unattended agent role — the stage names
of the shared vocabulary that run an agent, plus triage (`implement`, `rework`, `review`, `respond`,
`triage`) — to the prefix put before a space on the label of any tab started for that role
([§9.1], [§9.2]). Absent keys take their built-in defaults (`implement = "🤖"`, `rework = "♻️"`,
`review = "🔍"`, `respond = "💬"`, `triage = "🏷️"`); setting a role to `""` turns its prefix off
without affecting any other role. `[dispatch] unattended_label_prefix`, optional, stays and sets
the `implement` role's prefix (leaving the other roles at their defaults); `unattended_label_prefixes.implement`
wins over it when both are set.

`[bosun] wake`, optional, is an absolute path (`~` expanded): a verb the developer runs by hand
that changes a record or publishes writes that file, which starts [bosun](bosun.md#pace)'s next
tick at once. `--no-wake` turns it off for one call, which bosun's own calls pass. The MCP
server's tools never write it.

`[refresh] kept_tab_after`, optional, is a positive Go duration (`"15m"` by default): how long a
`DONE` or `DROPPED` record's tab may stay open because its agent is `working` or `blocked` before
`refresh` names it in `kept_tabs` ([§9.2]).

`[refresh] blocked_after`, optional, is a positive Go duration (`"2m"` by default): how long a
sandboxed, unattended record's pane must report `blocked` before `refresh` sets `blocked: true`
and `attention` lists it in `in_session` ([§6], [§9.2]). Before that it reads as working, so
self-expiring prompts do not alert the developer. An attended or unsandboxed agent is listed at
once.

`[refresh] held_after`, optional, is a positive Go duration (`"30m"` by default): how long a
publish must stay [held for the signing agent](#92-task_dispatch) before it is the developer's to
resolve. Before that it is only shown as held, so a screen locked for a short while raises nothing.

`[publish]` holds the **publisher**'s gates (§9.2) for every project: `deny`, path globs no
published change may touch (`internal/glob`: `path.Match` per segment, `**` spans directories);
`max_files` and `max_lines`, the most files the changes may touch and lines they may add and
remove, 0 or absent for no limit; `conflict_rounds`, how many times a run whose first publish would
conflict with trunk goes back to its worker to be rebased (§9.2), 2 by default, and 0 for never; `coauthors`, the addresses a published commit's
`Co-authored-by:` trailer may name, none by default (the publisher drops any other, §9.2);
`mentions`, the GitHub logins a published commit's message may `@mention`, `me` for the
developer's own (read with `gh api user` when a message holds a mention), `["me"]` by default
(the publisher removes any other `@name`, §9.2); `followup_label`, `[publish]` only, the label of the
issues filed from a worker's follow-ups, `from-agent` by default, which may not be a triage state
label (bosun reads it through `worklog note projects`).
`.github/workflows/**` is denied whatever the config says: a
workflow runs with the repository's secrets. A project's own `publish` table adds its `deny`
globs, `coauthors` and `mentions` to these, overrides the limits and the `conflict_rounds` it sets, and may name `format`, the project's formatter: an
argv, its first word looked up on `PATH`, run in a scratch checkout of each change before it is
signed. `{trunk}` in a word is a scratch checkout of the project's trunk, so the formatter is
built and configured from merged code, never from the change (for a flake's formatter, `nix run
{trunk}#formatter.<system> --`). Nothing is formatted by default.

A run goes through **stages** ([ADR 0029](adr/0029-a-run-goes-through-stages-and-every-loop-is-counted-in-code.md)):
implementing and publishing always, and those a project's or an owner's `stages` table names, each
running when its table is there, and a review also for a run claimed with one, below (a repo's `stages` replaces its owner's; an inherited
`publish.review`, below, still counts). The optional stages are `rework` and `review` (§9.2). The
rework's `tier` is its second implementer's, the record's own by default; one that is set needs a
channel that is sandboxed for the project, by its environment or by a harness that sets `sandbox`, or, for a project
whose `isolation` accepts another machine's `host`, one that can work there. The review's `tier`, `quality-review` by default, is the reviewer's, so a model that
may run it needs a channel that is sandboxed for the project too, or, for a project that accepts another machine's `host`,
one playpen can run. A project with a GitHub identity never gets a `host`, so for one these are the channels of a boundary it accepts. Its `rounds`, 2 by default and at
least 1, caps the reviews of a run: a response (§9.2) may follow every review but the last, which
only blocks when an earlier one was answered (the final review, §9.2). Its `docs` are the design documents
the reviewer is given, files or directories relative to the repository's root, `DESIGN.md`,
`AGENTS.md`, `GLOSSARY.md` and `docs/adr` by default, those that exist. `publish = { review = true }`, the
deprecated form, is read as the review stage on, and `worklog config check` and `refresh` warn,
naming `stages.review`. An issue carrying `[stages] opt_out_label`, `no-stages` by default (compared
without case; `""` is none), runs no optional stage; a batch runs none only when every member's
issue carries it.

A **model** is a `[[model]]` entry ([ADR 0024]): a `name` for a model at an effort, such as
`opus-high`, and its `channels`. The entries are in rank order, weakest first. A **channel** is
one way to run the model: a `harness` (a key of `[harness]`), the `args` that select the model on
it, which follow the harness's own, and, for an antigravity harness, a `pool`, one of `agy
usage`'s groups, to count only that group's windows (empty counts every group). A channel's
**quota** is its account's pool: the claude login, or one `agy usage` group. A channel names its
pool; no pool is derived from `agy usage`'s prose. `[tier_minimum]` maps a work item's tier to the
name of the weakest model that may run it, and any model ranked at or above it qualifies; a tier
it does not list, and an item with no tier, go to `default`. `[quota] pace_margin` is the
fraction of a window's allowance a quota may be ahead of the pro-rated line and still have
headroom; 0 is the line itself. `[quota] grace` is a fraction, 0 to 1, default 0.05: usage up to it
always has headroom, however little of the window has gone by; 0 turns it off. The built-in
defaults are one harness, `claude` (kind `claude`, no
args), one model, `default`, with one channel on `claude` and no args, and `[tier_minimum]` naming
only `default = "default"`: with no user harness, model or tier table, every tier runs on claude.
A user file's `[harness.*]` replaces the whole built-in harness set, its `[[model]]` the built-in
model list, and its `[tier_minimum]` the built-in minimums; fields never merge inside a table.
After merging, each of these is a load error:

- `[tiers]` is present: "`[tiers]` is gone: list your models in `[[model]]` ... and name each
  tier's weakest model in `[tier_minimum]`";
- a harness has a `pool`: it is gone, and the channel that draws on the pool names it;
- `[tier_minimum]` has no `default`;
- a `[tier_minimum]` key is neither `default` nor a tier of the list cut from the worklog skill's
  `## Tiers` table ([ADR 0005]); the error lists the valid ones;
- a `[tier_minimum]` value names a model that is not defined;
- a model has no channels, a name that does not match `[a-z][a-z0-9_-]*`, a name used twice, or a
  name ending in `-<k>` for k of 2 or more (it would read as an agent's counter);
- a channel names a harness that is not defined;
- a channel has a `pool` and its harness is not of kind `antigravity`;
- a harness and a model that, joined as `<harness>-<model>`, name an agent another channel's
  harness and model name too;
- `quota.pace_margin` or `quota.grace` is not a fraction, 0 to 1;
- a harness has no `kind`;
- a harness has a `trust_file` and is not of kind `antigravity`;
- a harness's `sandbox` is any value but `playpen`, or is set on a kind other than `claude` or `antigravity`;
- a harness has `sandbox` and its account has no `model_minter` or no `github_minter`;
- a harness has `sandbox_args`, `sandbox_command` or `sandbox_toolchain`, no `sandbox`, and no
  environment of a kind but `host` is configured; a `sandbox_command` has whitespace; a path in `sandbox_toolchain` is
  not absolute;
- an `[environment.<name>]` has a name that does not match `[a-z][a-z0-9_-]*`, a `kind` that is none
  of the four, a negative `max`, a `command` and another kind than `playpen` or `container`, or a key of kind `vm`'s, `base` aside for a `container`,
  and another kind; a `base` is not `<flake>#<name>` or names a flake by a relative or `~` path, its `ssh_key` not absolute, its `ssh_user`
  no login, or its `memory_gb` or `disk_gb` negative;
- a project's or owner's `environment`, or `[projects] environment`, is an empty list, names no `[environment.<name>]`, one twice, or two of one kind, or its `needs` has one that is
  no capability;
- a `[machine.<name>]` has a name that does not match `[a-z][a-z0-9_-]*`, a `rex` with whitespace or that starts
  with `-`, an unknown or repeated capability, a negative `max`, or a `max_by` with an unknown kind, a negative value or a kind
  that its `capabilities` leave out; two have the same `rex`, or none; it has a `playpen_command` and no `rex`, or one that has whitespace or is a path that is not absolute; it has a `harness` table and no `rex`, or one that
  names no `[harness.<name>]` or one of a kind other than `claude` or `antigravity`, whose `sandbox_command` has whitespace or is a path that is not absolute, or whose `sandbox_toolchain` has one that is not; or, with a machine
  configured, a harness has the name of another capability;
- a `[profile.<name>]` has a name that does not match `[a-z][a-z0-9_-]*` or is `none` or `off`, no `projects`, or
  one that is neither `owner/repo` nor `<owner>/*`;
- a project's or owner's `pool` names no `[machine.<name>]`, or one twice; its `isolation` is empty, has an
  unknown or repeated kind, has `vm` or `container` with no `environment` of that kind, or has `host` for runs with a `rework` or a
  `review` stage when this machine is in the pool and offers `host` (with no `[machine.<name>]` of its own, it does);
- a project's or owner's runs may be isolated by `playpen`, by its environment or its `isolation`, which leaves a tier with no channel in its
  perimeter that playpen can run (the default perimeter too, when the default environment is a `playpen`), or its environment, its own or the default, is of kind `host`, or, of several with no `isolation`, one is and this machine, in its pool, offers `host`, and its runs have a `rework` or a `review`
  stage (`stages = {}` turns off an owner's, but not its deprecated `publish.review`);
- `dispatch.needs_label_prefix`, `dispatch.unattended_label_prefix` or any value in `dispatch.unattended_label_prefixes` holds a control character or a newline, or `dispatch.unattended_label_prefixes` has an unknown role key;
- `playpen.command` is empty;
- `prepare.keep_unused` is no positive duration;
- a `[sandbox_devshell]` entry has no `flake` or an empty marker, or a project's `sandbox_devshell`
  has an empty item or names (lowercase letters, digits and `-`) no entry;
- a project's `sandbox_checkout` is any value but `clone` or `workspace`, or is `workspace` on an
  `owner/repo` whose checkout is there and has no `.jj` (a repo only an `<owner>/*` table covers
  is refused by its dispatch instead);
- a `deny` glob of `[publish]` or a project's `publish` is not a valid glob, a `max_files` or
  `max_lines` is negative, a `conflict_rounds` is, a project's `format` is empty or has an empty first word, or
  `[publish]` has a `format` (a formatter is a project's);
- `[publish]` has `review` (a review is a project's or an owner's), or a project's `publish` sets
  `review` and no model that may run tier `quality-review` has a channel that is sandboxed there;
- one `account` is named by harnesses of two kinds;
- a harness is named as another's later agent, `<other>-<k>` for k of 2 or more (an agent's name
  carries its harness's, so the two could not be told apart);
- a harness `command` has whitespace: it is one word, and its arguments go in `args`;
- a harness name does not match `[a-z][a-z0-9_-]*`;
- `[harness.worker]`: "`[harness.worker]` is gone: name your harnesses, list your models in
  `[[model]]` ...". `worker` is a reserved name;
- an `[account.<name>]` table or a project's `accounts` entry names an account no harness draws on;
- an `[account.<name>]` has a `usage_command` or a `token_command` and the account is not of kind `claude`, or either is empty or has an empty first word, or the account has both;
- a perimeter (the default non-reserved set, an `<owner>/*` table or a configured project) leaves
  any tier (`default` or any tier in the worklog skill's `## Tiers` table) with no model at or above
  its minimum that has a channel inside it; the error names the project (or default perimeter) and
  the tier;
- a `[projects]` key is neither `root`, `environment`, `owner/repo` nor `<owner>/*`.

An `[account.<name>]` table sets properties of an account a harness draws on ([ADR 0024]):
`reserved = true` restricts the account to projects whose `accounts` lists it, so a held personal
tier never falls back onto a reserved work subscription. An optional
`usage_command = ["<program>", "<arg>", …]`, valid for an account of kind `claude` only (`agy`
already has `agy usage --json`), reads the account's usage without a live session
([ADR 0020], [ADR 0025]): never a shell line, its first word is looked up on `PATH`, and
quartermaster ships no such command and no default (the program and whatever credential it reads
are the developer's). **Contract:** the command runs outside any sandbox, bounded by a 30s timeout,
and prints one JSON object on stdout in the shape Claude Code's status line uses
(`{"rate_limits": {"five_hour": {"used_percentage": 11, "resets_at": 1797857400}, "seven_day": {…}}}`),
which `quota.ParseStatusline` already reads. A valid output is kept in the cache directory with
`quota.Record` and read back as usual; the command is skipped when the kept reading is younger than
one minute. A non-zero exit, timeout or unparsable output keeps nothing, so the last kept reading
stands (from the command or from a status line), and when the account ends up unknown the failure's
reason is in the verdict. The status-line path stays: `worklog quota record --account <name>` works
for accounts with no command and as the fallback. In place of `usage_command`, an account of
kind `claude` may set `token_command = ["<program>", "<arg>", …]`, which prints the
subscription's OAuth token: quartermaster then reads Claude's usage endpoint itself, which is
undocumented and may change ([`docs/bosun.md`](bosun.md#quota)).
`model_minter` and `github_minter` are argvs playpen runs outside the sandbox, on every launch, to
mint the account's model-API token (claude's, or the Google access token behind agy's session
phantom, as playpen's `playpen-minter-agy` reads it from the host's own agy login) and a
read-only GitHub token ([ADR 0025]); a sandboxed harness's account needs both, of either kind.

**Identities.** An `[identity.<name>]` is a GitHub login, with the name, email and signing key of its commits.
A project or an owner names one as its `identity`, a repo's own over its owner's; `identity = ""` in a repo's
entry is the developer's default, whatever its owner's table names. With none, its work is done as
the developer's default, and runs the commands it would with no identity in the config. `gh_config_dir`, `name`,
`email` and `signing_key` are all required, since what one left out would be the default identity's. `~` is
expanded in `gh_config_dir`, and in a `signing_key` that starts with `~/`; the signing backend stays that of the
developer's jj config. Under a project's identity:

- every `gh` call about it runs with `GH_CONFIG_DIR` set to `gh_config_dir`, and without the `GH_TOKEN` and
  `GITHUB_TOKEN` of the environment, which would win over the login: `refresh`'s reads, the publisher's PR,
  `worklog review`, and bosun's listings and merges ([bosun](bosun.md#projects)). A call about all of an owner's
  repos is made as the identity of the owner's table, so a repo with another one is read on its own;
- the commits of a sandboxed run and of the publisher carry its name and email, and the publisher signs them with its key;
- git reaches `github.com` over HTTPS with that login and no other, also for a remote whose URL is the SSH one
  (`git@github.com:…`). One in a form that would still go to GitHub over SSH, as `org-1@github.com:…`, is refused, since
  the key could be another login's. A remote on an SSH host alias (`git@github-work:…`) is left to the developer's ssh, by
  `GIT_SSH_COMMAND`, `core.sshCommand` or `GIT_SSH` as git has it, and its config;
- a sandboxed run's read-only GitHub token is minted by the account's `github_minter` run with the same `GH_CONFIG_DIR`,
  or by the identity's own `github_minter`. Either is wrapped so that each time it runs, on whichever machine the run is and
  however long after the launch, `gh auth token --user` first finds the login's own token; with none it fails, and mints no other login's.

`worklog config check` refuses an identity a project names whose `gh_config_dir` is missing, or holds no login on
`github.com`, or whose `signing_key` is a path with no file there, naming the project; `--file-only` leaves that out, for a check made where the host's files are not, as in
the home-manager module's build. The config loads all the same, and such a project fails alone: no `gh` is run for it and
nothing of it is dispatched, with an error that names the identity, because `gh` would fall back to the
default login's token in the system's keyring. It does so too when the directory names a login whose own token is gone,
so each use first has `gh auth token --user` find that one; its output is dropped. `config check` runs no program and does
not see that case. Nothing prints or logs a token.

A `fresh` dispatch never starts such a project's agent unsandboxed, on this machine or another's bare host: that agent
works in the shell of its machine's user, whose login is the default one, and on this machine it pushes and opens its PR
itself. So `host` is dropped from the isolations the project accepts, and a harness that would not sandbox the run from its
tier's channels: a machine, an isolation or a channel that does sandbox it is picked instead, though the project
prefers the other, and is waited for when it is busy. With none, the dispatch is refused, before a checkout, a tab or a claim is made, with an
error that names the project and the identity and says to have its runs sandboxed. When the run would have lacked
something on the bare host too, the error says what it lacks and nothing of the identity. `worklog config check` does not
refuse a project whose fresh dispatches, at some tier or all, are refused for this, as its sessions work: it warns of it.

A run already claimed on another machine's bare host, as before its project had an identity, goes on there through its
send-backs and stages. A new `fresh` dispatch of its record, such as an unblock, is refused as any other is: no run moves
between machines, and no session here can use that checkout, so the error says how to go on. Once that machine offers
`playpen` and the project's `isolation` accepts it, the dispatch goes on in the same checkout; or the record is dropped,
and reopened once `refresh` has removed the checkout, to start over without that work.

What stays on the default identity: the agent of a session, which works in the developer's own shell, in the project's own
checkout; the remote of a private beadwork tracker; `refresh`'s read of GitHub's rate-limit budget, for its warning. bosun reads
the budget of each identity, and holds the projects of a low one alone ([`bosun.md`](bosun.md#the-rate-limit-budget)).

When a login goes while a run works, a playpen on this machine fails to mint the run's GitHub token again as it expires, and the
run goes on without one. On another machine the worklog renews it, and with no login leaves the old one and renews the model's alone.

A harness or a model no tier names is allowed. Several harnesses may share a kind ([ADR 0020]):
claude and its `--model` arguments are one harness serving several models, told apart by their
channels' `args` (`--model`, `--effort`). Kind `antigravity` runs `agy` (`command = "agy"`), a
wrapper that execs the process `antigravity`, the name rex reports; it reports OSC 7501 like
claude, takes `--model` and `--effort` in `args`, and expands `/<skill>` itself, so a prompt
reaches it as written. A claude harness runs a `/<skill>` line typed into it as a command; a
pasted prompt, which is how rex delivers one, is not relied on to (§9.2).

A **project** is keyed by `owner/repo`. Every ref the server handles is `owner/repo#N`
([ADR 0007]), for a Linear issue `<workspace>/<TEAM>-<N>` ([ADR 0013]), such as `acme/ENG-412`, for a Jira ticket
`jira:<site>/<KEY>-<N>` ([ADR 0034]), such as `jira:acme/ENG-412`, or
for a task on a project's private tracker `beadwork:owner/repo/<task>` ([ADR 0017]), such as
`beadwork:acme/web/bw-a1b2`;
a bare `#N` is accepted only where a project is already in scope, and a bare `ENG-412` never is:
it is refused, naming both full forms. A GitHub owner and repo are letters, digits, `-`, `_` and `.`;
a Linear workspace is its URL key, lowercase letters, digits and `-`; a team key is uppercase
letters and digits, starting with a letter; the number is positive, with no leading zero. A
beadwork task id is beadwork's own: a prefix of letters, digits, `-` and `_` (at most 16, not
starting with `-` or `_`), a `-`, and an alphanumeric suffix, then `.<N>` for each level of child
task, such as `bw-a1b2` or `bw-a1b2.3`.

Any `owner/repo` is a project, with no entry: its checkout is `<root>/<owner>/<repo>`, its
workspace is found in rex's live state when it is needed (§9.2), and its **perimeter** is every
configured account that is not `reserved` ([ADR 0024]). In the `projects` table, `root` is a string
and every other key is either an `<owner>/*` table applying to every repo of that owner or an
`owner/repo` table overriding it key by key (`path`, `workspace`, `linear`, `jira`, `private`, `accounts`,
`sandbox_checkout`, `sandbox_devshell`, `devenv`, `environment`, `needs`, `pool`, `isolation`);
`root` is never an `owner/repo`, so the two do not collide. `accounts` lists the account names the
project's work may use; unset, it inherits `<owner>/*`'s `accounts`, else every non-reserved
account. `sandbox_checkout` is how a sandboxed harness's run gets its checkout ([ADR 0025],
[§9.2]): `clone`, the default, a local clone of the main checkout with its objects hardlinked; or
`workspace`, a jj workspace of the main checkout, whose store the run then shares, on macOS
only: elsewhere its dispatch is refused, and config check still accepts it. It has no
effect on an unsandboxed run. `root`, like every path here, expands a leading `~`.

The devshells of a sandboxed run in a playpen ([§9.2]), first match:

1. the project's `sandbox_devshell`, when set, even if the project has a flake: each item the name
   of a `[sandbox_devshell.<name>]` entry (lowercase letters, digits and `-`), or else a flake
   reference used as it is;
2. the project's own flake at trunk;
3. every `[sandbox_devshell]` entry one of whose `markers` is a file at the root of the project's
   trunk, read at the trunk revision, never from a working copy;
4. when none matches, every entry with no `markers`;
5. none: the dispatch fails, naming `sandbox_devshell`.

Then, whichever of these picked the devshells, a worker's run gets every
`[sandbox_devshell]` entry with `always = true`, in name order; one already picked (the same flake
reference) is not added again. An `always` entry's `markers` keep their meaning for steps 3 and 4,
so step 5 is reached only with no `always` entry either. A reviewer's run gets no devshell at all,
an `always` entry's included ([§9.2]).

A flake reference is anything nix accepts; its fragment names the devshell, `<ref>#go` being
`devShells.<system>.go` and no fragment `devShells.<system>.default`. Several devshells are a
union: every closure is the toolchain, and `PATH` is their `bin` directories in the order picked
(the key's order, or the entries' names sorted), then the `always` entries': the project's tools
win, and an `always` entry only fills what is missing. The source is the developer's config, never
the repository: markers only choose among its entries. quartermaster ships no entry and marks none
`always`.

A run in a `vm` guest reads none of that: the guest enters the project's own flake, whatever
`sandbox_devshell` says. `devenv = true` says that this flake makes its devshell with
[devenv](https://devenv.sh), which fails under nix's pure evaluation: each evaluation the worklog makes of it in a
guest, for the template and at a new guest's commit, or in a container, for the volume and at each launch ([§9.2]), then passes `--no-pure-eval`. It sees the
guest's or the container's environment, never the host's. The key is `false` by default, never guessed from the flake, and
affects the `vm` and `container` kinds only. Such a project must ignore `.devenv*`, or the files devenv writes in the
checkout show up in the worker's changes.

A project whose shared tracker is a Linear team ([ADR 0013]) names it here, once, so that `refresh` lists the team's issues awaiting triage instead of the repo's ([ADR 0018]):

```toml
[projects."acme/web"]
linear = { team = "acme/ENG", project = "Checkout" }   # <workspace>/<TEAM>; the workspace needs a [linear.<workspace>]; project is optional
```

`project` is a Linear project's name, non-empty when set. `refresh` lists the whole team; bosun
narrows its picks to the project. bosun takes the mapping from the worklog (`projects`, [§6]), so a
`linear` key in `bosun.toml` is a load error naming this file.

A project whose shared tracker is a **Jira** project ([ADR 0034]) names it in the same way:

```toml
[projects."acme/web"]
accounts = ["work"]   # required, here or in the owner's table: the only accounts a ticket's text goes to
# <site>/<KEY>; the site needs a [jira.<site>]. The status names are optional, and the workflow's own.
jira = { project = "acme/ENG", in_progress = "In Progress", in_review = "In Review", done = "Done" }
```

A Jira project is one repository's: it is refused in an `<owner>/*` table, on two projects, and beside
`linear`, whose inherited team it replaces. A Jira ref belongs to the project that names its Jira
project, and a write that would give its record another `repo` is refused. `in_progress`, `in_review` and
`done` are the statuses `refresh` moves a ticket to ([§6]); a point with none named moves nothing. With no
`done`, a ticket whose work merged stays open on Jira, and bosun, which judges a blocker by its state
there, holds every ticket it blocks until a person closes it; `refresh` warns once per ticket.
Only a ticket labelled `needs-triage` or `needs-info` is in triage, unlike a GitHub issue: one with no state
label is left alone.
The project must name its `accounts`, in its own table or its owner's: a load error otherwise, as every
non-reserved account would get the tickets' text. Its repository must be private: a dispatch of a ticket's
work, a `ticket` read for one that is not a triage, and the publisher before it pushes ([§9.2]) each ask
GitHub, as the project's identity, and do not go on when it is public or cannot be read.
A `jira` key in `bosun.toml` is a load error naming this file.

A project may have a **private tracker** ([ADR 0017]): beadwork, whose tasks live on a `beadwork`
branch of the project's own repo, pushed to a second remote and to none else.

```toml
[projects."acme/web"]
private = { remote = "private" }   # the git remote `bw sync` pushes the beadwork branch to
```

`private.remote` has no default: a project without it has no private tracker. Load refuses a
remote that is empty, named `origin`, or not a remote name. `main` then checks, in the project's
checkout (its `path`, else `<root>/<owner>/<repo>`), that the remote is one of `git remote`'s and
that its URL, read with `git remote get-url`, is not `origin`'s; the comparison runs there
because loading reads neither the environment nor any repo. A remote with `origin`'s URL, or a
remote list git cannot give, stops the command. A remote the checkout does not have does not: the
project's private config is dropped before any tracker is built, so its private tracker is off
(its tasks are not read or written, and a `beadwork:` ref of it has no private tracker). The
finding is a line on stderr at startup and a `refresh` warning, `o/r: private remote "x" does not
exist in <checkout>, so its private tracker is off`.

`main` builds the project's beadwork tracker over `bw`, run in that checkout (bw finds its
repository by walking up to a `.git`, which a fresh jj checkout lacks), and every read of it runs
`bw sync` first and every write runs it after. A failing sync is a warning, and the read goes on
with local data. `refresh` reads it (see its row in §6); dispatch does not yet.

`refresh` reports, as `warnings` in its output and never as an error, what could push the branch
to the wrong place. It reads git and jj and writes neither's config, and creates no remote:

- `git config beadwork.remote` is unset or names another remote than `private.remote`;
- a remote other than `private.remote` carries a `beadwork` branch (`git ls-remote --heads
  <remote> beadwork`);
- in a jj repo with a `beadwork` bookmark, jj's `git.private-commits` leaves some of its commits
  pushable: `jj git push --all` would push the bookmark, which jj imports from the git branch.
  The check asks jj's own revset engine: any commit of `::bookmarks(exact:"beadwork") ~ root()`
  that `git.private-commits` does not cover is a warning with the count. A project that is not a
  jj repo, or has no `beadwork` bookmark, is skipped.

beadwork writes every commit as `beadwork <beadwork@localhost>`, so the setting to add, in the
repo's or the user's jj config, is:

```toml
[git]
private-commits = 'author(exact:"beadwork")'   # or '<existing> | author(exact:"beadwork")'
```

jj then refuses the branch: `jj git push --all` warns `Won't push bookmark beadwork: commit ... is
private`.

A **Linear workspace** is `[linear.<workspace>]`, keyed by its URL key, the `<workspace>` of
`https://linear.app/<workspace>/issue/ENG-412` and of a Linear ref ([ADR 0013]). Its
`api_key_command` is the argv of a command that prints the workspace's personal API key,
one key per workspace. `main` runs it directly, with no shell and with the process's
environment, at most once per process and only when a Linear call first needs the key; the
key is never written in config, and no package reads it from the environment. An empty
`api_key_command` is a load error. A command that fails, or a Linear ref whose workspace has
no table, is an error naming the workspace.

A **Jira site** is `[jira.<site>]`, the `<site>` of `https://<site>.atlassian.net` and of a Jira ref ([ADR
0034]), on Jira Cloud. `email` is the account's, and `api_token_command` the argv of a command that prints
its API token, run as `api_key_command` is. Both are required, and a project that names a site with no
table is a load error. A command that fails is an error naming the site and the exit code, with nothing of
what it printed. `trusted_authors`, optional, names the accounts whose comments are the developer's word besides
`email`'s own, each `jira:<accountId>`: only a comment that one of them wrote, and no
other account edited, may be a ticket's agent brief ([§9.2]). bosun reads the list from here (`projects`, [§6]) to
tell whose a ticket or an answer is. The account's language must be English, as statuses, link types and resolutions
are read by their names.

`[decisions]` names the model a **decision** is put to ([§9.4], [ADR 0030]). `backend` is `gemini` or
`claude`, and then its table, `[decisions.gemini]` or `[decisions.claude]`, is required; absent,
decisions are off, whatever tables there are. `timeout`, a positive Go duration, bounds one
decision, `1m` by default. Every key of a table that is there is required, and one left out is a
load error: quartermaster assumes no model, price or cap. The amounts and `max_calls_per_day` are
above 0, so there is no way to say "no cap". The first word of `api_key_command` and `command` is
looked up on `PATH`, and neither is a shell line. Each decision (§9.2) has a key here, its threshold:
`worth_reworking` and `nothing_new`, the least probability, above 0 and at most 1, that an answer
needs. There is no default threshold, and a decision without one is not asked: a backend alone
changes no run. One out of that range, or a misspelt key, is a load error; one with no `backend` is
kept, and off.

A **ritual** is something only the developer can renew, and agents stall when it lapses: a
harness's login, a cloud CLI's reauthentication ([ADR 0019]). Each is a `[[rituals]]` entry, in
file order; there are none by default, and the keys below are the only ones.

```toml
[[rituals]]
name    = "gcloud"                      # an item-id slug, unique: its item is ritual-gcloud
scope   = "project:acme/infra"          # "global", "harness:<name>" or "project:<owner/repo>"
check   = ["gcloud", "auth", "print-access-token", "--quiet"]
action  = ["gcloud", "auth", "login"]   # an argv, or a sentence for a step only a browser can take
timeout = "30s"                         # optional; 30s by default
```

`name` is lowercase letters, digits and `-`. A `harness:` scope must name a harness in `[harness]`;
a `project:` scope an `owner/repo`. `check` is a non-empty argv and `action` an argv or a non-blank
string; `timeout` is a positive Go duration. Load refuses a duplicate name, a bad scope, an
unknown harness, an empty check or action, a bad timeout and any other key. `main` runs a check
directly, with no shell and with the process's environment, `argv[0]` looked up on `PATH`: exit 0
is fine, and a non-zero exit, a timeout or a check that cannot start is due. Its standard output
is discarded, never logged and never written to the note (a check such as `gcloud auth
print-access-token` prints a token there); only the first line of its standard error, capped at
120 characters, reaches the note, in the item's summary.

[`rituals.md`](rituals.md) has worked, verified checks for Claude Code, Antigravity and gcloud,
with each one's caveats; they are examples to copy, never defaults.

## 4. Records and the journal

The worklog's data is two kinds of file in the vault ([ADR 0021]): a **record** per work item,
`items/<id>.md` (§4.5), and a **journal** per working day, `YYYY-MM-DD.md` (§4.1). A record's
frontmatter holds its state and everything a view shows, so what is open is read from the
records, in one place, the dashboard (§4.6), and no day's note copies it. The journal says what the day
was: its status line, its objectives, the views of its own records and its Parts, which link the records they concern. §4.7
says how a vault of the old layout, whose notes held every open item, moves over. The server
reads the journal with a real markdown parser (goldmark) and locates each unit by its source byte
range; a mutation splices only the bytes of the units it changes, so everything else, including
user prose, round-trips byte for byte ([ADR 0002]). A record's frontmatter is read and written
with a YAML parser (§4.5).

### 4.1 The journal's units

The worklog template ([`skills/worklog/template.md`](../skills/worklog/template.md)) is the
journal's layout.

| Unit | Located by |
|---|---|
| Front matter | the leading `---` YAML block, LF or CRLF line ends: `date`, `previous`, `projects`, `tags` |
| Title | `# Worklog — <date>` |
| Status line | the first paragraph after the title starting `**HH:MM UTC:**`, or `**HH:MM UTC, <label>:**` where the label names the phase |
| Objectives | the table under `## Objectives`, one row each: the objective with its project, its done-condition, its progress (an icon and text) |
| Day sections | `## Landed`, `## Opened` and `## Still moving`, under the objectives in that order: each holds the embed of the view of its name (`![[Work items.base#Landed]]`, [§4.6]), which reads the records by the note's `date`. They are Obsidian's, and written only while its surface is on ([§4.6]). The parser places each by its heading and reads nothing in it; a repeated one is an error, as for any section |
| Project section | `## <icon> <owner/repo>`: written by the first `part_write` for the project, which also lists it in the front matter |
| Part | `### <icon> Part N — <kind>: <title>`, where the kind is `Human session`, `Agent batch` or `Land`, and nothing else. Its icon is written with it, never derived: 🔄 while it runs, 🔍 while its work is in review, ✅ when it is done |
| Anchor | a paragraph in a Part ending with `^<id>`: a link target, with no state |

A Part holds plain lines, a table or anchors, never a work item: it links the records it concerns,
as `- <state icon> [[items/<id>\|<title>]] — <summary>`, which `item_transition` with `part` writes
(§6). A section the note lacks parses as absent. A **note of the old layout** has more units, which the parser still
reads for `day_read` and `worklog migrate`; Appendix A lists them. Nothing writes them any more.

Free text is escaped. A caller's text (a title, summary, status line, objective, Part title or
body) reaches Obsidian as Markdown, where a bare `<owner>` is an HTML tag and is hidden. The renderer
writes each `<` of that text as `\<`, a CommonMark backslash escape, except inside code spans, fenced
and indented code blocks and link destinations. A CommonMark autolink (`<https://…>`, `<mailto:…>`) is a link the
writer meant: it stays verbatim, on write and on read. The parser reads `\<` back as `<` in every field it
returns, so a read then a write leaves the note byte-identical. Other Markdown (`*`, `_`, `[`) is not
escaped: callers write it on purpose. A record's own text is not escaped: its properties are YAML
and its body is the developer's.

### 4.2 States

A work item's state is its `state` property, one of six names; the icon is how views and the journal
show it.

| State | Icon | Means |
|---|---|---|
| `TODO` | ⬜ | not started |
| `IN_PROGRESS` | 🔄 | a session or batch is on it, or part of it is done |
| `IN_REVIEW` | 🔍 | a PR is up and waits on review |
| `WAITING` | ⏳ | blocked or waiting: on another repo, a person, a date, a record |
| `DONE` | ✅ | done |
| `DROPPED` | ❌ | missed or dropped, with the reason |

**The state is the claim** ([ADR 0021]): a record in any state but `TODO` is claimed, whatever the
day, and bosun never picks its issue. Creating a record is not a claim, and nothing is mirrored to the
tracker.

### 4.3 Transitions

```
TODO ──start──► IN_PROGRESS ──review──► IN_REVIEW ──complete──► DONE
  │              │  │  ▲                  │                     ▲
  │              │  │  └──────rework──────┘                     │
  │              │  └──complete, no review (evidence required)──┘
  │              └──block──► WAITING ──unblock──► IN_PROGRESS
  │                          └──complete (evidence required)──► DONE
  └──────────complete / drop (direct close)──────────────────► DONE / DROPPED

every state, DONE and DROPPED included ──restate (summary required unless filed)──► itself
```

Any state may go to `DROPPED` (with a reason) or `WAITING` (with what it waits on). A record
in any state may move to itself with a `summary`, which rewrites only the summary, in one commit:
the evidence changed but the state did not (a PR went up, CI turned green, a `DONE` record's
evidence was wrong). `WAITING` to `WAITING` re-states what the record waits on. A move to
itself without a `summary` is refused, unless it files a `DONE` or `DROPPED` record into a
Part ([§6]). A manual action has no summary, so a ticked one cannot move to itself ([§4.4]).
`IN_PROGRESS` may complete without a review (a manual operation, a push to `main`), but its
summary must name the evidence: the commit, run or result. `WAITING` may complete on the
same terms, when what it waited on is done: an issue closed or a PR merged, named in its
summary. A record sent to another repo closes this way, with no unblock first. `DONE` and `DROPPED` are
terminal but for that restatement and a **reopen**, back to `TODO`
([#580](https://github.com/firefly-engineering/quartermaster/issues/580)). A transition carries a `summary`
(PR URL, commit, reason), kept in the record's `summary`. A move to `DONE` or `DROPPED` sets
`closed` and clears the `next` rank; the record stays in `items/`, and views filter it out.
`refresh` closing a terminal record's `fresh` dispatch tab and dropping its `pane`, and
removing its checkout and dropping `ws` ([§9.2]), is not a transition: its state stays.

A reopen is no `item_transition`. Who may reopen what is one table, which one function enforces
(`vocab.Record.Reopenable`, which bosun asks too); a pair it does not list is refused, and a
record with no kind counts as an `issue`:

| Requester | From | Kinds |
|---|---|---|
| the developer (`item_upsert`'s `reopen`) | `DONE`, `DROPPED` | every kind but `action` |
| bosun (`reopen` with `unattended`) | `DONE` | `issue`, when its issue was [reopened on its tracker](bosun.md#dispatch); `triage` |
| `claim` | `DONE` | `triage` |
| `refresh`, for a triage it closed itself | `DONE` | `triage` |
| `rituals`, for a ritual due again | `DONE` | `ritual` |

The developer may also reopen a `triage` record that is `WAITING` because its agent stalled or
exited (phase `stalled`, `exited` or `refused-report`). A manual action is never reopened, as nothing unticks one ([§4.4]). A reopened record
has nothing of its last run: no summary or links, no `closed` date, no `pane` (a triage agent's moves to `old_panes`, [§4.5]), `ws`, `model`,
`harness`, `session` or `account`, no `environment`, no `report`, `phase`, `stage`, `review_owed`, `review_round`, `recommendations`, `advice_not_kept`, `conflict_round`, `decisions`, `dev_review`, `gate`, `reviewer_stopped`, `refusal`, `forced`, `blocked`, `unattended`, `left_triage` or `acked`. Its `pr` and `branches`
are kept only when the pr is still open, and with `branches` its history, as a claim keeps it ([§4.5]); otherwise `rework` and
`earlier_recommendations` go too. A `triage` record also loses its `tier`, `route` and
prompt, which were its triage's. bosun starts the issue on its own, so its reopen also takes the record out of its `batch`. A finished record's `kind` cannot change but by reopening it:
`item_upsert` refuses a `kind` change on any record that is not `TODO`.

### 4.4 Manual actions

A manual action is something only the user can do, a record of `kind: action` with a `done`
checkbox property, which the user ticks in Obsidian (a checkbox property in the properties panel). On read,
`done: true` is `DONE` and `done: false` is `TODO`. The server may create, reword or move one
(`action_upsert`), and may tick one when the user asks it to (`item_transition` to `DONE`), but
never unticks one ([ADR 0001]'s rule, kept). Nothing else reads or writes the checkbox.

### 4.5 Records

A work item is a record ([ADR 0021]): one note, `<vault>/items/<id>.md`, in the vault beside the
day's notes. Its frontmatter holds the state and everything a view shows; its body holds what
no view shows. Code: `worklog/internal/record`.

| Key | Type | Meaning |
|---|---|---|
| `state` | one of §4.2's names | required; any state but `TODO` claims the issue |
| `kind` | `issue`, `batch`, `decision`, `triage`, `action`, `ritual`, `event` or `send` | what the record is; the property a view filters on. Create defaults it to `issue` for a record with a ref and refuses a record with neither; a value outside the list is refused |
| `title` | string | |
| `repo` | `owner/repo` | the project the work is in |
| `ref` | `owner/repo#N`, `<workspace>/<TEAM>-<N>` or `beadwork:owner/repo/<task>` | the issue; one ref has one record |
| `batch` | string | the id of the **batch** the issue is a member of, whose agent works it ([ADR 0023]); `batch_upsert` writes it |
| `tier`, `route` | string | the class of the work, one of the closed list in the worklog skill's tier table ([ADR 0011]), and the next skill that moves it, as `/implement` |
| `labels` | list of strings | the issue's own labels; no kind is a label |
| `summary` | string | plain prose: no Markdown link and no bare URL. A writer may pass links, split on write: a link leaves its text, a bare URL the short ref of its issue or PR (`<repo>#<n>`, `<TEAM>-<n>`), `<repo>@<sha>` for a GitHub commit, else its host; a URL in a code span stays. A summary written before this is kept as it is until a tool writes it again |
| `pr` | string | the PR's URL or `owner/repo#N`; a move to `IN_REVIEW`, and `refresh` on an `IN_REVIEW` record, set it when empty from the first pull request the summary links |
| `links` | list of strings | the other URLs the summary linked, in order; a new summary replaces them, and a send record's reply adds to them |
| `next` | positive integer | a pin: the rank among the hand-ranked records of *Next* ([§4.6]); absent when not pinned |
| `run` | URL | the record's action link, which runs `worklog send` for it ([§9.1]); every open record has one on a vault with Shell commands, while Obsidian's surface is on ([ADR 0022]) |
| `pane`, `ws` | string | the dispatch's: the pane its prompt was last sent to, `<session_id>/<block_id>` in rex, and a `fresh` dispatch's checkout ([§9]) |
| `pane_machine` | string | the configured machine whose rex server has `pane`, written with it by the launch that opened it, and dropped with it. Absent for a pane on this machine, which that of a reviewer always is, whatever `machine` says |
| `old_panes` | list | the panes of triage agents the record no longer uses, whose tabs `refresh` has yet to close ([ADR 0027]). A record of kind `triage` with no `ws` adds its `pane` here, in the same write, when a reopen clears it, a send or a claim replaces it, or its `kind` changes (which clears `pane`); a pane that is `pane` again leaves the list |
| `environment` | string | where the run of a `fresh` dispatch was claimed ([§3]): an environment's name, `+sandbox` or `+none`, written with `ws` in the same write and dropped with it. Absent for a session's work, and on a record from before the key, whose run follows the config |
| `machine` | string | the configured machine the run of a `fresh` dispatch was claimed on ([§3]), by its name, written with `ws` in the same write. A rework is made there too, so it is `spare_ws`'s as well and is dropped with the last of the two checkouts. Absent when this machine has no name, for a session's work, and on a record from before the key: the run is then on this machine |
| `model`, `harness` | string | what ran the record's last worker ([ADR 0024]): the model's name in `[[model]]` and the harness's in `[harness]`, written with `pane` in the same write; `tier` says what the task needs and is never rewritten for them. An unblock or a re-dispatch reuses them while the quota is available (§9.1) |
| `harness_version` | string | the version of `harness` the run's last agent started on (e.g. `2.1.358`), written with `harness` by a fresh dispatch or a later stage when the harness kind's version command answers with a parseable version, and shown beside `model` and `harness` in the dashboard's detail ([§4.6]); absent when unknown or unreadable |
| `session`, `account` | string | the id of the claude session of a `fresh` dispatch's worker, and the account the worker's claude session or antigravity conversation was started on, written by the claim. An antigravity record has `account` alone, and a harness of another kind neither. A later dispatch resumes it ([§9.2]) |
| `report` | string | the content hash (hex SHA-256) of the last report `refresh` applied from a sandboxed worker ([§9.2]) |
| `phase` | one of the run phases below | how far the worker's **run** has got ([ADR 0028]); absent with no run |
| `stage` | `implement`, `rework`, `review`, `respond` or `publish` | which agent's turn the run is at ([ADR 0029](adr/0029-a-run-goes-through-stages-and-every-loop-is-counted-in-code.md)); absent with no run |
| `review_owed` | boolean | `true` when the sandboxed run was claimed with a review stage, which it keeps whatever the config says later ([§3]). Written by a `fresh` dispatch's claim, a send back's also for a run refused at its review or answering one; absent on a run claimed with none, a session's, and a record from before the key, whose review is the config's to say |
| `rework` | mapping | the run's rework ([§9.2]): `outcome` (`reworked`, `kept-first` or `refused`; absent while it works), `reason` (why the first was kept, or the report refused), `report` (the first implementation's applied report hash) and, on another machine, `heads` (the commits of its changes as the rework began, bottom first, separated by a space; dropped once an agent goes on with them). Absent with none. One with an `outcome` outlives a claim, so it may be an earlier run's |
| `spare_ws` | string | the run's other checkout beside `ws`, the one a rework left unused; `refresh` removes it once the run is published or the record finished, and a claim keeps it |
| `spare_environment` | string | `environment` for `spare_ws`: where the run that made that checkout was claimed, which a claim in another environment leaves as it is; dropped with `spare_ws` |
| `review_round` | number | how many reviewers the run has been given, one review each: what caps the loop of review and respond ([§9.2]); absent with none |
| `recommendations` | list | the recommendations of every review of this run: each one's `round`, `class`, `file`, `line`, `text`, and `answer` (`done` or `declined`) with its `reason` once a response gave one. An item's number is its place in the list, from 1 |
| `advice_not_kept` | number | how much advice the run's final review gave, which is in no list ([§9.2]); absent with none |
| `earlier_recommendations` | list | the recommendations of the record's runs before this one, of the same shape, oldest first and at most 100, the oldest dropped: a claim moves `recommendations` here. Only the PR's body reads them ([§9.2]) |
| `conflict_round` | number | how many times the run was sent back to its worker because its first publish would conflict with trunk: what caps that loop ([§9.2]). The claim that sends it back counts it, and any other claim drops it; absent with none |
| `decisions` | list | the decisions the run asked of a model ([§9.4]), in order, no answer included: each one's `name` (`worth_reworking` or `nothing_new`), `round` (the review round, for `nothing_new`), `question`, `answer` (`yes` or `no`) with its `probability`, or the `cause` of there being none (`capped`, `unsure` or `failed`) with a `reason` of one line, and `backend`. It holds no text of what was judged. Absent with none |
| `gate`, `reviewer_stopped` | string | what stops the run. With `phase: refused`: the gate that refused ([§9.2]) and, when the reviewer stopped with no recommendations, why. Otherwise `gate` alone, the reason the summary was written for, so that it is written once for each: with `phase: refused-report` why the report was refused (`report skipped: …`), with `awaiting` or `review` what the publish was last held for (`signing failed: …`) |
| `refusal` | mapping | with `phase: refused`, what the run's question is made of ([§4.6]), written with the refusal and never read out of the summary: `paths`, the files gate `deny` refused, at most 5, each with its `path`, the lines `added` and `removed`, `binary`, and `shown`, the name the question gives a path that is not plain as it is ([§4.6]); `count`, all of those files, or what is over the `limit` of gate `size`, counted `of` `files` or `lines`, or the open `blocking` recommendations of gate `review`; `reason`, what is wrong where no `count` says it; `oversize`, `blocking` and `unreviewed`, each `true` for what publishing it once reviewed would pass besides the `gate`: the size limit, open `blocking` recommendations, or a review the run is to have and has not had; `reviewed`, for a run the developer reviewed before (`dev_review`), what became of that: how many `comments`, whether its commits `changed` since (`head` moved), and how many comments are `unanswered`; and `base` and `head`, the commits the refused changes lie between. Absent on a record refused before this key |
| `dev_review` | mapping | the developer's last review of the run before it was published, one that sent it back with comments ([§9.1]): `base` and `head`, the commits the change they read lies between, and `comments`, each one's `at` (`file:line`, absent for one on the whole change), `text`, and the worker's `answer`, absent when its report gave none. It is no approval. Written by the claim that sends the run back; the next review with comments replaces it, and takes over the comments with no answer |
| `held_reason`, `held_since`, `hold_overdue` | string, `YYYY-MM-DD HH:mm:ss` local time, boolean | a publish held for the signing agent ([§9.2]): why, in plain words, when the hold began, whatever it is held for since, and `true` when, at the last `refresh` that found it held, it had lasted longer than `[refresh] held_after`, so that it waits on the developer. `refresh` and `worklog publish` write them; absent on a run that is not held, or no longer awaits the publisher |
| `branches` | list | a sandboxed run's branches the publisher pushed, bottom of the stack first: a later report of the run may update them ([§9.2]) |
| `ticket_point` | `in_progress`, `in_review` or `done` | the last point of the work that `refresh` has answered on the record's Jira ticket ([§6], [ADR 0034]), with a move or by finding none to make, so that each is answered once; dropped by a reopen. A housekeeping key, which does not count as a change (`changed`) |
| `reopened` | RFC 3339 time | when the issue was reopened on its tracker, as bosun last answered by reopening the record, so that one reopening starts it once |
| `followups` | list | the issues a sandboxed worker's reports suggested ([§9.2]): each one's `key` (report hash and place), `repo`, `title` as filed and `url` once filed; `body` until it is filed, and `pending` while the filing, or its link in the PR, is owed |
| `forced` | list | the publisher gates passed by `--force` on the run's last publish; cleared when a later publish passes every gate or when the record closes ([§9.2]) |
| `blocked` | boolean | `true` while the agent in `pane` waits at a prompt: `refresh` sets and removes it; for a sandboxed, unattended record (`ws`, sandboxed `harness`, `unattended: true`), only once the pane has reported `blocked` longer than `[refresh] blocked_after` (default 2 minutes), tracked in `blocked-panes.json` under the worklog's state directory (with no state directory, at once, as no time can be kept). The clock is sampled only at each `refresh`, as rex's status carries no time: a pane seen `blocked` by two refreshes in a row counts as blocked since the first, so two separate prompts, each caught by one of two refreshes further apart than `blocked_after`, read as one and are reported; no record without a pane, and no finished one, has it |
| `unattended` | boolean | `true` when the agent in `pane` was started unattended (`task_dispatch` with `unattended: true`, a sandboxed run's rework, review or respond stage, or one sent back to be rebased); cleared when `pane` is dropped or the record closes, claims anew or reopens |
| `left_triage` | boolean | `true` when `refresh` closed a `triage` record to `DONE` because its issue left triage, so `refresh` reopens it if the issue needs triage again; absent on any other record. A `DONE` `triage` record written before this key whose summary starts `left triage: ` reads as `true` and gains the key on its next write |
| `acked` | boolean | `true` once `refresh` has read a reply to a `send` record; absent on any other kind. A `send` record written before this key whose summary starts `acked: ` reads as `true` and gains the key on its next write |
| `waiting_since` | `YYYY-MM-DD HH:mm:ss`, local time | when the record started to wait on the developer (*Waiting on you*, [§4.6]), or, for an open `event`, was first written, or, for a publish held for too long, when the hold began: every write of a record sets it when missing (an event raised on an earlier day takes `created`) and removes it once the record no longer waits |
| `created`, `closed` | `YYYY-MM-DD` | written as plain YAML dates |
| `changed` | `YYYY-MM-DD` | the last day a write changed the record while it was open, the mutation's date as `closed` is, and never an earlier one than it holds: what *Still moving* reads ([§4.6]). The store stamps it on every write that changes the file and leaves the record open, except one that changes only housekeeping keys, which say nothing about the work on it: `next`, since ranking one record shifts the others, and `run`, `old_panes` and `spare_ws` (with the `environment` that goes with the last checkout), which `refresh` backfills and clears on its own; a record created `TODO` has none until something changes it, a claim that is put back restores it, and a write that closes the record leaves it. An edit made in Obsidian does not stamp it |
| `done` | boolean | a manual action's checkbox (its `kind` is `action`); written when true or already present |

**The run's phase** (`phase`, `record.Phase`, one table in `worklog/internal/record`). The
publisher and `refresh` set it, a dispatch sets `working`, and a claim, a reopen or a change of
`state` by anything else drops it (`awaiting` and `review` stay but for a wait that asks, and `published` stays on a
record that closes). A publish that fails or is held once the review has passed leaves `review`
for `awaiting`:

| Phase | Means | Report read again while `WAITING` | Waits on the developer | An agent runs |
|---|---|---|---|---|
| `working` | dispatched, reworking, or answering a review | no | no | yes |
| `question` | the worker asked (`question: …`) | yes | yes | no |
| `stuck` | the worker gave up (`stuck: …`) | yes | yes | no |
| `stalled` | the worker went idle (`stalled: …`) | yes | yes | no |
| `exited` | the worker is gone (`worker exited: …`) | yes | yes | no |
| `refused-report` | idle or gone, its report failed a check (`stalled: report skipped: …`) | yes | yes | no |
| `awaiting` | its changes wait to be published | no | no | no |
| `review` | they wait on the reviewer's recommendations; `pane` is the reviewer's | no | no | yes |
| `refused` | the publisher stopped them (`publish refused: …`, or `review before publishing: …` where the developer may pass the gate); `worklog publish` may try again | no | yes | no |
| `published` | the publisher pushed them | no | no | no |

**The run's stage** (`stage`) is beside the phase, and like it is written by the run module (but
for `implement`, which a dispatch sets with `working`): `rework`, with phase `working`, once it
dispatches the second implementer (back to `implement` when the run returns to the first
implementation); `review` once the publisher dispatches or
waits on a reviewer, or refuses the run at gate `review`; `respond`, with phase `working`, once it
dispatches the agent that answers a review; `publish` once the changes pass the gates,
or another gate refuses those of a run with no review stage (a refusal before the review, or of a run
with no `review_owed` that was at one its project no longer has, leaves the stage where it is). A claim or a reopen drops it, a change of state or a wait keeps it,
and closing drops it, `review_owed`, `rework`, `review_round`, `recommendations`, `advice_not_kept`, `earlier_recommendations`, `conflict_round`, `decisions` and `dev_review` unless the run was published. The record view, the dashboard's `stage` column
and `attention` show it.

**The run's history** outlives a claim, so that a PR published again still shows it
([#629](https://github.com/firefly-engineering/quartermaster/issues/629)). A claim starts a new
loop of review, with no `review_round`, `advice_not_kept` or `recommendations`: those it finds move to the end of
`earlier_recommendations`, which count in no round, number no item and answer nothing for the new
loop. The file the last reviewer left is not read again either: even on the same commits, the new
loop starts with a reviewer of its own. A `rework` with an `outcome` stays, so the run is not
reworked again; one still at work goes. A claim of a `TODO` record with no `branches` starts from nothing, and clears all of it.
`decisions` are no part of the history: a claim clears them, for the new run to ask anew. Nor is
`conflict_round`, but for the claim that sends a run back to be rebased, which adds one to it. `dev_review`
stays until the run is published: the next claim of a published one, or its move to another open state, clears it.

An `IN_PROGRESS` record's report is read whatever its phase. This table is the one list of why a
record waits: the summary keeps the wording shown, for people, and `refresh`, the publisher,
`attention`, the dashboard, `item_upsert`'s `reopen` and bosun decide from `phase`, which the
record view gives, never from the summary. A transition to `WAITING`, by hand, by the worker or by
bosun, stores the phase its summary starts with (`question:`, `stuck:`, or, when the record does not
wait on the publisher, the other words shown); a summary that starts with none waits by hand. Once
the record has a phase, rewording the summary changes nothing, unless the
transition gives another reason: a restate starting `question:` or `stuck:` takes that phase, and
one starting `escalated from`, or `answer:` on a `triage` record, leaves the record waiting by
hand (a `refused` record stays refused). No decision compares a summary with the one a tool would
write. A record written before the key is read from its old `publish` key (`awaiting`, `review`,
`refused`), and its next write stores `phase` and drops `publish`. A `WAITING` record with such a
summary and neither key, one written before them or given the summary in Obsidian, reads as having
no phase until its next write stores it, `refresh`'s if no other comes first; the dashboard's views
list it meanwhile.

**What outlives a run.** The run's keys, from `pane` to `unattended` but for `old_panes` and `reopened`, are one value
in the code (`record.AgentRun`), and its methods alone decide what each event keeps of it:

| Event | Kept |
|---|---|
| claim | the marker (`pane` with its `pane_machine`, `ws`, `model`, `harness`, `harness_version`, `session`, `account`), `environment` and `machine` (until the dispatch sets its own), `spare_ws` with its `spare_environment`, `branches`, `forced`, `followups`, `dev_review` of a run not published yet, and the history (below) |
| unclaim | all of it, as before the claim |
| change of `state`, still open | all but the `phase`, with its `gate`, `reviewer_stopped` and `refusal`; `awaiting` and `review` stay, unless the record moves to `WAITING` to ask |
| close, published | all but `forced`, `blocked` and `unattended` |
| close, not published | the marker, `environment`, `machine`, `report`, `spare_ws` with its `spare_environment`, `branches`, `followups`, and a phase of `awaiting` or `review` |
| reopen | `spare_ws` with its `spare_environment` and `machine`, `followups`, and with the pr still open `branches` and the history |

**Every open record has a `run`** ([ADR 0022]): on a vault with a Shell commands id and name, and with Obsidian's surface on ([§4.6]), a
write that leaves a record not `DONE` or `DROPPED` without one sets it, and `refresh` and
`worklog migrate` set it on the open records that lack one. It is the same URL for every record,
naming only its id: what a click does is decided at click time from the record ([§9.1]). A finished
record keeps its `run` as history; views hide it.

A key with no value is the same as an absent key, and a write drops a key whose field is empty.
Any other key is the developer's (Obsidian properties) and is kept, with its place, its quoting
and its comments, when a tool rewrites the record: the frontmatter is parsed with
`go.yaml.in/yaml/v3` into a node tree, only the known keys that differ from what was read are
edited in place, and a record whose fields are as read comes back byte for byte. When a
rewrite does re-encode the frontmatter, YAML's own writer sets the layout: two-space indent,
and a character outside the basic plane in a quoted string written as a `\U` escape (the same
string). The body is everything after the closing `---`, spliced by source range
([ADR 0002]). Its `qm-prompt` block is a ```` ```qm-prompt id=<record-id> to=<owner/repo> ```` fence, or
`to=<label>`, inside a `> [!prompt]-` callout, found and written by the note parser's own code.
`owner/repo` names a project, whose workspace §9.2 resolves, opening it if need be; a bare label names a
workspace, only looked up ([§9.1]). A ```` ```herdr-prompt ```` fence, the name older notes carry, is still
read, and stays as written until a tool rewrites its record ([ADR 0012]).

The tier routes the record's prompts to a channel through config, by its minimum model and the
quotas' headroom ([ADR 0024], §9.1); a record's tier never names a harness or a model, and records
which ran it as `model` and `harness`. A prompt led by a route's command, `/<name>`, reaches a harness of kind `omp` as
`/skill:<name>`, the only form omp runs a skill in; any other kind gets it as written.

**Ids.** The id is the file name and the lookup key, derived from the ref by one function
(`vocab.RecordID`):

| Ref | Id | Example |
|---|---|---|
| GitHub `owner/repo#N` | `<repo>-<N>`, the repo name only, lowercased, each run of other characters one `-` | `quartermaster-268` |
| Linear `<workspace>/<TEAM>-<N>` | `<workspace>-<team>-<N>`, lowercased | `acme-eng-412` |
| Jira `jira:<site>/<KEY>-<N>` | `jira-<site>-<key>-<N>`, lowercased | `jira-acme-eng-412` |
| beadwork `beadwork:owner/repo/<task>` | `beadwork-<task>`, lowercased, other characters `-` | `beadwork-bw-a1b2` |
| none | a slug the creator names: lowercase letters, digits and single `-`, at most 100 characters | `ritual-weekly` |

Two GitHub repos of different owners with one name, `a/web#12` and `b/web#12`, derive one id.
The first created keeps it; the second takes `<owner>-<repo>-<N>` (`b-web-12`;
`vocab.QualifiedRecordID`), and a third that finds both taken is refused. A lookup by ref reads the
derived id's file, then the qualified id's, and takes the first whose `ref` is the ref (the
owner and repo compared in any case); it never scans the directory, so a record the developer
renamed is not found by its ref. A record with the same ref as one that exists is refused.

A record is written only by the engine ([§7]): one mutation may write any number of files, a
record and the day's journal say, under the one lock, and commit them as one change.

**The kinds.** `kind` is what a view filters on, and what `attention` reads ([§6]): `issue` (a
ticket), `batch` (several tickets run by one agent: it has no ref, and each ticket keeps its own
record, whose `batch` names it, [ADR 0023]; an older batch is an `issue` with no ref), `decision` (a question for the developer, or a process change),
`triage` (an issue that waits on the developer's triage, which `refresh` writes), `action` (a manual
action, §4.4), `ritual` (a due ritual, `ritual-<name>`, which `rituals` writes), `event` (one of bosun's
events, [ADR 0018]) and `send` (work for another repo's session). A `send` record's status is **to send** while it has no `pane`, **sent** once a send records one, **acked** once
`refresh` has read the reply (`acked: true`, keeping the `acked: ` summary with the reply's links for people); it is `DONE` when
its ref closes.

### 4.6 The dashboard

The dashboard answers one question at a glance: can the developer step out, do they owe quick
feedback, or do they need a design session ([ADR 0022])? `worklog dashboard` (also the `dashboard`
tool, verb `dashboard`) writes four files at the vault's root, the folder Obsidian opens, beside the
dated notes and `items/` (`<vault.repo>/<vault.dir>`, the root the engine and `record.Dir` resolve
against).

**The surfaces that are on** ([ADR 0031]) are the config's `[dashboard] surfaces` ([§3]). One that is
off writes nothing and refuses its own commands, naming the key. `attention` is always available.

- With `obsidian` off, the files below but `Projects.md` are neither written nor kept up, by `refresh`,
  the pulse or `worklog dashboard`, which refuses, `--force` included, as `day_sections` does; no journal
  gets the day sections; and no write gives a record a `run`. What the vault holds already stays as it
  is: the files, the sections of a note, and the `run` of a record. Turned on
  again, `refresh` gives the open records that lack a `run` theirs.
- With `terminal` off, `worklog dash` refuses, with or without a terminal, and the pulse keeps no
  `pulse.json` for it.
- `Projects.md` is the store's, not a surface's: bosun and the view model read it. `projects_active`
  makes it, adds the projects it lacks and reads it whatever is on. bosun calls that each tick, and
  `worklog note active` is the same by hand. The `profile` tool reads and sets what bosun works on in it,
  and the `view` tool the view filter, whatever is on too.

**The view model** ([ADR 0031]). Which records a section has, what a row shows and what it offers
is one pure function's answer (`viewmodel.Of`), from the records, the day, the projects switched off,
the profile and the view filter chosen, and what bosun knows of the pulse. `attention` ([§6]) lists its rows that wait on the developer, and
the files below are Obsidian's rendering of it, whose formulas are a second copy of the rules. The
sections are the views below, by the same names and in the same order: the page's, then the day's.
A manual action whose box is ticked waits for nothing, though the sections have it until its record
closes. A row has the actions of its record, whichever section it is in, the first being what its ▶ does:

| Action | Offered on | Command |
|---|---|---|
| `send`, `discuss` | an open record that has none of the others first: `send` with a prompt block, else `discuss` | `worklog send … <id>` |
| `review` | `IN_REVIEW` with a `pr`, or a run to review before it is published, one stopped at a gate `--force` passes | the same |
| `jump` | `blocked`, with a `pane`, unless `phase: refused` | the same |
| `ritual` | a ritual whose action is a command; one whose action is a sentence offers nothing | the same |
| `send back` | a run the publisher stopped, instead of any but `review` ([§9.1]) | `worklog send … <id>--send-back` |
| `answer` | a `WAITING` `triage` record with a `ref`, in phase `question`; it needs a text | `worklog note … transition`, to `WAITING` with the summary `answer: <text>`, one line ([bosun](bosun.md#once-per-state)) |

**A stopped run asks a question** (`Row.Question`), made of its `gate` and its `refusal` ([§4.5]), and it is
the row's ask wherever one is shown: in Obsidian's `ask` formula, in `worklog dash` (the row, the
record's detail and the menu of its actions) and in `attention`. It names no glob. One stopped at a gate `--force`
passes (*deny*, *size*, *review*) is **to be reviewed before it is published** (`Record.ToReview`), and is never
told of as refused: the question says what stopped it, then what else publishing would pass (that the change is
also too large, that `blocking` recommendations are open too, or that no reviewer has read the changes), then
what each choice does. *Review* opens the whole change ([§9.1]), *send back* starts the worker
again with what stopped it as its instruction. One stopped again after the developer reviewed it starts with
that (`reviewed`): `This run was reviewed before, with 1 comment. Nothing changed since, and the comment is
answered.`, or `Its commits changed since`, and how many comments are not answered; *review* then shows the
answers, and what changed since if anything did. The answers are in the record's detail in `worklog dash` too. One stopped at any other gate is refused, and is only sent back.

A path is a name the worker chose. One of more than 80 characters, or with any but ASCII letters, digits
and `._-/+@`, is named in quotes, its middle cut out and what is not printable, or could make a link or
HTML of it, shown as `U+FFFD`. That form is on the record (`shown`), so both surfaces name it alike.

| Gate | The question |
|---|---|
| `deny` | This run changed N files agents may not change without you: `<path> (+added -removed)`, …, "and others" past 5. |
| `size` | This run changed N files (or lines), more than the M it may change without you. |
| `review`, with open `blocking` items | N blocking recommendations of this run's reviewer are open. |
| `review`, with no review | This run's changes were not reviewed: `<reason>`. |
| `bookmarks`, `branch`, `project`, `format`, `sign` | what is wrong, in words of the gate's own, and the reason. This cannot be published anyway. Send it back? |

A gate with no words of its own, and a record with no `refusal`, ask as before there was one: the choices
offered, then the summary, `Review it before it is published, or send it back. review before publishing: …`.

A record's detail in `worklog dash` also shows the **diff** of the
files the `refusal` names (`run.Deps.RefusedDiff`), or why it cannot be shown. It is read from the run's
environment (`Collect`) into a repository made for it and removed after, between the `refusal`'s
commits, with no lock and nothing written to the project. It is hostile text: git reads
it with no attributes of the run's, no external diff and no textconv, every control and formatting
character is shown as `U+FFFD`, and at most 200 lines of 300 characters are shown. A file over 1 MiB is
only said to differ, and files left out are counted. The repository of a
read that was killed is removed by a later read, an hour on.

Obsidian's formulas differ where they cannot see what the code does: a `WAITING` record with a
summary that asks and no `phase` is listed as asking until a write stores the phase ([§4.5]); the
label of a send goes by `route`, not by the prompt block, though the click does what the table says;
a ritual that is no longer configured keeps its link, and one whose id lacks `ritual-` gets the
ritual label though the click does not run a ritual;
and they link no `answer`, and the *send back* of a run to review in *Waiting on you* alone. These differences are
written down, record by record, in the view model's table of cases (`viewmodel/viewtest`), and a test of
the package `dashboard` evaluates the generated base on that table: it fails on any other difference
in the records a view has, the actions its rows link, or their icon, rank, ask, reason and age, on a view
the view model has no section for, and on a function or an operator its evaluator does not know. The pulse and `attention` count the records of a project switched off,
which no section has.

The files:

- `Work items.base`: Bases views over `file.inFolder("items")`, in Obsidian's syntax
  (<https://obsidian.md/help/bases/syntax>). Every view shows the same columns, but for **held**: the state's icon
  (a formula), the action, the title, the `repo`, the `batch` it is in, the `stage`, **held** (a
  formula, in *Next*, *In progress* and *Backlog* alone, as only an `IN_PROGRESS` run is held: for a
  run whose publish is held for the signing agent, since when and why, in plain words,
  which tells it from one an agent works on; empty for any other), the `summary`, the `pr` as a
  `🔗 PR` link (a formula; `owner/repo#N` as written), the `links`, the `model` that ran it (a
  formula) and the **age** (a formula: how long ago `waiting_since` was, or the file's last change
  for a waiting record or an event without one). The summary is plain prose ([§4.5]): Bases renders
  a text property with a link inside it as raw Markdown.
  The **action** is a formula, never the raw `run` URL: empty for a finished record or one with no
  `run`, else `link(run, label)`, the label `🔁 ritual` for a ritual, `🔍 review` for an
  `IN_REVIEW` record with a `pr` and for a run to review before it is published, `▶ <route>` for one with a route, else `💬 discuss` ([§9.1]);
  `⤴ jump` when the record waits in its pane (`blocked`, with a `pane`, unless `phase: refused`), and
  `↩ send back`, a choice's link ([§9.1]), for a run stopped (`WAITING`, `phase: refused`, with a `ws`) at a gate `--force` does not pass. The **model** formula is generated from the
  config's ranked `[[model]]` list and `[tier_minimum]` ([ADR 0024]): empty when the record has no
  `model`, prefixed with `↑ ` when `model` ranks strictly above the record's tier's minimum (an
  empty or unlisted tier uses `default`), and `model` as written otherwise (at or below its
  minimum, or a model no longer in config). The views:
  - *Next*, **derived**: a formula ranks the open records, 1 for `IN_REVIEW` (a PR waiting on
    review), 2 for a record that asks (a `phase` that waits on the developer, but `refused`), 3 for kind `decision` or
    `triage`, 4 for a record pinned with a `next` rank; any other is not in *Next*. Sorted by that
    rank, then by `next`, limited to 20 rows. The rank is a `formula.rank` the view filters on
    (`formula.rank > 0`).
  - *Quick feedback* and *Design session*, which split what waits on the developer (`WAITING`
    in a phase that asks, as for *Next*, plus open records whose `kind` is
    `decision`, `triage`, `action`, `ritual` or `event`). A record is **deep**, in *Design
    session*, when its tier is `design` or `architecture` or its `phase` is `stuck`; any
    other is in *Quick feedback*. The pulse counts by the same rule, and counts a record `IN_REVIEW`
    as quick too: its PR waits on the developer's review.
  - *In progress*, *In review*, *Agent queue* (`(kind == "issue" || kind == "batch") && state == "TODO" && route` not
    empty) and *Backlog* (open, grouped by `repo`).
  - *Waiting on you*, the first on the page: the agents and publishes that wait on the developer
    for something specific, one row each, with its own columns: the action, **send back**, the
    title, the `repo`, the `stage`, the **ask** in full and the age. A record is in it when it is open, not an `event`, and either
    `WAITING` in a phase that waits on the developer ([§4.5]), or `phase: refused`, which a
    move out of `WAITING` removes (the ask is its question, above), or `blocked` (the ask is that its agent
    waits at a prompt), or `hold_overdue` (the ask is why its publish is held and what to check). A stopped run's row asks for a choice: its
    action is `🔍 review`, and *send back* links `↩ send back`, when its `gate`, or the
    one its summary names when it is from before that key, is one `--force` passes (*deny*, *size*,
    *review*; [§9.2]); otherwise its action is `↩ send back`. It never offers a jump: nothing in its pane
    can be acted on. It replaces no view: such a record is in the others too.
  - *Landed*, *Opened* and *Still moving*, which the page does not embed: a day's note does
    ([§4.1]), and each shows the records of that day. In a base embedded in a note, `this` is the
    note (<https://obsidian.md/help/bases/syntax>, "Access properties with `this`"), so each filters
    a record's date key against `this.date`, and shows nothing where there is no `date`. No `event`
    is in any. Each is grouped by `repo`, with its own columns: the icon, the title as a link to the
    record, the `pr` as a link (`owner/repo#N` too) and the `repo`.
    *Landed* is `closed` that day, `DONE` or `DROPPED`, a dropped one saying `dropped: <reason>`.
    *Opened* is `created` that day, whatever became of it since.
    *Still moving* is `changed` that day, not finished (nor a ticked manual action), with its state
    and, when it waits on the developer (a phase that asks, a kind that waits, `blocked`, or a publish held for too long), why:
    what holds its publish, else its summary, else that its agent waits at a prompt, else its kind.
    The views are live: a record shows its state of now, and one that changes again, or closes,
    leaves an earlier day's *Still moving* for the later day.

  Every view leaves out the records of an inactive project (below), and every one the page embeds those the
  view filter hides (below), by the formula `in_view`, made from the config's profiles. A view tells kinds apart by
  the `kind` property ([§4.5]), never by a file name.
- `Dashboard.md`: `cssclasses: [quartermaster-dashboard]` in its front matter, which scopes the
  snippet to it, the **pulse** block at its top (an empty `<!-- pulse --><!-- /pulse -->` pair
  until bosun writes between the markers; a regeneration keeps what is there), then a heading and
  an embed (`![[Work items.base#Next]]`) for each view.
- The **pulse** is, with Obsidian's surface on, a callout bosun rewrites each tick ([bosun](bosun.md)), through a worklog verb
  that writes only that block of the vault, through the engine, with no commit when it is unchanged,
  and keeps the cap and the budgets for `worklog dash` in its state directory. It says:
  the **pipeline** (agents running against the cap — `IN_PROGRESS` records with a `ws` and either no
  `phase` or a phase whose traits say an agent runs, `working` or `review`, the same rule bosun's
  caps use for fresh dispatches, [ADR 0028] — the agent queue's depth, PRs in review);
  the **profile** in force, its line above the pipeline's, with a link for each other choice (below);
  the **view** filter in force, on the next line, with its links and how many rows that wait on
  the developer it hides, when it hides any (no line with no profile configured, unless the property names
  one or cannot be read); what is **on you** (the rows of *Waiting on you*, then the quick and the deep counts); the **budgets**, one row of inline SVG donuts on a
  single callout line, one per window per configured account ([ADR 0020]): a grey track ring, a
  used arc coloured green when on pace, amber up to 20 points ahead and red beyond, an elapsed-time
  tick across the ring, the used percentage in the centre, `<account> <window>` below, and a
  `<title>` carrying the full text with its reset time (an unreadable account renders a grey `?`
  ring with its reason in `<title>`, and no configured accounts prints `none configured`);
  and a **verdict**, `design session` when anything is deep, else `quick unblock` when anything is in *Waiting on you* or
  quick or the pipeline is empty with its queue blocked (not when bosun is switched off), else `AFK ok`, with the time in UTC. Each
  verdict has its own callout type, so it is coloured. `worklog dashboard` keeps the block as
  bosun last wrote it.
- `Projects.md`: one boolean property per project in its frontmatter, named `owner/repo` (`true`
  or `false`, which Obsidian renders as a checkbox): the projects of the worklog's config and
  every `repo` the records name. A missing key means active; regenerating adds the projects it
  lacks, as `true`, and never flips the developer's choice. An
  **inactive** project is skipped by bosun (no dispatch, no unblock, no merge) and filtered out of
  the views. bosun's config stays the allow-list: the checkbox only narrows it.
  One more property, `profile`, is what the developer chose that bosun works on
  ([bosun](bosun.md#profiles)): a `[profile.<name>]` of the config, `none`, which a file without it means
  too, or `off`. A name the config lacks is read as `none`, and both surfaces say so, as they do of a value
  that cannot be read, a list say, which stops bosun's tick until a choice made on either replaces it. Both show the choice
  in force and switch it, `off` and `none` with no profile configured too. In Obsidian the pulse's links do,
  through the ▶s' Shell command ([§9.1]), and the page says the new choice at once; a vault without
  that command names the property to edit instead, and an edit by hand shows in the pulse from bosun's
  next tick. `worklog dash` has the key `p`.
  And one, `view`, is the **view filter**, whose records the developer has the dashboard show: a
  `[profile.<name>]` of the config, or `none`, every project, which a file without it means too. It is a
  choice apart from `profile`: neither changes the other, and bosun never reads this one.
  - With a profile chosen, the views the page embeds, *Waiting on you* included, show the records whose `repo`
    is in it (`owner/repo` or `<owner>/*`, in any case) and those with no `repo`. Those of any other project,
    one in no profile included, are hidden, and an inactive project's stay so.
  - The pulse counts every hidden row that waits on the developer: one of *Waiting on you*, and a decision,
    triage, manual action, ritual or event too. They are the rows `attention` still lists.
  - Not filtered: `attention`, the pulse's counts, verdict and budgets, and a day's *Landed*, *Opened* and
    *Still moving*, in a note or in `worklog dash`.
  - A name the config lacks, `off` among them, is read as `none`, and a value that cannot be read hides
    nothing: both surfaces say so.
  - It is switched as `profile` is: by the pulse's links, by the property, by the `view` tool, and by the key
    `v` in `worklog dash`. Obsidian's views follow the property at once; after an edit by
    hand, the pulse's line and its count follow from bosun's next tick. A change of the config's profiles
    reaches them with the next `refresh`, which regenerates `in_view`.
  - A view of the base that the developer edited before it had the filter is kept as it is (below), so it still
    shows every active project, whatever the pulse's line says is shown or hidden. To have it follow the filter, add
    `formula.in_view == true` to its filters, or run `worklog dashboard --force`, which replaces every edit
    of the dashboard's files, not that view's alone.
- `.obsidian/snippets/quartermaster-dashboard.css`: state colour accents and compact tables,
  scoped to the page's class. The developer enables it once in Obsidian (Settings, Appearance,
  CSS snippets).

They are written through the engine in one commit. The developer may edit them, and what a newer
worklog generates reaches them **part by part**. The parts are the base's filters, each of its
formulas and each of its views, the page without its pulse, the page's *Waiting on you* section, and
the snippet. `.obsidian/quartermaster-dashboard.json`, the **manifest**, written in the same commit,
keeps for each part the digests of what was generated. So:

- a part whose content is one a worklog generated is **untouched**, and is regenerated. A part of the
  base is compared by what its YAML says, not by its layout, since Obsidian lays the whole file out
  anew when anything in it changes. What worklogs older than the manifest generated is known by
  digest, from a list in the binary, but for the **model** formula of a config with models, which is
  recognised only while that config is the one it was generated from;
- any other content is the developer's **edit**, and is kept;
- a part the file lacks is added when none was ever generated for it, and is otherwise one the
  developer took out, and stays out. In a vault with no manifest, that is told only of the formulas,
  *Waiting on you* and the three views of a day, which are added, and of *Quick feedback* and
  *Design session* in a base of the first dashboard (an `icon` formula and no `action`), which is
  older than they are; any other view it lacks was taken out;
- anything else in a file, such as a view of the developer's own, is kept.

`refresh` does this each time to the files that exist, and creates none; `Projects.md` is left to
`worklog dashboard` and `projects_active`. There is no version to compare: the generated content is what differs. Its
`warnings` name, per file, the edits it kept where the generated part changed since, the formulas the
base lacks and the views it lacks that the page or a day's note embeds. `worklog dashboard` does the same, creates the
files that are missing, and settles the edits it keeps: `refresh` names them again only when the
generated part next changes. A part whose last generation is a later one than the running binary's is
left by `refresh`, with a warning, so a server that still runs an old binary does not undo a new
one's work. The manifest tells which generation was written last, not which binary is the newer, so two other
cases read the same: a binary that goes back to an earlier text of a part, and one that runs after an older binary's
`worklog dashboard`. There too `refresh` leaves the untouched part and warns each time, until
`worklog dashboard` is run, which writes the running binary's own. `--force` alone overwrites an edit: it replaces the
files whole. The page never gains the embed of a view the base lacks, and a file that is not a base is
kept. A second run changes nothing. To open
it, run `worklog dashboard` once, then open `Dashboard` in Obsidian; the views refresh as the
records change.

**In a terminal**, `worklog dash` shows the same view model ([ADR 0031]): the pulse, then every
section in order, each row with its icon and title, the labels of the actions it offers and the
fields its Obsidian view shows, which a test compares with the columns of the generated base; a
section grouped by `repo` has a line per project. The age is counted from `waiting_since` alone. Under
the pulse, each configured account's budget shows its name (and, for a kept reading, its age) followed
by one line per window in columns aligned across all accounts: the window's name, a block-character bar
(eighths for the partial cell, scaled to the pane's width between a minimum and a maximum) with a pace
mark at the elapsed share, the percentage used, the time until reset in at most two units (empty when
unknown), and `past the mark` when the window's share used exceeds its elapsed share (which compares
directly against the elapsed-time mark and differs from the account's `ahead of pace` verdict, where
`quota.Evaluate` allows `pace_margin` and `grace`, [ADR 0020]). A window whose reset has passed since
the reading shows `reset since the reading` with no bar. Colour carries only the account's pulse
verdict, and an account whose usage could not be read shows its name and why on indented lines wrapped
to the pane's width, with no bar (a kept reading whose last read failed shows that reason the same way). The arrows or `j`/`k` move between rows,
tab and shift-tab between sections, enter opens a record's detail (the frontmatter worth reading,
its summary in full, the comments of the last review before publishing with their answers, its recommendations with the open `blocking` ones first, its body), escape goes
back, `p` switches the profile, `v` the view filter, `r` reads again and `q` quits. The dashboard itself writes no record and takes no lock.

`a` invokes an action of the row, or of the record whose detail is open: the one it offers, or one
chosen from a menu. The dashboard then runs what `viewmodel.Action.Command` gives, with the `worklog`
it was started as, today's date, `--config` when the dashboard was given one, and always `--vault`
with the repo it loaded (as absolute paths): `worklog send` ([§9.1]), or `worklog note transition`
for an answer, or `worklog note profile` or `worklog note view` for the choice made in the menu that `p` or `v` opens,
which starts on the one in force. A jump is a send too, whose process focuses the pane. A review and a ritual
open a tab carrying the same `--config` and `--vault` flags, which the dashboard
does not wait for.

- **Asked first.** Nothing is confirmed here: a review, which may merge or publish, asks in its tab, with the
  change in view. An action that `NeedsText`, an answer, shows the question and
  takes one line, typed or pasted; an empty one cancels. `ctrl+o` opens the text in `$VISUAL`, else
  `$EDITOR`, a shell command that may have arguments, on a temporary file: what is left there,
  trimmed, is the answer. Several lines are joined into one, which goes back to the input to be
  looked at before it is sent, as does the text of an editor that fails or changes nothing. The
  records are read again before an editor's text is sent.
- **Of the record it was opened on.** What is asked stays about that record while the rows move. When
  the last read no longer has the record offer the action, nothing runs; when its summary changed,
  the new one is shown first. A text typed is kept in both cases.
- **Beside the dashboard.** The command has no terminal and no input, and its output is captured. A
  line above the status says that it runs, then how it ended: what it printed, or the last line of a
  failure. Up to three are shown; escape, in the sections, clears those that ended,
  once the records were read again. A record takes one
  action at a time, and the next only once the records were read after the last ended. No command has a
  time limit, and none is killed, which could leave half of what it does: `x`, on the record of one that
  hangs, stops waiting for it, or for a switch of the profile or the view when that record has none running. The record then takes another action, and how the first ends is still
  shown. The text of an
  answer that failed is there when the input is opened again, which says so, and names the question it
  was written for when the record asks another by then. Quitting closes the dashboard at once,
  then waits for the commands that still run, but for those given up with `x`, telling how each ends and
  which texts were not, or perhaps not, sent.

It looks at the records' directory, `Projects.md` and `pulse.json` every second, by each file's size
and modification time, and reads them all again when one changed, and every 30 seconds whatever they
look like, for the day and the ages. On the same cadence it checks the configuration file's content
(following symlinks, so a Nix-managed link swap counts) and reloads it when it changes, rebuilding
what it made from it (environments, machines, surfaces, and any open refused run's diff); a changed
file that fails to load (including a previously loaded default file disappearing) keeps the last good
configuration and shows the error on its own alert line, retrying at most every 30 seconds while an
error holds so fixes outside the file take effect too, and non-fatal findings such as disabled
private trackers appear on their own alert lines. It also checks whether the executable on its
invocation path has been replaced (symlink target, file identity, size or timestamp) and shows
`restart to run the new version` without restarting itself; this warning cannot fire if the process
was started directly by an immutable `/nix/store` path that never changes. `pulse.json`, in the worklog's state directory, is the cap and
the budgets as the `pulse` tool was last given them: no record has them. When the tool cannot keep
them it says why in `budgets_not_kept`, and does not fail. A read that fails keeps the
last view, and the status line says so: no records' directory, or records none of which can be read.
One record that cannot be read hides no other: the status line names it, and its detail, when open,
stays as last read and says that the record is not readable, or that it is gone. A line too long for the
terminal is cut in the sections and wrapped in the detail. There is colour only when `NO_COLOR` is
unset, and it is never the only sign of anything. Each action's `[label]`, on a row and in the
detail, is coloured apart from its line in the terminal's 16 ANSI colours, while the label's words carry the meaning without
the colour. Control and formatting characters in a record's
text are shown as `U+FFFD`. When its input or output is not a terminal, or `TERM` is `dumb`, it
prints the view once as plain text, uncut, and exits.

### 4.7 The journal, and `worklog migrate`

`day_open` — or today's first journal write (`objective_set`, `part_write`, `status_set`,
`process_set`) — writes the day's **journal**: the front matter (`date`, `previous`, `projects`, `tags`), the
title, the status line, and an *Objectives* table holding the previous note's unmet objectives, the
rows whose progress is not `DONE` or `DROPPED`, copied as written, byte for byte (a padded table's
padding, a refinement's stamp), then, with Obsidian's surface on, the day sections ([§4.1]). It has no *Next*, no buckets, no *Carry-over* and no *Process*; a Part
section is written by the first `part_write` for a project, which also lists the project in the front
matter. The previous note may be of the old layout or a journal: only its objectives are read. A
journal prepared ahead, or opened lazily by an earlier write, is kept by `day_open`, and gains only
the unmet objectives it lacks, by their text without a refinement stamp, and the day sections it lacks.
A note of an earlier day gains those only by `worklog note sections '{"date": "<date>"}'`, which the
developer runs. [`carryover_verdict`](#6-mcp-tools) is gone: it answers every call with an error
naming ADR 0021.

`worklog migrate [--date <date>]` (also the `migrate` tool and verb) is the one-off from the old layout
to records. It reads the latest dated note, up to today, that has a unit only the old layout has (*Next*,
a bucket, *Carry-over*, *Rituals*, *Bosun* or *Process*; a journal has none), or the note of `--date`,
and refuses one that does not parse. It never rewrites that note, nor any other: the notes before the
cutover are history. Every **open** item becomes a record, in one mutation and one commit:

| Source in the old note | Becomes |
|---|---|
| a work item (`^<id>`) in a bucket or a Part, not `DONE` or `DROPPED` | a record: `state` from its icon, `title` its title without its ref link, cost, route, tier, sent status and summary, `ref`, `tier`, `route`, `summary`, the dispatch marker as `pane` and `ws`, its prompt as the body's `qm-prompt` block (under the new id) and the `run` link of a vault with Shell commands |
| a line led by a state icon with no id, in a bucket | a record of the same fields with no id of its own; its leading link is its ref |
| an unticked manual action: a box in a bucket, a Part, *Next* or *Process* | a record of `kind: action` with `done: false` |
| a *Process* line | a `decision` record |
| a work item of *Rituals*, or one whose id starts `ritual-` | `ritual` |
| a work item of *Bosun*, or one whose id starts `bosun-` | `event` |
| a *Carry-over* row whose verdict is not `keep`, `drop` or done, and whose item is not in this note | a record: the row's item (a leading link is the ref, a trailing `(owner/repo)` the repo), its state cell as `state` (a leading icon or state name; `TODO` else) and, left over, its `summary` |

Objectives are not records: they are the journal's. The `kind` is the first that fits: the id prefix
(`bosun-`, `ritual-`) or section above, else the bucket (*Decisions for you* `decision`, *Triage*
`triage`, *Your actions* `action`, *Sent to other repos* `send`); a bucket with no kind of its own
(*Agent queue*, *Waiting*, *Outside input: chase*), a Part, and a carry-over row give `issue` with a
ref and otherwise `decision`.

**Ids** follow §4.5: a record with a ref has `vocab.RecordID(ref)` (`web-14`, the store's qualified id on a
collision); one with none has the slug of its old id (`ritual-weekly`, `vendor-cred`; `record.Slug`:
runs of other characters become one `-`, so `bosun-x--2` is `bosun-x-2`) or, with no id, of its
title, at most 90 long, made unique in note order with `-2`, `-3` (`item-<line>` for a title with no
letter or digit). **The old id is kept two ways**: the migrate output has `ids`, a map from every old
id to its record's id, and the record gets a `was: <old id>` property when the two differ. `was` is no
key of §4.5's schema: that schema keeps every unknown key as written, so it round-trips. A carry-over
row's old id is the one of its link, in the older note it names. The body starts with
`Migrated from [[<date>#^<old id>]].`, which reaches the old item's prose; a cost (the schema has
none), a sent status and a carry-over verdict follow as lines of free notes. `created` is the migrated
note's date. A `Next` line that links a migrated item, or a `Next` checkbox with no id (which is
its own action), ranks it: `next` 1..n in Next's order. **A ref seen twice keeps the later** item's
record, filled with what the earlier held and it lacks (prompt, dispatch marker, tier, route, cost,
summary, rank); `merged` in the output lists the earlier ones.

**Idempotent**: an item whose record exists, found by its ref or, for an item with none, by the id it
would get, is left alone and listed in `existing`; a second run writes nothing and makes no commit.
The result: `{source, created, existing, merged, ids, warnings?, changed, committed, skipped?}`, each
of `created` and `existing` listing `{old?, id, kind, state, title?, ref?, from}`, `from` the bucket or
section it was in. The commit is `worklog(<today>): migrate: migrate <source>: <n> records created, <m>
existing`.

## 5. Phases

The day's cycle (open, unblock, AFK, land, capture, close) is judgement, and stays in the
skill ([`skills/worklog/SKILL.md`](../skills/worklog/SKILL.md)). Each phase ends with a
`refresh` and the tool calls that write its result (records, Parts, the status line and *Next*'s
ranks). The tools below are the only way the skill writes the vault.

## 6. MCP tools

Every mutating tool takes the vault's lock ([§7]), re-reads what it writes, applies one
transition, writes, and commits one jj change. It does not run `refresh` first
([ADR 0008]). Every tool returns the affected units as structured JSON and, for a write, the path
of the file it wrote (`path`, with `changed`, `committed` and `skipped?`).

`item_upsert`, `batch_upsert`, `item_transition`, `action_upsert`, `next_set`, `day_read`, `record_read`,
`attention`, `refresh`, `rituals`, `prompt_send`, `task_dispatch` and `worklog send` act on
records ([§4.5], [ADR 0021]): they take the vault-wide lock, write one or more files (a record,
and the journal when `item_transition` files a Part), and commit once. `day_open`,
`objective_set`, `part_write`, `status_set` and `process_set` write the journal ([§4.1], [§4.7]):
when today's journal (UTC) does not exist yet or is empty, the first write opens it lazily as
`day_open` does and applies its own edit in the same mutation and commit, setting `opened: true`
in the result; an explicit `date` other than today with no journal is still refused without
creating a file. Reads (`day_read`, `attention`) never create a journal. `date`, where a
tool takes one, is the journal's (the commit's and a close date): records are not dated. A tool's
input is the JSON object its schema gives; `worklog serve` lists them, and the rows below name each
tool's fields.

| Tool | Does | Draft equivalent |
|---|---|---|
| `day_open` | Create today's journal ([§4.7], [ADR 0021]): the front matter, the title, the status line (`open`) and an *Objectives* table holding the previous note's unmet objectives (progress not `DONE` or `DROPPED`) as written, then, with Obsidian's surface on, the day sections *Landed*, *Opened* and *Still moving* ([§4.1]). No *Next*, no buckets and no *Carry-over*: the open work items are records, on the dashboard. The previous note is the latest dated note before today that is not empty, of the old layout or a journal; one that does not parse is refused, naming its errors. A note that already exists and is not empty — prepared ahead or lazily opened by an earlier write — is kept: it gains only the unmet objectives it lacks (by their text without a refinement stamp, so `added` is `0` after a lazy open), after its last row or in a table or section it is given, and the day sections it lacks, and its status line is rewritten as `open`; nothing else is written, and a note whose status line reads `open` already and which lacks nothing is left as it is. A note that does not parse is refused. Returns `{path, date, previous?, status, objectives, prepared, added, committed, skipped?}`, `objectives` every row of the journal's table. | `session_init_plan` |
| `day_sections` | Add the day sections ([§4.1]) a note lacks, under its objectives, else its status line, else its title: `{date}`, required. For a note of an earlier day, of the old layout too: nothing else adds them to one, and only the developer asks for it. A note that has them is left alone; an old note's heading icons are derived again, as on any write. A date with no note is refused, but for today, whose journal it opens as any journal write does. Refused with Obsidian's surface off ([§4.6]). The CLI verb is `sections`. Returns `{path, opened?, changed, committed, skipped?}`. | — |
| `day_read` | Return the day's note and the open records, read-only: `{date?, repo?}` → `{path, note, errors, records, warnings?}`. `note` is the journal as structured data (status, objectives, Parts by project, parse `errors`), without the day sections, which hold only embeds; a note of the old layout, read for history with `date`, also shows its buckets, *Next*, carry-over and *Bosun* (`note` keeps their fields). `records` is every open record (`state` not `DONE` or `DROPPED`, and not a ticked manual action) as it is **now**, whatever the `date`: those with a `next` rank first, by rank, then by `repo` and `id`. Given `repo` (`owner/repo`; a malformed one is refused, naming it), `records` holds only the open records whose `repo` matches, and `note` keeps `status` and `objectives`, keeps only that project's entry in `projects`, and drops `bosun`, `carry_over` and `process`; without `repo`, the output is unfiltered. Each record is a *record view*: `{id, path, link, state, title?, repo?, ref?, batch?, tier?, route?, labels?, summary?, pr?, links?, next?, run?, kind?, action?, done?, created?, closed?, prompt?: {to, body}, dispatch?: {pane, pane_machine?, ws, machine?, model, harness, harness_version?}}`, where `path` is `items/<id>.md` and `link` its wikilink `[[items/<id>\|<title or id>]]`. In `dispatch`, `pane_machine` is the configured machine whose rex has `pane`, and with none the pane is on this one; `machine` is the one `ws` is on, absent when that is this one and it has no name in the config ([§4.5]). The two may differ: a reviewer's pane is here, wherever the checkout is. bosun's unblock pass asks its own rex about a `pane` only when `pane_machine` is absent. A file of `items/` that is no record is skipped and named in `warnings`. A day with no journal is no error when no `date` is given and writes nothing: `note` is `null`, `path` is empty and `errors` is empty, and `records` is still the open records, as they need no journal (ADR 0021). A `date` named with no note is an error. | — |
| `attention` | List what waits on the user, read-only ([ADR 0014]). `in_session`: every agent pane whose program status is `blocked`, with the record whose `pane` marker records it, if any, except that a sandboxed, unattended record (`ws`, sandboxed `harness`, `unattended: true`) appears only once `blocked: true` is set or `refresh`'s `blocked-panes.json` has seen its pane blocked longer than `[refresh] blocked_after` (default 2 minutes); a blocked pane no record names, or one of an attended or unsandboxed record, or any with no state directory, still appears at once. A sandboxed, unattended pane held back that no `refresh` has timed yet is one line of `warnings`, so a stuck worker is not hidden for good when `refresh` is not running or cannot write the file. `async`: every open record (a manual action is not one), by id, with its `project` (`repo`, absent when it has none), `item` (the record id) and `pane` where known, whose `why` is the first that fits its `phase` ([§4.5]; `text` is the summary without the words that say the phase): `review before publishing` and `publish refused` (phase `refused`, at a gate `--force` passes and at any other; `text` the question it asks, [§4.6], or the gate and why for a record with no `refusal`, `choices` what the developer can do with it, `send back` and, for the first, `review` before it: the links of its row, [§9.1]), `publish held` (`hold_overdue`; `text` why, what to check and since when), `question` (`WAITING`, phase `question`), `stuck` (phase `stuck`, with the record's `tier` and `ref`), `exited` (phase `exited`; `pane` is where it was), `stalled` (any other phase that waits on the developer, `stalled` or `refused-report`; `pane` for `worklog jump`), or by `kind`: `decision`, `triage` (with its `ref`; [ADR 0018]), `ritual` (`title` is the ritual name when the id is `ritual-<name>`, else the record's title; `scope` the scope of the configured ritual of that name, empty when none is configured or the id lacks the prefix; `text` the check's reason, the record's summary; [ADR 0019]) and `event` (an event of a tick; `text` its summary; [bosun](bosun.md)). The kinds are `record.KindDecision`, `KindTriage`, `KindRitual` and `KindEvent` (§4.5); a record of kind `issue` or `send` never appears, and labels are not read. `date` is accepted and ignored: records are not dated. The rex of every configured machine is asked, and an entry's `pane_machine`, in both lists, names the one its pane is on, absent for this one: what `jump --machine` takes. `machine`, in `async` alone, is the one the run's checkout is on ([§4.5]), which may be another. One whose rex fails, or is not found, adds nothing to `in_session` and is a line of `warnings`; the rest is still returned, and a record marked `blocked` whose pane is there is in `async` with `why` `blocked`. | — |
| `objective_set` | Add, refine (stamping `(refined HH:MM UTC: <reason>)`) or settle an objective of the journal: `{date?, row?, objective?, done_when?, state?, progress?, reason?, at?}`. No `row` adds one (`objective` and `done_when` needed; `reason` and `at` refused); a `row` (1-based, table order) changes that one: a new `objective` or `done_when` is a refinement and needs `reason` (`at` the user's HH:MM, else the clock's), `state` and `progress` set its progress cell, and a `WAITING` or `DROPPED` objective needs its `progress` to say why. Opens today's journal lazily when missing (`opened: true`); refuses an explicit date other than today with no journal. Returns `{path, opened?, changed, committed, skipped?, row, objective}`. | `session_init_plan` |
| `item_upsert` | Create or update a work item, a record ([§4.5]): `{date?, id?, repo?, ref?, title?, tier?, route?, kind?, labels?, prompt?: {to, text}, body?, state?, reopen?, unattended?, reopened?}`. There is no bucket. `ref` (`owner/repo#N`, `#N` in `repo`, `<workspace>/<TEAM>-<N>`, `jira:<site>/<KEY>-<N>` or `beadwork:owner/repo/<task>`; a bare `ENG-412` is refused) names the record: its id is derived from it (`vocab.RecordID`), a record with no ref needs `id`, a slug, and `id` given with a ref must be the derived one. A record is found by its ref, else by `id`; one that is not found is created, and needs a `title` (`created` is `date`, today by default; `state` is `TODO` unless `state` says; a GitHub or beadwork ref's `repo` is the default `repo`, and the project that tracks a Jira ref's, which the record cannot leave). On create and on update, a leading link in `title` pointing to the record's own `ref` (compared case-insensitively) is removed along with its `: ` or ` — ` separator; a leading link to any other issue is kept, and a title that would be left empty is refused. An update changes only the fields given and keeps `state`, `summary`, `next` and the dispatch marker; `state` on an existing record is refused (`item_transition` moves it). `reopen: true` first moves a finished record back to `TODO` ([§4.3](#43-transitions)); it reads the record's `pr`, when it has one, to keep it only while open, and refuses when that cannot be read. `unattended: true` makes the reopen bosun's, and `reopened` (RFC 3339, with both) is kept on the record; neither is set by hand. A ref cannot change; `"ref": null` clears it, keeping the id; `null` likewise clears `tier`, `route` and `prompt`, and `"labels": []` clears the labels. A tier outside the list the binary cuts from the embedded skill's tier table ([ADR 0005], [ADR 0011]) is refused, naming the valid ones. `prompt` writes the body's `qm-prompt` block and, on a vault with a Shell commands id and Obsidian's surface on, sets `run` (the ▶ URL, the one a note's button has) when it is empty; `body` replaces the free notes, the body outside the prompt block. `kind` is `issue`, `batch`, `decision`, `triage`, `ritual`, `event` or `send` (§4.5): a new record with a ref is an `issue` when it says none, one with no ref needs it, an update changes it when given, on a `TODO` record only (or one `reopen` just moved there), and `action` is refused (`action_upsert` writes it). `labels` are the issue's own labels and mean nothing to a view. A manual action is refused (`action_upsert`). When the record as written is `TODO`, its route starts with `/` and it has no prompt, the result's `warnings` names it: starting it cannot send that command. The write goes through all the same. Returns `{path, changed, committed, skipped?, created, record, warnings?}`; one commit, `item_upsert: create <id>` or `update <id>`. | — |
| `batch_upsert` | Create or rewrite a **batch** whole ([§4.5], [ADR 0023]); the CLI verb is `batch`: `{date?, id, repo, title, tier?, prompt, members}`. It writes the record `id`, of kind `batch` with no ref, its `repo`, `title`, `tier` and a prompt block to `repo`, and sets `batch: <id>` on each record of `members`; a record that was a member and is not listed loses the key. One mutation: any refusal writes nothing. A member is an existing record of kind `issue` with a ref, in `repo`, not in another batch that is open, and free for the batch to claim ([§9.2]); one that is not refuses the write. So does a batch that is `IN_PROGRESS`, `DONE` or `DROPPED`, and an `id` of another kind. It moves no state: `task_dispatch` does. Returns `{path, changed, committed, skipped?, created, record, members}`; one commit, `batch_upsert: create <id>: <members>` or `update …`. | — |
| `item_transition` | Move a record through [§4.3]: `{date?, item, to, summary?, part?}`, `item` its id. A move to `DONE` or `DROPPED` sets `closed` to `date` and clears its `next` rank; a move out of `TODO` is the claim ([ADR 0021]). A move to the record's own state, in any state, rewrites only its `summary` and needs one. A manual action, a record with a `done` key, can only be ticked: `to: DONE`, no summary; the box becomes `done: true` and the state `DONE`. With `part: N`, in the same commit the journal of `date` gains a line at the end of Part N of the record's `repo`: `- <state icon> [[items/<id>\|<title>]] — <summary>`; the line is not added when the Part links the record already, and a record with no `repo`, an explicit date other than today with no journal, or a journal with no section for the repo or no such Part is refused, writing nothing (`part_write` opens today's journal and writes the project's section and Part). Returns `{path, changed, committed, skipped?, from, to, item, part?: {repo, part, linked, line?}}`; one commit, `item_transition: <id> <from> to <to>`, `, into Part N` when it files. | `task_update_state` |
| `part_write` | Create or rewrite one Part of a project whole: `{date?, repo, n, kind, title?, icon, body?}`; `kind` is `Human session`, `Agent batch` or `Land`, `icon` 🔄, 🔍 or ✅ (written, never derived), `body` markdown under the heading: lines, a table, anchors, no heading and no work item. Opens today's journal lazily when missing (`opened: true`), so bosun's first Part write of the day opens it too; refuses an explicit date other than today with no journal. A project the journal has no section for gets one, listed in the front matter; a Part `n` that exists is rewritten, else added in number order. Returns `{path, opened?, changed, committed, skipped?, created, repo, part}`. | — |
| `action_upsert` | Create, reword or move a manual action, a record of `kind: action` with a `done` checkbox ([§4.4], [§4.5]): `{date?, id, text?, repo?}`; `id` a slug, `text` its title (needed to create), `repo` its project. It writes `done: false` on create and never ticks or unticks: `item_transition` ticks it, and nothing unticks it. An `id` that is a work item is refused. Returns `{path, changed, committed, skipped?, created, action}`, `action` a record view. | — |
| `process_set` | Legacy: edit the *Process* list of a note of the old layout (§4.7, Appendix A): `{date?, entry?, text?, settle?}`. No `entry` adds one at the end of the note; a 1-based `entry` rewords (`text`) or settles (`settle`) it. Opens today's journal lazily when missing (`opened: true`); refuses an explicit date other than today with no journal. Nothing carries *Process* forward, and `day_open` writes none: a process change to keep is a `decision` record. Returns `{path, opened?, changed, committed, skipped?, process}`. | — |
| `next_set` | Write the pins of *Next*, the hand-ranked records it shows after the derived ones ([§4.6], [ADR 0022]): `{date?, ids}`, `ids` at most five records in the order to take them. Each gets `next` 1..n, every other record loses its `next`, in one commit (the commit holds exactly the files whose rank changed). An unknown id, a repeated id and a finished record are refused, writing nothing; an empty `ids` clears *Next*. Returns `{path, changed, committed, skipped?, next, cleared, warnings?}`: `next` the record views by rank, `cleared` the ids that lost a rank, `warnings` one line for each ranked record that is `TODO`, with a route starting with `/` and no prompt, so starting it cannot send that command; the write goes through all the same. | — |
| `status_set` | Rewrite the journal's status line: `{date?, text, label?, at?}`, `**HH:MM UTC, <label>:** <text>` at the clock's time, or `at`. Opens today's journal lazily when missing (`opened: true`); refuses an explicit date other than today with no journal. Returns `{path, opened?, changed, committed, skipped?, status}`. | — |
| `carryover_verdict` | Removed ([ADR 0021]): the journal has no carry-over. It takes any input and answers with an error naming the ADR, which says a record stays open until `item_transition` closes it. | — |
| `migrate` | One-off: turn the open work items of the latest note of the old layout (or of `date`), and its carry-over rows not closed, into records, in one commit (§4.7): `{date?}`. Returns `{source, created, existing, merged, ids, warnings?, changed, committed, skipped?}`. Idempotent: a record that exists is left alone and listed. The old note is never rewritten. The CLI form is `worklog migrate [--date <date>]`. | — |
| `refresh` | Reconcile: each record's `blocked` key with its pane's status in rex (the fact `attention` lists as `in_session`), for every record with a `pane`, writing only a change (a sandboxed, unattended record's pane waits past `[refresh] blocked_after`, default 2 minutes, tracked in `blocked-panes.json` under the worklog's state directory; an attended or unsandboxed record is marked at once), and dropping the `pane` of a refused publish whose tab is closed; once its changes are written, closing the tab of each reviewer and responder whose file was read, and dropping that `pane` ([§9.2]); bringing the dashboard's files up to date ([§4.6]), with a `warnings` line per file for the developer's edits it kept and the parts it lacks; the state of every ref, GitHub's or Linear's ([ADR 0013]): a Linear issue in a `completed` workflow state is evidence for `DONE`, `canceled` (or `duplicate`) for `DROPPED`, each summary naming the Linear state, and any other state leaves the item; a Linear API failure, or a ref whose workspace has no `[linear.<workspace>]`, skips that item with why and fails no other step; a private task's ([ADR 0017]) beadwork state: a task closed in beadwork is evidence for `DONE` on its open item, the summary naming beadwork's state (`beadwork state closed`, with the reason bw recorded), and a task still open leaves it; for a `DONE` item whose ref is a private task still open in beadwork, it closes the task through bw, once, with a reason naming the record (`worklog record <id> is DONE`), listing it as applied with `task` set, and a later `refresh` finds it closed; a `DROPPED` item leaves its task open; a task bw would not read or close is a `warnings` line naming it, and fails no other step; GitHub's rate-limit budget, read with `gh api rate_limit` (which costs none): a resource below 10% of its limit is a `warnings` line with what is left and when it resets, and `refresh` runs anyway; with the default identity, whose budget it is, in `skip_identities`, there is none (bosun's tick instead skips its passes for the projects of the GitHub identity whose budget is low, [`bosun.md`](bosun.md#the-rate-limit-budget)); Jira tickets ([ADR 0034]): the open ticket of an `issue` record is moved to the status its project names for the point the record, or its batch's, has reached: `in_progress`, `in_review`, or `done` once its pull request has merged with no other open one on the run's `branches` and one of them closes the ticket by a closing keyword (a merged one that closes none, as a first part's, leaves the record and its ticket open), which also makes the record `DONE`. A move is only forward, once per point (`ticket_point`), and listed as applied with `ticket` set; a status the workflow does not allow is one `warnings` line naming the ticket, as are, once each, a merged ticket left open because its project names no `done` and an open ticket whose `DONE` record's pull requests were closed unmerged or do not close it (they are not read again); a ticket left open for any of these when its record is `DONE` is also noted at the end of that record's summary, `ticket left open: <why>`; and a call that fails is one too and is tried again by the next `refresh`; a ticket in a done status category makes its record `DONE`, or `DROPPED` when its resolution is that of work not done, and a ticket that cannot be read skips the record, saying why; triage ([ADR 0018]): for each project the config names, it lists the candidates of the project's shared tracker (its Linear team when `projects."o/r".linear.team` names one, its Jira project when `projects."o/r".jira.project` does, else its GitHub repo) and of its private tracker, through the tracker's `Triage` call, except GitHub repos, which it lists by owner: one search for all of an owner's configured projects (their open issues carrying none of `ready-for-agent`, `ready-for-human` and `wontfix`, so a `needs-info` issue that also carries one of those is not listed; nor is anything of an archived repo, and a repo that does not exist or cannot be read is absent from the search with no warning, as one with issues disabled is), reading through the ETag cache the comments of each `needs-info` one to tell whether its reporter replied, and falling back to `Triage` per project for an owner whose search is truncated or incomplete; a project whose GitHub identity is not its owner's is listed alone too, as its own; any other failure of the search, or of a comments read, is that tracker's failure for the projects it hides. A GitHub issue with sub-issues and no state label is an epic parent, not a candidate: it has nothing to triage of its own, and only a `needs-triage` or `needs-info` label makes it one, by the rule of any other issue. It adds one `TODO` record of kind `triage` per candidate that no record tracks yet, with the issue's ref and title and the id the ref gives (`web-12`, `acme-eng-412`, `beadwork-bw-a1b2`); a candidate whose ref a record of another kind holds is left to that record; it retitles an item whose issue was renamed, reopens one it moved to `DONE` itself (`left_triage: true`) when its issue needs triage again ([§4.3](#43-transitions)), and moves a record of kind `triage` with a tracker ref to `DONE` with `left_triage: true`, the summary starting `left triage:` and saying why (closed, labelled into a state past triage, an epic parent, or `needs-info` and waiting on the reporter), once its issue is no longer listed. An open record of kind `triage` of any other project, one reached by convention or an `<owner>/*` table (made by [bosun's triage](bosun.md#triage) or `item_upsert`), has its issue read and is closed by the same rules, though no candidate of that project is listed, added or reopened; a `labels` key of a record of kind `triage` is replaced with its issue's labels whenever the issue is listed or read, listed as applied when that is all that changed. A `needs-info` issue's record that is `IN_PROGRESS`, or `WAITING` in a phase that asks or with a summary that starts `answer:`, is left open ([bosun's triage](bosun.md#triage)); an epic parent's with no state label is closed in any open state, a running or asking one included, since bosun triages no epic parent, even once its question is answered. It touches no other record: not one of another kind, with no tracker ref, or whose ref the project's trackers do not list, and it never reopens one the user moved. A tracker that cannot be listed is a `warnings` line naming the project and the tracker, fails no other project's or tracker's step, and closes none of its items; rex's state of every dispatched record. Applies only transitions the evidence proves ([§11]). On an `IN_REVIEW` record with a `fresh` dispatch (`ws`) whose worker is `idle` or `done`, it closes the dispatch's tab under the same guards and drops `pane=`, keeping `ws` and the checkout for unblock to reuse; a `working` or `blocked` worker is left alone. The guest of an `IN_REVIEW` or `WAITING` run that has no agent's tab is stopped, not deleted ([§9.2]); one of a run that was never claimed is stopped and deleted, with a `warnings` line ([§9.2]). On a `TODO` record with a `pane` and no `ws` (from a send, [§9.1], a `triage` record included), once rex no longer lists the pane it drops `pane` while keeping the record `TODO`; a pane rex still lists is kept whatever its agent's status, and a rex read failure leaves it as skipped with why. On a record of kind `triage` with a `pane` and no `ws` that is `DONE` or `DROPPED`, or that this `refresh` moves there as its issue left triage, it closes the pane's tab and drops `pane` in one pass: only the tab of a triage's own agent (§9.1), or of a pane no agent runs in; a `working` or `blocked` agent, or a tab that holds another pane too, is left, with `pane`, to a later `refresh`, listed as skipped with why; another agent in the pane (renamed, or a session's that a send reused) keeps its tab for good, and the record only drops `pane`. A `WAITING` triage record keeps both. Each pane in any record's `old_panes` ([§4.5]), whatever its kind and state, has its tab closed under those same guards, so a replaced agent's tab closes once it is `idle` or `done`, though the record is open: the pane leaves the list when its tab is closed or gone already, or another agent is in it; a `working` or `blocked` agent, a tab that holds another pane, or a rex failure keeps it, listed as skipped with why; the record's `pane` is never closed through the list. A record's spare checkout (`spare_ws`) is removed once its run is published, or the record is finished or `TODO`, and its pane, when it has a `ws`, is gone ([§9.2]). On a `DONE` or `DROPPED` record with a `fresh` dispatch, the same `refresh` that moves it there also closes the dispatch's tab, under the same guards, and, once the tab is closed or gone, removes the dispatch's checkout, in one write that leaves neither `pane` nor `ws` ([§9.2]); a guard that refuses, or a removal that fails, leaves the rest to a later `refresh`; a removed checkout is dropped from every harness's `trust_file` ([§3]), and a file it cannot edit is a `warnings` line; and a record already `DONE` or `DROPPED` that still holds `pane` or `ws` finishes the same way in one pass. A `DONE` or `DROPPED` record whose tab stays open because its agent is `working` or `blocked` is named in `kept_tabs`, with its reason and `since`, once that has lasted longer than `[refresh] kept_tab_after` (default 15 minutes; [§9.2]). For an `IN_PROGRESS` record with a `ws` whose run is sandboxed ([§3], [ADR 0025]), it reads the worker's report file in the checkout as hostile input and applies it: `WAITING` moves the record with the sanitised summary, `IN_REVIEW` sets `phase: awaiting`, and a report that fails a check, or was applied already (the record's `report` hash), is skipped with why, a record left `WAITING` with that reason by its idle worker, or `WAITING` on its worker's own `question:` or `stuck:` report, being read again ([§9.2]); the publisher then publishes a record awaiting publication ([§9.2]): `IN_REVIEW` with the bottom PR as its `pr` and summary, `WAITING` with `publish refused: <gate>: <reason>` when a gate refuses, `phase: review` with the reviewer's pane when a run's review stage waits on recommendations, `phase: working` and `stage: rework` with the new agent's pane and checkout when a run is reworked, `phase: working` and `stage: respond` with the new agent's pane when a review is answered, `phase: working` with a summary that says so when a run that conflicts with trunk is sent back to be rebased, a signing-agent hold keeping its phase (but `review` once the review has passed) with `publish held: …` written once as its summary and reported in `held`, or, on a failure that is no refusal (a fetch, a push, GitHub), still awaiting, skipped with why and retried by the next `refresh`, and named in `waits` when its rework, response or rebase waits for its environment to be prepared for the project ([§3]). A run whose agent for one of these it started in a named environment is in `started`. A record of kind `batch` with members ([ADR 0023]) moves to `DONE` once every member is `DONE` or `DROPPED` (including moves this same `refresh` plans), or to `DROPPED` when every member is `DROPPED`, and closes its tab and removes its checkout as for any `fresh` dispatch; a batch with any open member, or with none, stays open. It reads every record in the vault, in id order, so `applied` is in id order (with batch records checked after their members); it leaves records of kind `action`, `ritual`, `event` and `decision` alone. It reports what it closed, removed or dropped as applied, and a close or removal it skipped or that failed as skipped, with why; neither failure fails another step. Each record's panes are read from, and closed on, the rex of the machine that has them (`pane_machine`), and its checkouts removed on its `machine`. The configured machines are asked first, all at once, each for at most ten seconds in all, the listing of its agents included: one that does not answer by then is in `unanswered` (`[{machine, reason, items}]`), and the records with a pane or a checkout there are left as they are by this `refresh`, whatever else is known of them, with no other line; bosun raises an [event](bosun.md#events) while it lasts. A machine that a record names and the config lacks is no such silence, as only the developer ends it: the record follows its issue or PR, its pane and its checkout there stay, and a `warnings` line says to configure `[machine.<name>]` again. The projects of the GitHub identities in the input's `skip_identities` (names, `""` being the default one, and one the config lacks being refused; none by default) are left alone, those that no table names included, which is how bosun holds those of an identity with a low budget: no tracker is asked about their records, which stay as they are with no line in the result, their triage candidates are not listed, and a candidate of a Linear team that another project shares with one of them waits too. | — |
| `rituals` | Run every configured ritual's check ([§3], [ADR 0019]) and keep a record of kind `ritual` (id `ritual-<name>`, `run` the ▶ URL of an argv action, with Obsidian's surface on) for each, in one write. `{date?}` returns `{rituals: [{name, scope, due, why?}], models, tier_minimum, harnesses}`, the rituals in config order, `why` the reason when due, with `models` the models weakest first, each `{name, channels: [{harness, quota: {account, pool?}}]}`, and `tier_minimum` the `[tier_minimum]` table (tier, or `default`, to the weakest model that may run it), so a caller can tell which quotas a tier draws on ([ADR 0024]); `harnesses` each harness's `{kind, account}` by name ([ADR 0020]); the models and the minimum let a caller tell which tiers a `harness:<name>` scope covers; the checks run before the lock is taken. With no ritual configured it writes nothing. `refresh` runs the same code, and returns the states as `rituals`. | — |
| `preflight` | What each sandboxed harness's launch lacks on the process's `PATH` ([§9.2]): `{}` returns `{harnesses: [{harness, environment?, review_only?, failures?, warnings?}], machines?: [{machine, unanswered?, failures?, warnings?}], identities?: [{identity, failures}]}`, every configured harness by name, as its own `sandbox` has it run, then, when a `vm` environment is configured, each harness playpen can run that sets no `sandbox`, in the default playpen, which reviews the runs of a `vm`, with `review_only` true and no `environment`: it says what a reviewer on the harness would lack, and nothing of a dispatch on it; then the default playpen, as `+sandbox`, when some project's `isolation` alone puts its runs there, and each `playpen` or `vm` environment (§3), with every harness playpen can run, whatever its `sandbox`, named in `environment`; `failures` one line each naming the harness, what is missing and the `PATH`'s entry count or the path tried. For a sandboxed harness, its sandboxed program (`sandbox_command`, else `command`) must resolve (symlinks followed) to an executable file, and `nix`, `playpen.command` (or the environment's `command`) and the program of each of its account's minters must resolve; the worklog's state directory must be known (`HOME` or `XDG_STATE_HOME`). A program that starts with `#!` is one line of `warnings`, not a failure: what it runs must lie under the harness's `sandbox_toolchain` (another machine's own, there) or the launch is refused. One in the nix store, whose closure the launch is granted (§3), is no warning; when that closure is not known, that is a warning too, with the reason. With another machine configured, each path of the `sandbox_toolchain` must exist too when this machine's table declares the harness and `playpen`. For any launch script quartermaster generates to run on the launch machine (`agy-phantom` in a playpen, or the bare-host token wrapper `launch` on another machine; scripts written for a `container` or `vm` guest use the image's or guest's own `/bin/sh` and are excluded), its interpreter (`/bin/sh`) must resolve to an executable file on the machine where it runs, and in a playpen its nix store closure (when it leads into `/nix/store`) must be known unless the launch already grants its path (as by `sandbox_toolchain`), or preflight fails naming the script and the path. For a `vm` environment, the same for each harness: `tart` and `ssh` must resolve, its keys be set and its base be installed, a `tart` that does not list its machines within ten seconds being one failure; and the program of each minter of the harness's account must resolve. Whether a project's guests have the harness's program is not asked here but as an agent is started ([§3]). `machines` has each configured machine by name, and what it lacks of what its table declares ([ADR 0033]), one line each: a harness's program, `nix`, `playpen.command` for `playpen` and `tart` for `vm` must be found on its `PATH` (a program named by an absolute path must be a file there), as the shell that runs its commands has it. On another machine its rex server must answer first, within ten seconds, or `unanswered` is true and nothing else is looked at; its `workspace_root` must be a directory; and a harness must be one that can run there in each isolation the machine declares that it can start in (`playpen`, `host`, and `host` alone for a machine that declares neither), by its sandboxed program there in a playpen (§3), with each path of the toolchain that machine's table names for it, and nothing that its program, when it is a script, is seen to run but is not granted (§3), the minters of its account resolving here. A machine's `warnings` are those of its harnesses in a playpen there, as this machine's are, plus a version warning for each declared harness (not missing) whose kind has a version command (`claude`, `antigravity`, `omp`, each `--version`, parsed and compared as SemVer): if the version on that machine is older than this machine's, one warning names both versions (never a failure); equal or newer adds no line; a command that fails or prints nothing parseable is one warning and no failure (likewise when this machine has the program and its version cannot be read). A `container` environment whose base image is built already checks each harness present in that image the same way (a one-shot container with no network or volume); a `vm` environment whose base is installed compares any harness versions recorded in the base's metadata when it was built, without booting the stopped base. No remote-capable harness kind (`claude`, `antigravity`) offers an unauthenticated offline CLI to list its supported models (`claude` has no non-interactive model listing; `antigravity` queries the authenticated remote API), so preflight warns on version skew rather than failing on model names. `identities` has each GitHub identity (§3) that a project names and whose own `github_minter` does not resolve here: it is no harness's failure, as it refuses the sandboxed runs of its projects alone, before their checkout. What says only what a machine is, its system or architecture, and `host`, is not checked. It starts nothing but `nix path-info` (for a program in the nix store whose closure is not kept yet) and each harness's version command (in a one-shot container with no network for a `container` base image), mints nothing and calls no network but the other machines; it needs no journal. `worklog preflight [--config <file>]` is the same check for a terminal, which also asks the builder of a `vm` environment's missing base to build one line within a minute (the tool does not, as bosun runs it every tick): one line per failure, a machine's starting `machine <name>:` and an identity's `identity <name>:`, exit 1, else exit 0; each warning is a line starting `warning:`, a machine's then `machine <name>:`; a line of a named environment names it first, and one of a `review_only` entry starts `a review in the default playpen:`. | — |
| `record_read` | One record by `id` or by `ref` (one of them): `{id?, ref?}`, in whatever state: `{record: <record view> \| null}`, `null` when none exists. `day_read` lists the open records only, so this is how a caller sees a `DONE` or `DROPPED` one: bosun's claim check (an issue whose record is closed is not picked) and its events (the next free id of a cleared event) read it. Read-only; it reads no journal and needs none. | — |
| `dashboard` | Write `Work items.base`, `Dashboard.md`, `Projects.md` and the CSS snippet ([§4.6]): `{force?}`; the CLI form is `worklog dashboard [--force]`. Refused with Obsidian's surface off. Returns `{files: [{path, result}], warnings?, committed, skipped?}`, `warnings` one line per file that holds edits or lacks a part, each `result` `written` (new, overwritten by `force`, or brought up to date, [§4.6]), `unchanged` (already as generated) or `kept` (the developer's edit, kept). One commit for every file. | — |
| `projects_read` | The projects and `<owner>/*` tables the config declares, sorted by repo, with each one's effective `accounts`, `linear`, `jira` and `environment`, plus, for a project not listed, `default_accounts` (every non-reserved account, less those that cannot run in the default environment) and `default_environment` (the one `[projects] environment` names, of several as `environment` below, absent for none) and `default_environment_per_run`, and `account_kinds` (each configured account name to its harness kind): `{default_accounts, default_environment?, default_environment_per_run?, account_kinds?, projects: [{repo, linear?: {team, project?}, jira?: {project, trusted_authors?}, accounts, environment?, environment_per_run?, elsewhere?, identity?: {name, gh_config_dir}}], followup_label?, needs_label_prefix?}`, `accounts` without those playpen cannot run on when a machine of its pool would give its runs that isolation, `environment` the one its runs would be claimed in (a name, or `+sandbox` or `+none` by its `isolation`) when every machine of its pool that can take them gives the same, else the one it names, if of a kind it accepts, or, of several, the one a run on this machine would get, `environment_per_run` true when a machine is configured for its runs and they may be claimed in different environments, by the machine, the issue's labels and the tier, `elsewhere` true when its pool has another machine than this one, `identity` the GitHub identity its work is done under, absent for the default one, `linear` when `projects."o/r".linear` (or its `<owner>/*` table) names a team (§3). Read-only; it reads no note and needs none. `jira.trusted_authors` is the site's list (§3). bosun takes each project's Linear team or Jira project, its trusted authors, perimeter, environment and identity from it, and checks its `[account.<name>] usage_command` entries against `account_kinds` ([bosun](bosun.md)). | — |
| `projects_active` | Which projects `Projects.md` switches off, and the ones it lacks added ticked: `{known?}`, `known` the `owner/repo`s the caller knows of (bosun's expanded projects), added to the config's and every record's `repo`. Returns `{inactive, added, committed, skipped?}`, `inactive` the projects whose property is the boolean `false`, sorted. Never flips an existing value; writes nothing when none is missing. bosun reads the file only through this tool (CLI verb `active`) and `profile`. | — |
| `profile` | What the developer chose that bosun works on, the `profile` property of `Projects.md` ([§4.6]): `{set?}`. Returns `{profile, projects, choices, unknown?, committed, skipped?}`: `profile` the choice in force, `projects` its list, `choices` every one there is, `unknown` a name the config lacks, for which `profile` is `none`. With `set` it writes the choice, and the pulse's line about it, in one commit, and refuses one not in `choices`; without, it writes nothing. bosun reads the choice only through this tool; an agent sets it only when the developer asks. | — |
| `view` | Whose records the developer has the dashboard show, the `view` property of `Projects.md` ([§4.6]): `{set?}`. Returns `{view, projects, choices, unknown?, committed, skipped?}`, as `profile` does, with no `off` among `choices`. With `set` it writes the choice, and the pulse's line about it, in one commit, and refuses one not in `choices`; without, it writes nothing. It never changes `profile`, nor wakes bosun, which does not read it; an agent sets it only when the developer asks. | — |
| `prompt_send` | Send a record's prompt block to its session; the tool form of `worklog send` ([§9.1]): `{date?, item}`, `item` the record's id. It records the prompted pane in the record's `pane`, and the channel it ran on in `model` and `harness`, and leaves its state. Returns `{path, changed, committed, skipped?, item, to, pane, model?, harness?, warnings?}`, `to` the workspace label prompted, `warnings` as `task_dispatch`'s. | — |
| `task_dispatch` | Start work on a ref, or on a record by id, such as a batch, which has no ref ([§9.2]): `{date?, ref?, item?, mode?, instruction?, unattended?}`, `mode` `session` (the default) or `fresh`, `instruction` added to the prompt, `unattended` true when no person chose the dispatch ([§9.2]). Exactly one of `ref` and `item` is given. Returns `{path, changed, committed, skipped?, ref?, mode, item?, to, pane, workspace?, reused?, closed?, model?, harness?, harness_version?, warnings?}`: `item` the record dispatched, `workspace` the fresh checkout, `reused` when it existed, `closed` the tab of the previous worker closed first, `model` and `harness` the channel the agent runs on (§9.1), `warnings` a line naming the quota that is ahead of pace and why, when no channel that may run the work had headroom and it went ahead anyway. The record is claimed (`IN_PROGRESS`, with `pane`, `model`, `harness` and, fresh, `ws`) in one write before the prompt reaches the agent; a record that is already `IN_PROGRESS`, `DONE` or `DROPPED` is refused, naming its state, while a `WAITING` or `IN_REVIEW` one is dispatched again (escalation, unblock) ([§9.2]). A batch's members are claimed in the same write, and one that someone else claimed refuses the dispatch, named. A record of kind `triage` is dispatched in `session` mode only; one of kind `decision`, `action`, `ritual` or `event` is refused. | `task_dispatch` |
| `workspace_open` | Open the rex workspace of a project that has none ([§9.2] step 4); the CLI verb is `workspace`: `{repo}`, `owner/repo`. Resolves the workspace as a send does and creates one only when there is none, at the checkout, labelled as a send would label it, without focus; it starts nothing in it, writes no record and needs no journal. Returns `{workspace, opened}`: the label, and whether this call created it. | — |
| `claim` | Take a work item's lock for work started by hand ([§9.3]): `{date?, ref?, item?, repo?, summary?}`, exactly one of `ref` and `item`. In one write it creates the record when the ref has none (titled from the tracker; `repo` for a Linear ref; a Jira ref's is the project that tracks it) and moves it to `IN_PROGRESS` with `summary` (`claimed by hand` when absent) as a dispatch's claim does, a batch's members with it, and no `pane`, `ws`, `model` or `harness`. A record that is `IN_PROGRESS`, `DONE` or `DROPPED` is refused with a refused dispatch's text, and nothing is written; a `DONE` record of kind `triage` is not a claim on its issue, and `claim` makes it an `issue` record and takes it ([ADR 0027]). Returns `{path, changed, committed, skipped?, item, created, members?}`. One commit, `claim: claim <id>`. | — |
| `ticket` | Read or change a Jira ticket ([ADR 0034]), for the agent that works on it: only the worklog has the site's token. The CLI verb is `ticket`. `{action, ref}` with `action` one of `read` (returns `url`, `title`, `description`, `status`, `labels` and `comments`, each with `trusted`, whether its words are the site's own account's or a trusted author's, and the agent brief with `brief`), `comment` (`text`), `label` and `unlabel` (`label`), and `close` (`reason`: `completed`, the default, `not_planned` or `duplicate`). The ticket must have a record, of the project that tracks its Jira project, that is `IN_PROGRESS` or, while open, has a `pane`: no other ticket is read through it. A `read` for a record that is not a triage is refused unless GitHub says that the repository is private. It writes nothing to the vault |
| `private_task` | Write to a project's private tracker ([ADR 0017]); the CLI verb is `private_task`. `{action: "create", project, title, description?, type?, priority? (0 to 4), labels?}` runs `bw create --silent` in the project's main checkout, which prints the new task's id alone, then `bw sync`, and returns the task's `beadwork:owner/repo/<task>` link in `ref`. The task always carries `needs-triage`, whatever `labels` says, as beadwork records no author. `{action: "comment", ref, text}` runs `bw comment` on an existing task, then syncs; an unknown id is an error naming it. A project with no `private = { remote = … }` (§3) is refused, naming that setting, and one whose guards fail never loads (§3). A title or comment starting with `-` is refused, as `bw` would read it as a flag. A failed `bw sync` is a line in `warnings`, never an error: the write has landed locally. It reads, lists and closes nothing, and writes no note, so it commits nothing and takes no `date`. | — |

`worklog jump [--machine <name>] <item-id | pane-id>` focuses the pane with rex's `session.focus_block`; given an item id, it
reads the pane from the record's `pane` (`--date` is accepted and ignored), and refuses a record
that records none, naming it. A record's pane is focused on its `pane_machine`; `--machine` says which one a pane id is on,
this one when absent. Focus on another machine moves in that machine's session, which no Rex client need be named for, and
does not bring that session into a Rex window that shows another, so `jump` also prints the session and the machine. One
that cannot be asked fails nothing: `jump` says where the pane is, and exits 0. A pane that is gone is an error on any machine.
`worklog jump --back` calls `focus_history.reverse`, on this machine alone. `jump` is a CLI command only,
not a tool: an agent has no business moving the user's terminal focus.

`worklog ritual <name>` is what a ritual item's ▶ runs ([ADR 0019]): it opens one rex tab in rex's current
session, the one it selects when given none (`rex window new <label> --keep-open -- <argv>`, no `-s`), labelled
`ritual <name>`, whose program is `worklog ritual [--config <file>] [--vault <repo>] --run [--date <date>] <name>`
(carrying `--config` and `--vault` as absolute paths when given to the command that opened it). That program, in the tab, runs the
ritual's action argv with the tab's terminal as its own (stdin, stdout and stderr, so a login can ask its
questions), then the check, as `worklog note rituals` would for this one ritual, which moves the item to `DONE`
when it passes, and prints the outcome. An action that fails still gets its check. The verb that opens the tab
returns at once and waits on nothing: the tab's own process learns the action exited, so no process outlives the
click. The tab stays open after the program ends, to read its output. A sentence action, or a name no
`[[rituals]]` entry has, opens nothing and is an error. `ritual` is a CLI command only, not a tool: an agent
never runs an action, and quartermaster runs one only for a click.

`worklog reports` prints `{"reports": {<record id>: <hash>}}`: the sandboxed runs' report files `refresh` would
apply and has not ([§9.2]), for [bosun](bosun.md#pace)'s probe. It reads the records and the checkouts, calls no
network and writes nothing. It is a CLI command only, not a tool.

`worklog renew` renews the tokens of the live runs in a playpen on another machine that have less than half their
life, or 15 minutes, left ([§9.2]), and prints `{"renewed": [<record id>], "failed": [{"item", "machine", "reason"}]}`. A run in `failed` keeps
the tokens it has, fails no command and is tried again by the next call; the other runs of a machine that is not reachable are not tried. [bosun](bosun.md#tokens-on-other-machines) calls it
at each tick, and again while one runs. A run on a bare host has no token to renew, and is passed over even when the config no longer
has its machine. It reads the records, writes none, and is a CLI command only, not a tool.

`worklog quota record --account <name>` keeps the usage of an account ([ADR 0020]): it reads on stdin the JSON
Claude Code passes a status line ([statusline](https://code.claude.com/docs/en/statusline)): `rate_limits.five_hour`
and `rate_limits.seven_day`, each with `used_percentage` (0 to 100, possibly a float) and `resets_at` (epoch seconds),
either of which may be missing. It keeps the latest reading, with the time it was taken, as
`quota-<account>.json` in the worklog's cache directory (`$XDG_CACHE_HOME`, else `~/.cache`, then
`quartermaster/worklog`), replaced atomically, and bosun reads it to [pace](bosun.md#quota) the account. It prints
nothing and exits 0 on any input, garbage or none included, so a status line can pipe into it unconditionally;
input with no usage leaves the kept reading as it is. A command line that is not `record --account <name>` is a
usage error, exit 2. It reads no config and writes no note. `quota` is a CLI command only, not a tool.

Times come from the clock (UTC). A tool that records an event the user timed takes an
explicit `at`; nothing estimates a time.

## 7. Concurrency and persistence

A mutation runs this sequence ([ADR 0006]):

1. Open `<vault>/.quartermaster/worklog/locks/vault.lock` and take `flock(LOCK_EX)`, with a
   timeout (default 10 s). One lock covers the whole vault, so a mutation of a record and one
   of the day's note never interleave ([ADR 0021]). The lock is an OS-held descriptor, so a
   dead process frees it. The suite's `.quartermaster/` directory is listed in the vault's
   `.gitignore`; Obsidian hides dot directories.
2. Read each file the mutation names (a note, records) and hash it. A mutation may write
   several files, the records it changes and the day's journal ([§4.5]).
3. Parse, apply the transition, render.
4. Write `<file>.tmp.<random>` beside each changed file, in the same directory, `fsync` it.
5. Re-hash every file read. If one changed since step 2 (Obsidian does not take the lock),
   or one that was missing appeared, discard the temp files and go back to step 2, at most 3
   times, then fail.
6. `rename` each temp file over its file.
7. `jj -R <repo> commit -m "worklog(<date>): <tool>: <headline>"` with a `root:"<dir>/<path>"`
   fileset for each changed file, one change for all. If the repo is not jj, skip and say so
   in the result. If the commit fails, rename the content read in step 2 back over every
   file (remove one that did not exist), so the files on disk match the last commit, and
   return the commit's error; if a restore fails too, return both errors. A commit whose
   signature lost the signing agent is first tried once more, a second later ([§9.2]).
8. Release the lock.

Step 5 narrows but cannot close the race with Obsidian, which writes without a lock; the
window is the time between 5 and 6. Section-scoped splicing ([§4]) keeps a lost race
cheap to merge by hand, and the jj history keeps every version.

A sandboxed run's intake and publish ([§9.2]) are serialised by a second lock,
`<vault>/.quartermaster/worklog/locks/run.lock` (`flock(LOCK_EX)`, waiting until it is free or
the context ends), which the run module takes itself. The module has one entry, which `refresh`,
`worklog publish` and `worklog reports` call per record ([ADR 0028]): it takes the lock for a
record with a run to look at, reads that record again under it, does what the run needs, writes
the record in a mutation of its own, and releases the lock. A `refresh` first has it file the
follow-ups the records still owe, each under the lock and written likewise. So two refreshes
(bosun's and one by hand, say) or a refresh and a publish never file a follow-up or publish the
same report at once: the second reads what the first wrote. That write is made only while the
record still is the one the run was judged on (its state, ref, marker, report hash, phase and
rework, and, when `WAITING`, its summary); otherwise nothing is written, and the run is skipped
with why until the next refresh. The check is one, for every write a run makes; only the outcome
of a follow-up's retry goes in without it, as an issue filed is filed. That reason, or the error when
the vault itself cannot be written, names what the run had done: the branches pushed, the PR, the
issues filed, and the pane (a rework's checkout too) of an agent it started.
`worklog publish` prints what a run warns of on stderr, a follow-up not filed for one.

Removing a finished run's checkout, any `ws` a `refresh` drops, takes `run.lock` too, for that
removal alone, and so does sweeping a project of stale fetch-back bookmarks when it has one: both
change the project a publish may be working in. The removal reads the record again under the lock,
and leaves a checkout whose record changed, by the check above, or no longer names it: a run may be
at work there again. Closing the tab of a reviewer or responder whose file was read ([§9.2]) takes it
as well, with the write that drops the `pane`, reading the records again under it: a run settled
meanwhile would otherwise find its marker changed.

A `fresh` dispatch into an environment with a `max` ([§3]) holds a lock of that environment's own,
`environment-<name>.lock` beside `run.lock`, from the count of the runs in it until its record is
claimed, or it fails, so the count stands. Only such dispatches take it, as only they are refused at the
cap: it holds back no `refresh` or `publish`, nor they it. As the wait may have been long, the dispatch
reads its record again first, and refuses one that is claimed, or whose `pane` or `ws` changed. It comes
before `vault.lock`, and is never held with `run.lock`: a run the publisher sends back to be rebased
([§9.2]) is dispatched under `run.lock`, and is not refused at the cap, as a later stage's agent is not. Any other dispatch takes neither.

A `fresh` dispatch to configured machines holds locks of theirs instead, `machine-<name>.lock`. It asks which
machines answer with none held. Then it takes the lock of each that could take the run and has a `max`, or a `max_by` for the
isolation the run would get there (for any, when the choice does not know it), in
the order of their names, with the same second look at its record, counts the runs there, and chooses. It
keeps the chosen machine's lock alone, from before its channel and its preflight until its record is claimed,
or it fails. So a machine that filled up meanwhile is passed over for another that is free. A dispatch waits
while another starts a run on a capped machine it could go to as well; pools with none in common never wait
for each other. A run the publisher sends back to be rebased takes none of them, and goes on where it is.

A `refresh` settles the runs while it gathers its evidence, before the mutation that writes the
rest, so it may make several commits; it reports them all together. One that fails part way
names in its error the records already written; a record that cannot be written is skipped with
why, and stops nothing. The follow-ups owed are filed before any record is checked, so a publish
of the same refresh lists them, and a batch is checked after its members, whose moves it counts.
A refresh that meets no run, and has no checkout to remove, bookmark to sweep or such tab to close, takes no lock, so
two of them run at once; `worklog reports` takes none. The move of an unsandboxed run whose
worker stopped takes none either: it files and publishes nothing. The lock is separate from
`vault.lock`, so other tools still mutate the vault while it is held; the lock order is always
`run.lock` then `vault.lock`. A run's decision ([§9.4]) is asked under `run.lock`, as a fetch or
a dispatch is, so another `refresh` or `publish` may wait for it, at most `[decisions] timeout`
each; it is never asked inside a mutation, under `vault.lock`.

### 7.1 GitHub's ETag cache

A single GitHub issue or PR is read with one REST call, `gh api repos/<repo>/issues/<n>`
(an issue that is closed costs one GraphQL call more, for what closed it); `refresh` reads the
records' issues [by what changed](#72-reading-what-changed) instead. The REST call goes
through an ETag cache (`internal/ghcache`): the (ETag, body) of every plain `gh api <endpoint>`
GET is kept in `gh-etag.json` in the worklog's cache directory, `$XDG_CACHE_HOME/quartermaster/worklog/`
(`~/.cache/...` when unset), resolved once in `main` and passed down. A repeat read sends
`If-None-Match`; GitHub answers 304, which does not count against the rate limit, and the kept
body is the answer. Entries not stored or served for 7 days are dropped, and a file that is
missing or corrupt is an empty cache, never an error. The entries of each [identity](#3-configuration) are its
own, keyed by its `gh_config_dir`, so what one may read is never served to another. Calls that are not a plain GET (a
mutation, GraphQL, `gh issue list`) are never cached.

### 7.2 Reading what changed

`refresh` does not read the issue of every open record each time. It keeps, in `gh-watch.json`
beside the ETag cache, each GitHub issue and PR as it last read it (state, state reason, what
closed it, labels, title), and per owner a watermark. For each owner the open records with a
GitHub ref name:

- It runs one search, `user:<owner> (is:issue OR is:pull-request) updated:>=<watermark minus
  5 min>`. It reads the refs of open records that the answer lists, and those it keeps nothing
  of (a record created or reopened since), with one GraphQL query per repository, split at 50
  issues. A query naming a number GitHub does not know fails whole, so that repository's refs
  are then read one by one.
- The search is made as the owner's identity (§3), so the refs of a repo that has another are read every time, and an owner whose
  identity is another than at the last refresh is read in full.
- The refs of projects that the refresh leaves alone (`skip_identities`) are not read. An owner whose search would cover no
  other ref is not searched, and keeps its watermark and what was read of them, so the first refresh after the hold asks
  what changed since.
- Every other record is judged from what was kept, so the moves and summaries are those a read of
  each would give.
- **Every hour** (`fullEvery` in `worklog/internal/refresh/watch.go`), or when the owner's
  watermark is missing, unreadable or in the future, there is no search: every open record of the
  owner is read, batched the same way.
- A search that fails, or lists 1000 or more, reads every open record of the owner the same way,
  leaves the watermark, and is a `warnings` line.
- A ref whose read failed is not kept, so the next `refresh` reads it again.

The file is written only after the refresh's mutation is committed, so an update seen by a
`refresh` that failed is read again.

## 8. MCP prompts

| Prompt | Content |
|---|---|
| `workflow_rules` | The worklog skill: `SKILL.md`, then `template.md`. |
| `phase` (arg `name`) | The one phase's section of the skill, for a harness that wants less context. |

The text is embedded in the binary from `skills/worklog/` at build time, so the prompt and
the installed skill cannot drift ([ADR 0005]).

## 9. Sending and dispatch

### 9.1 `worklog send` (▶ buttons)

`worklog send [--config <file>] [--vault <repo>] <vault> <date> <record-id>` accepts `--config` and
`--vault` before the first positional argument, with the same meaning as `worklog note` ([§3]); flag
parsing stops at the first positional argument. The Obsidian Shell commands plugin runs
`worklog send <vault> <date> <record-id>` on the default config when a button is clicked: its first
argument is the vault path, so any value an `obsidian://` URI sets comes after it and cannot be read
as a flag. Any web page can open an `obsidian://` URI, so the command validates the date, id and
vault: the date parses as ISO, the id is a record id (§4.5), the record exists in the vault, and the
vault is the configured one (`vault.repo` and `vault.dir`, §3), where the send is recorded. The date
names the journal and the commit only: a record is found by its id. A record of kind `ritual` whose
id is `ritual-<name>` is a ritual item's ▶, which `send` hands to `worklog ritual <name>` ([§6])
after the same date, id and vault checks, so a vault needs no second Shell command; an issue of a
repo named `ritual-*` has another `kind`, and a record of kind `ritual` without the `ritual-` prefix
has no ritual name, so neither opens a ritual tab and both go through dispatch by state below. When
`--config` or `--vault` was given, the same flags (as absolute paths) are handed to any `worklog`
tab `send` opens: review and ritual. When an unsandboxed session or `fresh`
dispatch is prompted with `--config` or `--vault` targeting a vault other than the default config's
(including when no default config names a vault), the closing line (`send.Closing`) also tells the
agent to run every worklog operation for that item, reads included, through `<exe> note` carrying
those flags (the running `worklog` executable, falling back to `worklog` when unknown, shell-quoted
when needed) rather than through the worklog MCP tools, whose server runs on its own config. With
no flags, or when the target vault matches the default config's (as plain `worklog dash` passes
`--vault` for the repo it loaded), the closing line is unchanged.

**The profile.** `profile_<choice>` in place of an id (none holds a `_`, §4.5) is a link of the pulse: it
makes the choice, as the `profile` tool does ([§6]), after the checks of the date and the vault. A
choice that is no `[profile.<name>]`, `none` or `off` is refused. `view_<choice>` is the same for the view
filter and the `view` tool, with no `off`.

**A choice.** An id followed by `--<choice>` (no id holds `--`, §4.5) makes a choice of a run the publisher
stopped ([§9.2]), after the same checks; the dashboard appends it to the record's `run` URL. There is one,
and it is refused when the record is not such a run:

- `<id>--send-back` dispatches the run again ([§9.2], *Sending back*).

**Dispatch by state** ([ADR 0022]). Every open record can be sent, from its `run` in Obsidian (§4.5) or from `worklog dash`, and `send` decides what
it does from the record as it is at click time. First, a record that waits in its pane
(`blocked`, with a `pane`, unless `phase: refused`) is jumped to, as `worklog jump
<id>` does, and nothing is sent; with the pane gone, the click goes on as below. This is the ▶'s
alone, not `prompt_send`'s. Then, in one switch:

- an `IN_REVIEW` record, and a run to review before it is published, open the **review** (below);
- a record with a prompt block sends it, by the steps below;
- any other opens a **discussion**: the same steps send a prompt built from the record (its title,
  state, kind, summary, ref link and body) to an agent of the `design` tier's channel (step 2) in the
  record's project workspace, asking it to bring up the context, propose the next action and
  update the record through the worklog tools.

▶ buttons, `prompt_send` and `task_dispatch` `session` (§9.2) share one send path ([ADR 0011]):

1. Read the prompt from the item's prompt block (through callout `>` markers) and
   resolve `to`. An `owner/repo` names the project, whose checkout is §3's and whose
   workspace is §9.2's, created when it has none. Anything else is a bare label: it resolves
   to exactly one workspace with that label, and never creates one, for workspaces outside
   any project. The project whose session that is gives the checkout (§3): the
   project whose `workspace` override is the label, else the project of the item's ref or
   of its section whose repo is named as the label and has no override. No such project is
   an error asking for the override. The worklog skill writes the `owner/repo` form. A Jira
   ticket's record, or a batch with one among its members, is refused when the project is not
   the ticket's own ([ADR 0034]).
2. Resolve the channel ([ADR 0024]) from the item's tier inside the project's **perimeter**
   (its `accounts`, else its `<owner>/*` table's, else every non-reserved account; §3): the tier's
   minimum model through `[tier_minimum]`, or its `default` when the item has none. Only channels
   whose account is inside the perimeter are candidates, even when no channel is available, and the
   perimeter binds sends the developer starts as well as bosun's. Models are taken weakest
   first from the minimum up (skipping models with no channel inside the perimeter), and a model's
   channel is **available** when its quota's slack is 0 or more, where slack is
   `max(elapsed / length + pace_margin, grace) - used` over the quota's worst window (a window with no reset
   time limits nothing; `internal/quota`'s `Slack`). The first model with an available channel
   wins, and among its channels the largest slack: a channel whose quota cannot be read is
   available but ranks after every channel with a reading, and a tie goes to the channel listed
   first (`quota.Resolve`; `channel.Resolver`). A record that ran before reuses its recorded
   `model` and `harness` while that channel is inside the perimeter, available and the model is
   still ranked at the tier's minimum or above, so an unblock goes back to the model that began
   the work; otherwise the tier resolves again. With no channel available inside the perimeter,
   the send still goes, to the best allowed channel of the weakest qualifying model that has one,
   and says which quota is ahead of pace and why in a `warnings` line (bosun, not a send the
   developer starts, holds instead, [`bosun.md`](bosun.md)).
3. Pick the agent. An agent is a pane whose foreground program is not its shell: its kind
   is that program's name (or, when the foreground is a sandbox supervisor such as `playpen`, the
   kind from its status record's `app`, as `claude-code` to `claude`, with no agent when no such
   record exists; [ADR 0025]), its name the pane's label (which says its harness, below), and its status what the program last
   reported to rex (`program_status`), none when it reported nothing. Rex lists them
   workspace by workspace (`session.list`), pane by pane (`session.list_blocks`). The agent
   is the first in that order that is in the workspace, of the channel's harness and model (below), `idle` or
   `done`, and whose cwd is the checkout or under it, compared by whole path components
   (§9.2). A `working` agent would queue the prompt behind its turn, and a `blocked` one
   shows an approval prompt that typed text could answer, so neither is sent to, nor is one
   in any other status, or none. A `fresh` dispatch's agent works in its own checkout, so it
   is never picked. **An agent is of a harness and model by its name** ([ADR 0020], [ADR 0024]): send names a
   spawn `<repo>-<harness>-<model>[-<k>]` (step 4), so the name carries both and survives a
   refresh, a new bosun tick or a restart, with no record kept elsewhere (`send.ChannelOf`,
   `send.Matches`). An agent is reused only for its own harness and model, since its model was
   set when it started. An agent whose name carries a harness of its own kind and a model that
   harness serves is that channel's, and never another's. An agent with no such name, started
   by hand, counts for its kind's harness when the kind has exactly one, and for none when it
   has several; its model is unknown, so only a channel with no `args` uses it. An
   **unattended** send, a `task_dispatch` `session` nobody chose (§9.2), takes only an agent
   named for the channel as above, never one with no such name: an agent the developer started
   or renamed may hold a half-typed prompt, which rex's status does not show. So does every send in a
   project tracked in Jira ([ADR 0034]), as nothing tells which account an agent started by hand is
   logged in to. A fresh dispatch's agent is
   named for its issue (§9.2), and is found by that name and its checkout, never by harness.

   **A triage has an agent of its own** ([ADR 0027]). An unattended send of a record of kind
   `triage`, as bosun's, takes no idle agent: it spawns one, named
   `<repo>-triage-<harness>-<model>[-<k>]`, or, while the record is `WAITING`, goes to the one in
   the record's `pane` when it is idle or done, whatever the quotas' headroom now. Such an agent
   takes no prompt about any other record, so no other send picks it. A send the developer makes
   picks its agent as above, and may also pick the record's own triage agent.
4. With no available agent, none at all or only busy ones of the harness, spawn one of the
   harness in a new tab (`rex window new --focus=false`) of the workspace, its cwd at the
   checkout, labelled with the agent's name. Then it starts the agent in the pane: it labels
   the pane with the agent's name (`session.set_block_label`), pastes `<command> <args>` (`<kind>` when the harness sets no `command`; `<args>` the harness's `args` followed by the channel's) into
   the pane's shell as one line, each word single-quoted unless plainly safe, and presses
   Enter, as step 5 sends a prompt. It waits up to 30 s for the program to be the pane's
   foreground process and for an `idle` or `done` report to stay unchanged for 1 s (the settle
   period). A program that never becomes foreground, reports nothing or only `blocked` (as one
   waiting on a question does), or stays `working` or never stays quiet within 30 s is a failed
   spawn, and nothing more is typed: a program showing a screen first, as claude's question
   whether to trust a new folder, would take a prompt's Enter as its answer, and one still
   starting would drop the prompt. Only the harness the
   prompt needs starts. The name is the first of `<repo>-<harness>-<model>`,
   `<repo>-<harness>-<model>-2`, `<repo>-<harness>-<model>-3`, … that no live agent has, in any workspace, sanitised and fitted to
   32 characters as a `fresh` agent's is (§9.2 step 4). The name is free when it is picked:
   two sends spawning at once can pick the same one. That only repeats a label, since
   nothing finds an agent by its name, only by its pane
   ([#174](https://github.com/firefly-engineering/quartermaster/issues/174)). The tool never closes a session spawn, nor a workspace it created: it is the
   session from then on, and keeps its warm context. A triage's own agent is the exception:
   `refresh` closes its tab once the triage is over (§6), and a send closes it at once when the
   agent does not take its prompt or the claim cannot be written. A spawn that fails is an error. A start that
   is given up on closes the pane it was typed into, which the send opened, and its tab, unless
   the tab holds another pane too, which stays and is named; so a `fresh` dispatch's and a
   reviewer's (§9.2). A workspace the tool created is not closed by it (§9.2 step 4). A pane that was there before is never closed.
5. Paste the text into the agent's pane (`block.event`) and press Enter (`rex send-key`),
   with no shell in between, the text ending with the closing line the skill relies on
   (`send.Closing`): update work item `<id>`, or `owner/repo#N` for a prompt no block
   holds, in the record at its path; when `--config` or `--vault` targets a vault other than the
   default config's, it also tells the agent to run every worklog operation for that item, reads
   included, through `<exe> note` carrying those flags instead of the worklog MCP tools. A send fails, and records nothing,
   when the agent does not take its prompt: no `working`, `blocked` or `done` report recorded
   after the one read before the paste within 15 s ([ADR 0012]); a new `idle`, or an unchanged
   report from before the paste, does not count. Once the prompt is taken, when the send is for a
   record, the agent bears a spawn name (`send.ChannelOf` named: its pane keeps
   `<repo>-<harness>-<model>[-<k>]`) and its tab holds only that pane, send renames the tab
   (`session.set_window_label`) to the record: `<id> <title>`, led by its route (without `/`)
   when the route is not an implementation (`/implement`, `/mass-implement`), cut to 64
   characters (`send.TabLabel`). On an unattended dispatch (`unattended: true`), when the prefix
   configured for the send's role (`triage` for a `triage` record, `implement` otherwise) is
   non-empty (`"🏷️"` and `"🤖"` by default), both a newly spawned tab and a tab renamed for the
   record lead with `<prefix> `, cut to 64 characters (`send.UnattendedTabLabel`), while the pane's
   label stays `<repo>-<harness>-<model>[-<k>]`. A tab the developer arranged, or one with several panes, is
   left alone; a second record sent to the same agent relabels its tab; a rename that fails is
   a `warnings` line and never fails the send; nothing reads the tab's label back.
6. Record the pane on the record, through the engine ([§7]): its `pane` becomes the agent's,
   replacing any it had, and its `model` and `harness` the channel's (step 2), in the same write. A
   record with `ws` is a `fresh` dispatch's (§9.2) and stays as it is:
   its worker remains the record's agent, with its model and harness, and `refresh` closes its tab and removes its checkout
   by `pane` and `ws`, so replacing them would orphan both and defeat a re-dispatch's guards ([#146](https://github.com/firefly-engineering/quartermaster/issues/146)).
   The result reports the record unchanged. The record's state is left alone, except by a
   `task_dispatch` `session`, which claims it: one write sets `IN_PROGRESS` and `pane` before step 5
   pastes, and puts the record back if the paste fails; a record with `ws` is refused (dispatch it
   fresh). A failure here
   reports the pane prompted.

`refresh` reads a record's reply from the pane it records, from its own closing
line up to the next closing line in the pane ([§11]).

**The review** ([ADR 0022]). `send` on an `IN_REVIEW` record opens a rex tab running
`worklog review [--config <file>] [--vault <repo>] <id>` (carrying any `--config` and `--vault`
given to the command that opened it): in the worker's workspace when its `pane` is alive, else in
the project's,
and returns at once, as `worklog ritual` does ([§6]). In the tab, `worklog review` runs
`tuicr pr <url>` on the record's `pr`, with the tab's terminal as its own; tuicr's command comes from
config, and a missing one is an error. Once tuicr exits, it reads the review's comments:

- **Comments** go back to the worker, with the PR's link: into its pane when an unsandboxed agent
  is alive, else by a `fresh` re-dispatch on the record's `ws` checkout (§9.2) with them as the
  instruction. A sandboxed `fresh` worker ([§3]) always gets
  them through a `fresh` re-dispatch, even when its pane is still alive and idle, so the dispatch
  clears the previous run's report and uses the sandboxed closing line; a `working` or `blocked`
  worker is still refused, leaving the comments in tuicr's session.
  The record returns to `IN_PROGRESS`, its summary saying how many comments were sent.
- **No comments** asks `merge <pr>? [y/N]` in the tab. Only `y` merges: the PR, or with
  `merge-async` the top PR of the native stack it is in. Anything else leaves the record as it
  is. `refresh` moves a merged record to `DONE`.

**The review of a run** that is not published yet, one stopped at a gate `--force` passes ([§9.2]), is the same
program, `worklog review <id>`, from both dashboards and by hand. Nothing is asked before the change is in view:

- It prints what stopped the run, its files and line counts among it, the `blocking` recommendations that are
  open, and a line when no review of the changes is on record and what stopped it does not say so, with every control and formatting character as
  `U+FFFD`. Then it runs `tuicr --revisions <base>..<head>`, on the run's whole change, from its fork point with
  trunk to its top, as the `refusal` names them ([§4.5]).
- tuicr's working directory is a repository made for the review (`run.Deps.ReviewCopy`), under the publisher's
  directory in `.review`. The run's commits are fetched into it from its environment (`Collect`), a `vm` guest or
  another machine included, as the project's checkout may hold none of them. It has no working tree, so no file or
  attribute of the run's applies to what is shown. It is removed when the review ends; its path is the same for the
  same change, and tuicr keeps comments by path, so those that did not get through are there at the next
  review. A second review of the run at once is refused. A copy that a killed review left is
  removed by a later one, a week on.
- **Comments** send the run back ([§9.2], *Sending back*) with them, and nothing is asked. tuicr's sessions of the
  change are then cleared, or the same change stopped again would go back unasked. One that is not sent keeps them.
- **No comments** asks once, `publish <id> as it is, past the gates it was stopped for (<gates>)? [y/N]`. Only `y`
  publishes, as `worklog publish --force` does, and for the commits that were read and the gates that were named alone:
  when another gate refuses by then, as after the project's `publish` config was tightened, they all judge the run again.
- Anything else, and a run whose report, gate or refusal changed while it was read, leaves the record as it is.

**The second and later stops.** A run sent back with comments is judged by the gates again, and stops again
while its change still needs the developer: a review with comments is no approval.
The record keeps the comments with the commits they were about (`dev_review`, [§4.5]), and the worker is told to
answer each one in its report, also one it changes nothing for: `"answers": [{"comment": <n>, "answer":
"<plain text>"}]`, by the comment's number in its instruction, at most 1000 characters each, cut to plain text as a
summary is. They are apart from `responses`, which answer a reviewer's recommendations. A comment with no
answer stays on the record and is shown as `[not answered]`; neither that nor an answer to no comment refuses
the report. The summary and the question of the next stop say that the run was reviewed ([§4.6]), and its review:

- prints the comments with their answers, after what stopped the run;
- opens tuicr on what changed since the last review alone, when something did: a commit made in the review's own
  repository, with the run's tree now on the one that was read, as the worker may have rewritten its commits. When
  the run was rebased since, what was read is first brought onto its new base, so trunk's changes are not shown as
  the run's. When that conflicts, or the commits read before are gone, it says so and opens the whole change;
- opens nothing when nothing changed, or when the commits were only rewritten with the same content, and says so;
- when tuicr still keeps comments of a review that did not get through, prints them, and opens the whole change
  after the difference, if any: tuicr shows a comment only on the range it was left on, and one can only be deleted there;
- asks the same one question, `[y/N, or w to read the whole change first]`: `w` opens the whole change, whose
  comments count as any, then asks again. New comments send the run back as before, and the comments of the last review that have no answer go
  with them, listed after them and kept with them on the record, so none is dropped unanswered. An answered one is not repeated.

Every later worker dispatch of a published run while it is not published yet — a replacement `fresh`
dispatch, a plain *send back*, or the publisher's conflict send-back ([§9.2]) — that goes on in the
run's existing checkout is told the comments of `dev_review` that still have no answer, each keeping its
number on the record, with the form of the answers; answered comments and earlier workers' answers are
left out, and the record's `dev_review` is unchanged. A dispatch into a new checkout without the
reviewed commits, or one with no review or every comment answered, is not told them, nor is a later
stage (reviewer, responder or rework). `.quartermaster/refusal.txt` of a *send back* still leaves out
what the summary says of the earlier review.

Its tab closes when the program ends (`--hold`): after a failure, or a warning of the publish or the dispatch, once
enter is pressed.

Behaviour is a strict port of `worklog-send`; its self-check becomes the Go test suite.

### 9.2 `task_dispatch`

Input: `{ref: "owner/repo#N" | "<workspace>/<TEAM>-<N>" | "beadwork:owner/repo/<task>" | item: "<record-id>", mode: "session" | "fresh", instruction?, unattended?}`,
with exactly one of `ref` and `item`. The record is found by its ref, or by its id. A Linear ref's
project is the record's `repo`, so a Linear ref with no record, or a record with no `repo`, is
refused, asking for one ([ADR 0013]). A Jira ref's is the project that names its Jira project, which its record's `repo` must be ([ADR 0034]). A beadwork ref, a project's private task ([ADR 0017]), names
its project, and its record, which a `fresh` dispatch needs, must hold that repo. A record with a
ref is dispatched as its ref. A **batch**, a record with no ref, is dispatched in its `repo`'s
project, with its own prompt:
one with no prompt is refused, and so is an id starting with `issue-`, which would name a
ref's checkout, or with `-`, which jj and git would read as a flag.

The **project's workspace** is resolved at use, from rex's live state, the first of:

1. the workspace labelled `projects."<owner>/<repo>".workspace`, when set;
2. the workspace with a pane whose cwd, its foreground process's, is the project's checkout
   (§3) or a directory under it, compared by whole path components once cleaned, so `/a/bc`
   is not under `/a/b`. Rex reports the cwd as the kernel has it, so a checkout configured
   through a symlink is also compared with its symlinks resolved. Panes of two workspaces
   there is an error naming both and asking for an override;
3. the workspace labelled with the repo's name (`session.list`);
4. none of these: create one, labelled with the `workspace` override when set, else the
   repo's name, so step 1 or 3 finds it next time. Sends (including bosun's triages), `fresh`
   runs (on this machine or another) and review tabs (`worklog review`) open a tab of their own,
   so they create the workspace with no initial tab (`session.create`), making their tab its
   first and only tab with no bare shell beside it; an explicit `workspace_open` call alone runs
   `rex new <label> -c <checkout>` (showing the workspace in no app), so the project's shell
   starts there. A workspace that existed before is never touched: none of its tabs is closed. A set override labelling no
   workspace creates one with that label. A missing checkout is an error, and nothing is
   cloned. Panes of two workspaces in the checkout stay step 2's error: a third workspace would
   not settle it. Nothing locks against two concurrent resolves each creating one; the next
   resolve reports both as duplicate workspaces. The tool never closes a workspace it created;
   whenever a workspace's last tab closes — by `session.close_window`, by closing its pane
   (`block.close`), or when a tab's program exits (as a review tab opened without `--keep-open`)
   — rex keeps the workspace empty with no tabs and no bare shell, and a later send or run reuses
   it by its label.

A prompt block's `to=owner/repo` resolves here; a bare label is only looked up
(§9.1).

- **`session`** (default): build the prompt from the work item (or `/implement <url>`
  when a ref has none) and send it through §9.1's send path: to the block's `to=` for an
  item with a prompt, else to the project's workspace and checkout. The item's tier
  picks the channel (§9.1 step 2), and the item records the pane, model and harness; a ref with
  no work item goes to the `default` minimum and records nothing. With `unattended`, which
  every dispatch of bosun's sets, a prompt that starts `/<skill>` is not sent as a command: it
  opens with a sentence naming the skill and saying to invoke it if the agent can, else to read
  its `SKILL.md` from its skills directories and follow it, the rest unchanged (kind
  `antigravity` is sent as written). An unattended send also goes only to an agent a send or dispatch started and
  nobody renamed, and starts one when none is idle (§9.1 step 3); one about a triage record goes
  only to an agent of that triage's own (§9.1 step 3). A ▶, `worklog send` and
  `prompt_send` are the developer's own choice and take any matching agent but another triage's.
- **`fresh`**: an isolated checkout and a new agent. Trunk is what the project's main checkout last
  fetched, by you or by a publish of the project, unless `[dispatch] fetch_trunk` is on ([§3], [ADR 0035]): the dispatch
  then fetches `origin`'s default branch there first, before it takes a machine's lock or asks whether the environment is ready, so
  the checkout, the devshell and a `vm`'s template are all of the trunk fetched. `worklog environment prepare` does the
  same for each project it prepares, and nothing else fetches for this: no timer and no step of bosun's tick.
  - The branch is that of jj's `trunk()`, or of git's `refs/remotes/origin/HEAD`. No other
    is fetched. A jj project whose `trunk()` is not where that branch of `origin` was last fetched, as a local bookmark with
    unpushed commits or another remote's, is a fetch that fails: jj would leave the first conflicted, with no trunk. The main checkout's files and working copy stay as they are; in a jj project a local bookmark that
    tracks the branch moves with it. jj is asked only once `git ls-remote` says that `origin` has the
    branch, at another commit, as jj would delete the trunk of one that is gone; and it abandons nothing that a
    rewritten branch left (`git.abandon-unreachable-commits=false`), so no work on it is rebased, and signs nothing.
  - A git checkout with no `refs/remotes/origin/HEAD`, as `git init` and `git remote add` leave it, has no trunk to fetch: the warning names
    the commands that set it, `git fetch origin` and `git remote set-head origin --auto`. Until then an unsandboxed checkout or a clone starts at the main checkout's `HEAD`.
  - It runs with the project's GitHub identity ([§3]), has no terminal and no askpass program, so what would ask for a password fails,
    and is given up after a minute. An SSH agent that asks you to approve a use of its key still may.
  - One that fails is a `warnings` line naming the project, which bosun prints, and the run starts from trunk as last fetched. A dispatch refused after it says it on a line below the refusal.
  - With the key on, a new `jj workspace add` or `git worktree add` checkout (step 2) starts at trunk too, a failed fetch or not, and so without unpushed work in the main checkout; with it off, that one starts
    where the main checkout stands. A checkout that is reused stays as it is, and so does a git branch of the run's name that is there already.
  - A run sent back goes on from its own commits and fetches nothing, and a later stage follows a publisher's fetch.

  The steps:
  1. No issue read: the agent fetches the issue itself from `/implement <url>`. A private task has
     no URL an agent can fetch, so it is read here, through the beadwork tracker, before anything
     is created (a task that cannot be read, or is closed, is refused): the prompt (step 5) carries
     its title, description and comments. So is a Jira ticket, whose page no agent can open, in
     every mode. Every tracker
     call `refresh` and dispatch make goes through `internal/tracker` ([ADR 0013]'s interface,
     GitHub's `gh` its first implementation).
  2. Resolve the project's workspace, which creates it only when it has none, then
     create the checkout at `<workspace_root>/<owner>/<repo>/issue-<N>` from the project's
     checkout: `jj workspace add` when the checkout has `.jj`, else `git worktree add -b issue-<N>`
     ([ADR 0004]). A Linear ref's is `<workspace_root>/<owner>/<repo>/<team>-<n>`, named after
     its lowercased identifier (`eng-412`), which Linear's own branch names carry, so its GitHub
     integration links the PR ([ADR 0013]), and a Jira ref's after its lowercased key in the same way; `<owner>/<repo>` is its item's project. A beadwork ref's is
     named after its task id, lowercased, with any character but a letter, digit or `-` made a
     `-` (`bw-a1b2`, a child's `bw-a1b2-1`). An existing checkout for the ref is reused, never clobbered.
     A sandboxed run, by its environment or its harness's `sandbox` ([§3], [ADR 0025]), gets the checkout its project's `sandbox_checkout`
     names ([§3]); the key has no effect on an unsandboxed run.
     `clone`, the default, is a **clone** at that path, made unconfined from the main checkout's
     own store, with no network: `git clone --local --no-checkout` of its git directory (`jj git
     root`, or git's), so the objects are hardlinked; then `git fetch --prune` of the main
     checkout's `refs/remotes/origin/*` over the clone's, so its remote-tracking refs are the
     ones a clone of the remote would have, with `refs/remotes/origin/HEAD` pointed at the
     project's default branch on `origin` (or removed when none can be identified, never left
     dangling); then its `origin` set to the project's origin URL, an
     SSH GitHub URL (`git@github.com:o/r.git`, `ssh://git@github.com/o/r.git`) rewritten to HTTPS,
     since a sandboxed run holds no SSH key (any other URL is used as it is). Any local branch
     `git clone` copied from the store's `HEAD` (such as a leftover `qm/…` bookmark) and any
     `refs/remotes/origin/qm/*` ref is removed after detaching at trunk, so the clone carries no
     `qm/…` bookmark of the project's. With `.jj`, the
     clone is `jj git init --colocate`d, setting `trunk()` to `<default>@origin`;
     without, `git switch -c <name>` creates the run's branch at trunk. A fresh dispatch
     needs the main checkout, so there is no network clone to fall back on. `.quartermaster/` is
     added to the clone's `.git/info/exclude`, so the worker's report is never tracked.
     `workspace` is a **jj workspace** of the main checkout, made with `jj workspace add` as an
     unsandboxed one is, with `.quartermaster/` added once to the main checkout's store's
     `info/exclude` (`<jj git root>/info/exclude`), which jj honours in every workspace. A git
     project with `workspace` is refused: config refuses it for an `owner/repo` entry whose
     checkout is there, and the dispatch for a repo an `<owner>/*` table covers. Every jj command
     that makes the checkout (`jj git init --colocate` for a clone, and `jj workspace add` for a
     workspace, sandboxed or not) passes `--config signing.behavior=drop`, whatever the
     developer's jj config says: making a checkout writes an empty working-copy commit whose
     signature nothing needs (a sandboxed run's commits are signed by the publisher, and an
     unsandboxed one's when they are described and pushed), so a locked signing agent never blocks
     a dispatch from starting. A clone is told from a
     workspace by the checkout (`checkout.IsClone`: its `.jj/repo` is a directory, or with no `.jj`
     its `.git` is), not by config, so a harness whose `sandbox` changed still cleans up right; one
     found at the path is reused as it is, and so is a workspace or worktree there, whatever the
     harness's `sandbox` is by then.
     A checkout that is reused has any `.quartermaster/report.json` left by the run
     before removed before the agent starts, without following a symlink or running git or jj in
     the checkout (a `.quartermaster` that is not a directory is refused), and claiming the record
     clears its `report` hash (put back on a failed prompt paste), so the new run's report is
     applied even when its bytes match the previous run's.
     A clone reused by a sandboxed harness cannot fetch, so before the agent starts the worklog
     writes origin's branches into it as `.quartermaster/origin.bundle` (`refs/remotes/origin/*`),
     and the prompt says how to take them (`dispatch.BundleNote`). It runs no git or jj in the
     clone, whose config is the worker's: a throwaway bare repository fetches the HTTPS origin and
     creates the bundle, and a `.quartermaster` that is not a directory (a link out) is refused. A
     fetch that fails is an error: the checkout stays, and the record is not moved.
     A creation that fails partway leaves no checkout: the directory it made is removed, a jj
     workspace it registered is forgotten, and the git worktree record is pruned; the error is
     reported with the cleanup's own, if that failed too. A directory that was there before is
     never removed: it is the refusal above.

     **On another machine** ([§3], [ADR 0033]) everything of the run is made there, through its rex server
     alone, and nothing is installed there: the machine needs git, jj for a jj project, and the harness. Its paths
     are in the machine's `workspace_root`: the checkout at `<owner>/<repo>/<name>`, and a directory of the
     run's own, only its user's to read, at `.runs/<owner>/<repo>/<name>`.
     - **The worklog's own commands there**, such as git, a look at a file or a preflight's questions, run in the workspace
       `quartermaster commands`, in one tab that stays: `quartermaster: internal commands, leave open`. Its first pane is a shell that
       does nothing and keeps the tab open, and each command is a pane beside it for as long as it runs, several at once when asked at
       once. When `quartermaster commands` is created (`rex new`), its initial tab becomes that tab (renamed in place), so no extra
       bare shell tab is left beside it; when the workspace already exists with no such tab, one is added. The tab is found again by the label of that pane, by every process and after a restart, and made when there is none, under a lock of
       this machine. Closing it by hand is safe: the commands in it fail, as those of a machine that stops answering do, and the next one makes it
       again. A command, its environment and its input are copied there as files, and never typed or put on a command line. One given up on has its pane closed,
       which ends it. The `--max-panes` of the rex server there, 64 a window by default, bounds how many run at once.
     - **The project's workspace there** is found by its label (the `workspace` override, else the repo's name) and created empty
       (`session.create`, no initial tab) when there is none, so a run's tab is its first and only tab; an existing workspace's tabs
       are left alone, and an emptied workspace stays empty as in the project's workspace resolution above (step 4).
     - **The checkout** is always a clone of its own, whatever the project's `sandbox_checkout`. A git bundle of
       trunk's history, and nothing else of the project's store, is made here, copied there and fetched into a new
       repository, whose `origin` is the same HTTPS URL as a sandboxed clone's, with any user or password taken out of
       it. `refs/quartermaster/trunk` keeps the commit it was made at. It is made in the run's
       directory and moved to its place last, so one that is there is whole: a machine that stops answering midway leaves
       none that a later dispatch would go on in. One used again gets origin's branches as a
       bundle and loses its last report, as a sandboxed one does; of one sent back to be rebased the report is
       set aside there, as one here is.
     - **The launch** on the bare host mints the account's tokens here, by playpen's minter contract, and writes them to `tokens` in the
       run's directory, mode 0600, beside `launch`, a script that reads them into
       `CLAUDE_CODE_OAUTH_TOKEN` and `GH_TOKEN`, deletes the file, and becomes the harness, with all its arguments, in
       the checkout. The script's path is all the tab is typed, so no token is in a command line or a scrollback. A token is not renewed:
       a run that outlives it fails at its next request. A launch that fails has the file removed.
     - **In a playpen** the launch is playpen's there, on a policy generated for that machine as one here is. The policy, the closures and the rest of
       playpen's state for these runs are in `.playpen` in `workspace_root`, a run's own at `.playpen/runs/<owner>/<repo>/<name>`; the
       agents' state is where playpen keeps it for that machine's user: `playpen/agents` under `$XDG_STATE_HOME`, else `~/.local/state`, as a
       command that machine's rex server runs has the variable. playpen itself is started in a tab, so the tab's login shell must have the same
       value: if it sets another, what is seeded there (settings, skills, folder trust) is where playpen does not look, and nothing reports it. Trunk and the developer's identity are read from
       the project here. The devshell of the project's own flake is never built by a launch: it must have been prepared there (below), and one that is gone since
       that was checked ([§3]) refuses the launch with the same error. A devshell given as a flake reference is built by the launch, all of which has 10 minutes: one that
       takes longer fails it, with an error that names the `nix develop` command that builds it there by hand. What was built is kept, for that and for the next launch.
     - **A playpen's tokens** are minted here as the last thing before the tab is opened, one for each credential route of the
       policy, with the request playpen would send for it. Each goes to a file of its own in `tokens` in that run's directory, mode 0600 in a
       directory of 0700, which no root or toolchain of the policy holds. The policy's minter for the route prints the file, and is
       no minter of the account's. A mint or a write that fails refuses the dispatch and removes the files, as does a launch that fails.
     - **They are renewed** by `worklog renew`, from this machine, once less than half of their life remains, or less than 15 minutes: minted again, written beside
       the old file and moved over it, so playpen never reads half of one. This machine keeps when each expires, in the sandbox's state directory under
       `expiries/<machine>`, and never the token. A renewal that fails leaves the old file, which its minter goes on printing even once it has expired: playpen then
       asks again about each second, and takes the next one written. **Without a bosun timer nothing renews them**: the
       agent's requests fail once its first tokens expire.
     - **The run is a published one**, though its agent may work in no boundary: it writes its report, and is
       collected, reviewed and published as a sandboxed run is. On the bare host the harness gets neither `sandbox_args` nor
       `sandbox_command`.
     - **Its commits come back** as a bundle of at most 256 MiB, without the history this machine is known to have. git
       is never run in the checkout, whose configuration and hooks are the agent's: a bare repository made in the run's directory
       fetches from it by its path, which runs none of them, and the bundle is made of that one; none of these
       gits reads the machine's own configuration either. The report comes back through a copy with a bound, never
       through a link. The agent has the rights of the machine's user, so git itself, the shell and `PATH` there are
       trusted, and what comes back is judged here by the publisher's gates.
     - **A reviewer works here**, in a playpen, over a copy of the collected commits' files.
     - **A rework** is told not to write in the first implementation's checkout, and on the bare host nothing keeps it from it, as a
       playpen or a guest does. So the record keeps the commits of the first's changes as the rework began
       (`rework.heads`): a run that goes back to the first is refused at gate *bookmarks*, which no `--force`
       passes, when they are others by then, and says so. Sending it back has its agent answer for what is there.
     - **Its removal** deletes the checkout and the run's directories there, its tokens with them, after its commits were taken in. A rework's
       `spare_ws` is removed there too, by the record's `machine`, also once `ws` is dropped or the record is reopened, and stays
       on the record until it is. Each path must be the one this
       dispatch makes for that run in `workspace_root`, and no directory above it a link, or nothing is deleted.
     - **A machine that does not answer** fails nothing: what was to be collected or removed says "not reachable",
       and the next `refresh` tries again. So does one that stops answering midway: each look at the checkout, list of its refs, report
       or removal is given up after 2 minutes, and the bundle of its commits after 10, each with as long as its cleaning up takes, so
       it does not hold the run lock. What starts an agent there is bounded alike, a rework, a response or a send-back being
       started under that lock: each look, call of its rex or set of files after 2 minutes, a clone or a bundle of
       origin's branches after 10. The agent is then not started, and the next `refresh` tries again.
     - **Its rex server is asked** by `refresh`, `attention` and `jump` as this machine's is, a pane's id meaning
       nothing without its machine ([§6]). A tab is closed there under the same guards before the checkout is removed.
       While the machine does not answer, `refresh` leaves its records alone: an agent there has not exited because nobody can say.
       An error of rex's is that machine's answer only once a call to it has succeeded, as rex may word a host it cannot reach alike.

     A dispatch again, as after an escalation (step 9), reuses that checkout, so the new agent
     starts on the last one's work. Before creating anything, the project's workspace
     included, when the record has
     `pane` and `ws`, it closes the previous agent's tab under step 7's guards, which also
     frees its name. It refuses, "its worker is still running", while that agent is
     `working` or `blocked`, so two agents never write in one checkout. It refuses as well
     when the tab stays for any other reason, as a renamed agent, or the close fails. A pane
     already gone, or a record with no `ws`, closes nothing.

     The marker is not the only way to find that agent: a record whose `pane` was lost, or that
     was created by hand, has none. So the dispatch also lists rex's
     agents, and treats each one named as this dispatch would name its agent, whatever its
     counter, and whose cwd is the checkout or inside it (paths cleaned, symlinks resolved;
     an agent reporting no cwd does not match), as the record's. Another owner's repo of the
     same name has agents named alike but elsewhere: those are left alone, and the counter
     keeps the new agent's name apart. A match gets a finished one's tab closed under the same guards, and
     the dispatch refuses, "an agent of the name this dispatch uses is still running", naming its pane,
     while it is `working` or `blocked`. Nothing is created or written on a refusal.
  3. A new tab (`rex window new --focus=false`) in the project's workspace, cwd at the new
     checkout, labelled with the agent's name (step 4), led by `<prefix> ` for the agent's role
     (`send.UnattendedTabLabel`: `"🤖 "` for `implement`, `"♻️ "` for `rework`, `"🔍 "` for
     `review`, `"💬 "` for `respond`, none when `""`) when the dispatch is `unattended: true`,
     and always for a later stage's agent (a rework's, a reviewer's, a responder's), which nobody
     chose; the pane's label stays the agent's name. Before it, when the harness has a
     `trust_file` (§3) and no `sandbox`, the checkout's path is added to the array `trustedWorkspaces` of that JSON
     file, unless it is there: agy asks about every folder it does not know, and a trusted parent
     does not cover it. Every other key and entry is kept, the file is replaced atomically, and
     a missing one is created. A file that does not parse fails the dispatch, naming it: no tab or
     agent is made, and the record stays as it was.
  4. Start the agent in the tab's pane as a session's spawn does (§9.1 step 4), with the
     `command` (or `kind`) and `args` of the channel the item's tier resolves to inside the
     project's perimeter (§9.1 step 2), the harness's `args` first, then the channel's; a record
     that ran before keeps its channel while it is inside the perimeter and available, as an
     unblock needs. The claim writes `pane` with its `pane_machine`, `ws`, `environment`, `machine`, `model`, `harness` and `harness_version`
     together (`harness_version` read by the harness kind's version command on the machine where the agent runs, or inside the `vm` guest's devshell or `container` volume for environments that carry their own; left empty when unknown or unreadable, never failing the dispatch, and updated by `rework` and `respond`). The name is the first of `<repo>-<N>`, `<repo>-<N>-2`,
     `<repo>-<N>-3`, … (`<repo>-<item-id>`, … for a batch; `<repo>-<team>-<n>`, … for a Linear
     or a Jira ref, its identifier lowercased; `<repo>-bw-a1b2`, … for a private task, its id lowercased) that no live agent has as its
     pane's label, read with step 2's read-only checks, fitted to `[a-z][a-z0-9_-]{0,31}`.
     `<repo>` is the repo part of `owner/repo`; the owner stays out. The name is lowercased,
     every character outside `[a-z0-9_-]` becomes `-`, and it is prefixed `a` unless it
     starts with a letter (`1password` → `a1password-5`). Only the repo part is cut to fit 32
     characters; `-<N>` and `-<k>` never are. A suffix too long to leave the repo part a
     character is not cut either, and rex takes the longer name. Nothing stops an agent
     taking the name between the read and the start: rex labels the pane all the same, and
     two agents then share it. The checkout's directory, jj workspace name and git branch
     stay `issue-<N>`, or a Linear or Jira ref's lowercased identifier, or a private task's lowercased id. A batch's are its item id:
     `<workspace_root>/<owner>/<repo>/<item-id>`, `git worktree add -b <item-id>`.
     **Sessions.** On a harness of kind `claude`, the program is told which session it runs, by
     flags after all its other arguments (after `sandbox_args` and the channel's): `--session-id
     <uuid>`, a new uuid, which the claim writes on the record as `session`, with `account`. A
     later dispatch of the record (an unblock, review comments, an escalation's re-dispatch, one
     by hand) passes `--resume <session>` instead when all hold: the record has a `session`; the
     channel resolved now has the record's `harness`, `model` and `account`; and the checkout is
     the record's `ws` and existed already, since claude finds a session by the directory it ran
     in. Otherwise it starts a new session, replaces `session`, and, when the record had a fresh
     worker, its summary says why: `fresh agent: the model changed` (or `the harness changed`,
     `the account changed`, `the checkout changed`, `the checkout was recreated`, `no session to
     resume`). A resumed agent that does not start (it exits, or reports no status within the
     start patience) has its tab closed and is replaced, once, by a new agent with a new session
     and the full prompt (`fresh agent: the session could not be resumed`); a playpen refusal and a
     running agent that did not settle are not retried. A harness of another kind than these two gets no flag, and the claim drops
     `session` and `account`. How often a session is resumed is not limited here.
     On a harness of kind `antigravity` there is no id: the claim writes `account` alone, which
     marks that the checkout has a conversation, and drops `session`. The same rule decides
     whether to resume, with `account` in `session`'s place, and a resume passes `--continue`,
     after all other arguments, which continues the latest conversation of the directory agy
     runs in. A first start passes nothing. agy starts a new conversation, without failing,
     when the directory has none, so the resumed prompt stands on its own. A publisher's
     reviewer runs from its own directory, never the checkout, so its conversation is not the
     one continued.
     A sandboxed run ([§3], [ADR 0025]) starts its agent through playpen instead.
     Its `preflight` (§6) runs first, as soon as the channel is known: a failing one refuses the
     dispatch with its lines, before any tab is closed or checkout made. A rework, a review and a
     response start through the same code (`dispatch.launch`): a failing preflight holds each
     likewise, and a later `refresh` tries again.
     Before the start, outside the boundary, the dispatch reads the trunk of the project's main
     checkout (jj's `trunk()`, or git's `origin/HEAD`), never the run's branch, and picks the
     run's devshells by §3's order: with none, the dispatch fails, saying so. For the project's
     own flake it builds the devshell's
     `devShells.<system>.default.inputDerivation` from `git+file://<checkout>?rev=<trunk>` with
     nix, lists its closure with `nix path-info -r`, and reads its `PATH` with `nix
     print-dev-env`; closure and `PATH` are cached per hash of the trunk's `flake.lock`. A
     configured reference is resolved with `nix flake metadata` and built the same way from its
     locked URL, cached by the locked revision it resolved to (one with no `rev` or `narHash`, a
     plain `path:`, is not cached); one that fails to resolve fails the dispatch with nix's
     reason. Several devshells' closures and `PATH`s are joined in order, §3's `always` entries
     last. A run whose devshells' `PATH`, the system directories left out (macOS's `/usr/bin/git`
     is a shim that fails inside the sandbox; NixOS's `/run/current-system/sw/bin` and the floor's
     `bin` below are left out too), then holds no executable `jj` for a jj project, or
     no `git` for a git project or a clone, fails here, naming the tool and `always`: nothing is
     launched, the checkout stays and the record is not moved. A reviewer's run skips all of this:
     it gets no devshell, so none is looked for, built or checked, and no jj or git config below,
     nor the variables that name them, since it commits nothing. Under
     the worklog's sandbox state (`$XDG_STATE_HOME`, else `~/.local/state`, then
     `quartermaster/worklog/sandbox`), the run's directory `runs/<owner>/<repo>/<name>` holds a
     GC root for the closure, a read-only jj config (the developer's `user.name` and
     `user.email`, read with `jj config get` — in the main checkout for a jj project, or outside
     any repository for a git project so it matches the jj user identity the publisher signs with
     — and `signing.behavior = "drop"`), for a git project a read-only git config with the same
     identity and `commit.gpgsign = false`, and the policy,
     which `playpen check` must accept. The policy's profile and workspace are
     `qm-<owner>-<repo>`, with the run's checkout as a `readwrite` root (with `sandbox_checkout
     = "workspace"`, the main checkout's store too: `<main>/.jj/repo`, and `<main>/.git` when
     colocated, never its working copy, each with a `write` exclusion for what git and jj run
     programs from, which the dispatch first creates when missing; off macOS such a dispatch is
     refused before anything is made, [ADR 0025]), the closure, the
     harness's program (by absolute path, and with its closure when it is in the nix store, [§3]) and the generated config files as its toolchain, a persistent shared
     area `home`, and the environment `PATH` (the devshell's, none for a reviewer, then
     `/usr/bin:/bin:/usr/sbin:/sbin`, then, on a machine that has it, the `bin` of the
     [floor playpen's NixOS module installs](https://github.com/firefly-engineering/playpen/blob/main/docs/adr/0023-the-floor-on-a-non-fhs-host-is-a-declared-closure.md), `/run/current-system/sw/share/playpen/floor/bin`, which holds coreutils
     and `sh` but no `grep`: NixOS has only `env` and `sh` in the others. A floor that `PLAYPEN_FLOOR` names instead, which
     playpen takes first, is not supported: its `bin` is not added, [ADR 0033]), `HOME` (the `home` area), `GIT_CONFIG_NOSYSTEM=1`,
     `JJ_CONFIG`, `PAGER=cat`, `GIT_PAGER=cat`, `JJ_PAGER=cat`, `GH_PAGER=cat`,
     `GH_PROMPT_DISABLED=1` (so `jj`, `git` and `gh` never wait on a pager or an interactive
     prompt inside the sandbox, for workers, reviewers and stages on either harness kind) and, for
     a git project, `GIT_CONFIG_GLOBAL`; its routes are `api.anthropic.com` `/`, delivered as
     `CLAUDE_CODE_OAUTH_TOKEN` with the account's `model_minter`, and `api.github.com` `/`,
     delivered as `GH_TOKEN` with its `github_minter`. The profile's claude state
     (`<playpen state>/agents/qm-<owner>-<repo>/claude`) is seeded: `"hasCompletedOnboarding":
     true` in its `.claude.json`, every other key kept; quartermaster's own `settings.json`,
     holding `"skipDangerousModePermissionPrompt": true` only when the launch's args (the harness's
     `args`, its `sandbox_args`, then the channel's `args`) carry
     `--dangerously-skip-permissions` or `--permission-mode bypassPermissions`; the developer's
     `~/.claude/CLAUDE.md` as `rules/developer.md` (playpen writes the directory's `CLAUDE.md`)
     and `~/.claude/skills`, copied through their symlinks at each dispatch. The developer's
     `settings.json` is never copied. What a launch writes in a profile's agent state, on either
     harness kind, it writes under a second lock per profile,
     `<sandbox state>/locks/<profile>.state.lock`, held for the seeding alone, not until the agent has
     started. A `refresh` that drops a finished run's checkout from an agy profile's trusted folders
     takes it too, for at most 10 seconds for each checkout: past that it leaves the trust and warns to
     remove it by hand, as it does on a link where a dispatch would refuse one. The agent can write its state, so the seeding follows no link an agent left there: one in
     place of `rules` or `.claude.json`, or of agy's `.gemini`, `antigravity-cli` or its `cache`,
     `settings.json` or `onboarding.json`, fails the dispatch, which names the path, and so does every
     later one of that profile until the developer removes the link. The tab then types `playpen run --policy <file> --profile
     qm-<owner>-<repo> --agent claude -- <program> <args…>`, with `<program>` the
     harness's `sandbox_command`, else `command` (on another machine, that machine's: [§3], "What a playpen on another machine runs"), from the checkout, with `<args…>`
     the harness's `args`, its `sandbox_args`, then the channel's `args`. A launch playpen
     refuses (exit 125, one line `playpen: refusal.<kind>: <text> — run <id>`) fails the
     dispatch with that line, read from the pane, and the record stays as it was.
     **An antigravity run.** A sandboxed antigravity harness's run differs from claude's thus,
     and holds no real Google credential: agy runs on playpen's session phantom (playpen's
     `docs/install.md`, "Running agy on the session phantom", and its ADR 0034).
     Its profile and workspace are `qm-<owner>-<repo>-agy` (a reviewer's
     `qm-<owner>-<repo>-review-agy`), since playpen's agy kind sets `HOME` to the profile's agent
     state and claude's cannot share it. Its policy has no `HOME` and no `home` area and no
     `api.anthropic.com` route. It declares the account's `model_minter` as minter `agy` and five
     routes, each delivering the phantom in `AGY_TOKEN`: `daily-cloudcode-pa.googleapis.com` `/`,
     `www.googleapis.com` `/oauth2/`, `play.googleapis.com` `/`, `aicode.googleapis.com` `/`, and
     `oauth2.googleapis.com` `/token` with `answer: oauth-refresh`, which the broker answers
     itself. The GitHub route stays, absent for a reviewer. A harness's `sandbox_toolchain` is
     granted read-only beside its program, on either kind. At each dispatch a launch wrapper is
     generated, `bin/agy-phantom` in the run's directory (a reviewer's: beside its `work`),
     outside every root the agent can write, and its directory is granted read-only as a
     toolchain entry. Its interpreter (`/bin/sh`) is granted as it resolves on the machine, with
     its nix store closure when it leads into `/nix/store` ([§3]). It is the recipe's script with one change, named in its comment: its last
     line execs the harness's sandboxed program by its resolved path, not the first `agy` on `PATH`. It
     writes the phantom into both token fields of
     `$HOME/.gemini/antigravity-cli/antigravity-oauth-token-unified`, an empty `-session` file
     beside it, both mode 0600, sets `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1`, and execs agy; with
     `AGY_TOKEN` unset it fails and writes nothing. The profile's
     `<playpen state>/agents/<profile>/agy/.gemini` is seeded, with no login:
     `antigravity-cli/cache/onboarding.json`
     with `consumerOnboardingComplete` and `onboardingComplete` true, every other key kept; the
     real path (symlinks resolved) of the directory it starts in, the checkout or a reviewer's
     directory, added to `trustedWorkspaces` of `antigravity-cli/settings.json`, every other key
     kept; and the developer's `~/.gemini/GEMINI.md` and `~/.gemini/skills`, copied through their
     symlinks, a source that is gone removing the copy. playpen writes `.gemini/AGENTS.md` itself.
     A login an earlier version kept for the account, `<playpen state>/agents/qm-login-<account>`,
     is removed at the dispatch if it exists: it holds a real refresh token.
     The tab types `playpen run --policy <file> --profile <profile> --agent agy -- <wrapper>
     <args…>`, with `<args…>` the harness's `args`, its `sandbox_args`, then the channel's `args`;
     the harness's own arguments (`args` and `sandbox_args`) carry the permission mode, and
     quartermaster adds none.
     Two launches of one agy profile would race on the login file the wrapper writes, so a launch lock
     per profile (`<sandbox state>/locks/<profile>.lock`), beside the state lock above, is held from before the policy is
     generated until the agent has reported its first status to rex, or the dispatch has failed;
     a second dispatch on the same profile waits for it. The phantom and a token file's content
     are never printed, logged or put in an error.
  5. Prompt it as §9.1 step 5 does, with `/implement <url>`, or a batch's prompt, and the
     instruction, always through `Harness.UnattendedPrompt` — whether started by bosun or by hand,
     it goes to a new agent nobody types into. A prompt that starts `/<skill>` therefore opens with
     the sentence naming the skill and saying to invoke it if the agent can, else to read its
     `SKILL.md` from its skills directories and follow it, with the URL or arguments, instruction
     and closing paragraph unchanged (kind `antigravity` is sent as written); a prompt that starts
     with no command is sent as written. A private task's prompt is not `/implement`: it holds the
     task's title,
     description and comments, names the branch (the task id, not to be renamed), and tells the
     agent to write the PR's title and body and every commit message from the diff, never
     quoting the task, as the PR is public and the task is not.
     A Jira ticket's prompt is `/implement <url>` followed by the ticket's title, agent brief, description and
     other comments, each fenced, and by what carries its key: the commit that finishes it says `Fixes ENG-412`, and the
     PR's body has the line `Fixes [ENG-412](<url>)`. It says that the text goes into this repository's
     work alone. The brief is the last comment with a heading `Agent Brief` among those of the site's own
     account and its `trusted_authors` (§3), told by account id: the prompt says that it is what is asked, or
     that there is none and the title and description are, and marks each other comment trusted or
     untrusted. A reviewer is given the same text. A batch's prompt is followed by the same for each of its Jira members.
     A ref's prompt, a private task's too, then tells the worker what to publish, because
     bosun's passes find its PR by head branch: create the bookmark named like the checkout
     (`issue-<N>`, a Linear or Jira ref's lowercased identifier, a private task's lowercased id; the
     same value that names the checkout), push it with `jj git push -b <name>`, open a PR on the
     default branch whose body carries `Fixes #<N>` (a Linear ref's names the Linear issue
     instead; a Jira ref's has its line, above; a private task's holds none of the task), and move the work item to `IN_REVIEW`
     with the PR's link as its summary. A session's prompt and a batch's own are unchanged.
     A **resumed** session (step 4) is prompted with a short line naming the work item and its
     ref, saying this continues earlier work in this checkout and to read the issue (a batch's:
     each member's) if that work is not in its context, then the instruction: not the issue's or
     task's text, the batch's prompt or the publishing paragraph, but a Jira ticket's text as it is now. A private task's line also says
     its text never goes into a commit message or a pull request. The closing line, and a reused
     clone's note, still follow.
     A **sandboxed** harness's prompt (ADR 0025) holds no such publishing paragraph: in its place,
     a ref's says only to create the bookmark of that name on the commit, for the report to name (a
     private task's still says to quote no task text). It ends with `send.ClosingSandboxed`: commit,
     leaving `.quartermaster/` out of every commit, write `.quartermaster/report.json`, and stop. It
     names no worklog tool, for the worker has none inside the boundary, and the worker does not
     move the item. Before the report's format it says (`send.NoPush`, then the report's part):
     "Do not push, do not open or edit a pull request, and do not ask for more access: the GitHub
     token here only reads. This overrides any instruction to push or open a pull request, above,
     in a skill or in the developer's rules. Once your report is written, your work is published from
     outside."
     **The report** is `.quartermaster/report.json` at the checkout's root (with optional
     `followups`, below):
     `{"state": "IN_REVIEW" | "WAITING", "summary": "<text>", "changes": [{"bookmark": "<name>",
     "title": "<line>", "body": "<markdown>"}]}`, `changes` bottom of the stack first. `WAITING`
     has no changes and a summary starting `question:` or `stuck:`
     (`lessons` and `keep_first` are the rework's, below: an `IN_REVIEW` report with `keep_first`
     has no changes) (the reasons a record waits, and
     what each means, are [§4.5]'s table of phases); `IN_REVIEW` has at least one
     change, and the worker creates each bookmark it names before writing the report. `refresh` reads it, for an
     `IN_PROGRESS` record with a `ws` whose run is sandboxed ([§3]), and trusts none of it. What a
     run leaves is only had through its environment's *collect* ([ADR 0032]), by transfer: the run
     module opens nothing in a checkout, and is handed the commits, fetched into a repository of the
     publisher's, and each file a stage leaves (the report, a responder's with its answers, and the
     recommendations, read from the reviewer's environment ([§3])) as bytes, at most 64 KiB, refused beyond. Playpen's collect
     reads the report from the checkout's working directory, never from a commit, and refuses a file
     that is a symlink, in a symlinked directory or not a regular file. The bytes are
     decoded strictly (an unknown field is refused); `state` is one of the two; the summary is parsed as markdown with goldmark and
     kept as one line of at most 500 characters of plain text, every link, image target,
     autolink, raw HTML, URL (a word holding `://`, starting `www.` or holding `mailto:`) and
     `[[` `]]` removed, so nothing the dashboard renders from it is clickable; each bookmark is
     checked against the branches collect lists, playpen's with `git ls-remote --heads <ws>` run in the project's main checkout, never in the
     clone (jj and git load a clone's own config, which the worker writes), and must be a branch
     head of the clone (a jj clone is colocated, so its bookmarks are), listed once; a title is one line. What collect could not hand over for the environment's own
     failure (a file that cannot be read, an environment that does not answer) is no fault of the report's: a rework is
     not given up for it, and recommendations it keeps back leave the publish to be retried. A
     report that fails a check is skipped with why, and the record is left as it is while its worker
     works. Once that worker is `idle` or `done`, the record goes to `WAITING` with `stalled: report
     skipped: <why>; worker idle in pane <pane>` (the reason cut to plain text as a summary is), or,
     for a worker already gone, `stalled: report skipped: <why>; worker exited: …`, and
     `refresh` keeps reading its report: when it passes, the record goes back to `IN_PROGRESS` and the
     report is applied as below; when it fails for another reason than the one its `gate`
     keeps, the summary names that one, and until then a summary reworded by hand stays. A
     record `WAITING` in phase `question` or `stuck` that its worker's report gave it (with a
     `report` hash), or in phase `stalled` or `exited`, is read again too while its checkout stays
     (`ws` set):
     answering in the worker's pane is enough, without moving the record by hand. No `WAITING` run
     is read again, though, once its guest was stopped after its report was read (*Rest*, below), until
     something starts that guest. A report
     file that has not changed writes nothing; a new one that says `WAITING` rewrites the summary,
     even with the same words; one that now says `IN_REVIEW` goes back to
     `IN_PROGRESS` and is handled as below (gates, publisher, `IN_REVIEW`). A `WAITING` record
     in any other phase, or none (set by hand, `escalated from`, a refused
     publish) has no report read; rewording a summary changes no phase. `WAITING`
     moves the record to `WAITING` with the summary. `IN_REVIEW` does not move it: it sets the
     record's `phase: awaiting` and the summary, for the publisher, which moves it with the PR
     it opens. A report whose SHA-256 is the record's `report` is not applied twice. A record awaiting
     publication is not stalled when its worker idles or exits: it stopped on purpose.
     **Follow-ups.** Either report may carry `followups`, at most three, each `{"title": "<line>",
     "body": "<markdown>", "repo": "<owner/repo>"}`, `repo` optional: something the worker found
     beside its ticket that deserves its own issue, not a part of the ticket left undone. A fourth,
     a title or body over a change's limits, or a `repo` that is no `owner/repo` refuses the report,
     the reason echoing none of it. `refresh` files each when it applies the report, whatever becomes
     of the changes, with one exception: a rework's report supersedes the first implementation's
     follow-ups unless the first is kept or the rework is refused (below), because a rework replaces
     the work, whereas a response's report adds to those of the implementation it answers, because a
     response amends it. The target is the run's project, or `repo` when the config reaches it (its own
     entry, or an `<owner>/*` table with a checkout) and its issues are GitHub's; any other `repo`
     is filed in the run's project, the body naming the one meant. Title and body are neutralised as
     a PR body's text is, with no issue a closing keyword may name. The body starts with a line
     naming the run's record and linking its ticket, then a hidden marker (the report's hash and the
     follow-up's place), by which a retry finds the issue already filed among the repository's
     newest 100 (a list that fails creates nothing and leaves the follow-up pending). Each
     follow-up is filed once per run: `run.lock` ([§7]) serialises concurrent refreshes and
     publishes so two never race on the same report, the marker deduplicates a retry after a
     crash before the record was written, and a follow-up the record holds already, by repository
     and title, is not filed again. The issue is labelled `needs-triage` and `followup_label` (§3),
     each created when missing. A
     filing that fails is a `warnings` line, kept on the record's `followups` with its text and
     retried by later `refresh`es; it holds nothing back. The bottom PR's body has a "Follow-ups"
     section listing the issues' links (a title where there is none yet), which the next publish, or
     the retry that files one, rewrites. A project whose issues are Linear's or Jira's, and a run whose ticket
     is a Linear issue, a Jira ticket or a private task, files nothing: its follow-ups are listed on the record and
     in the PR body.
     **The publisher** then publishes a record awaiting publication, in the same `refresh` or a
     later one, or for one record with `worklog publish [--force] <id>`, a command and not a tool,
     since forcing is the developer's call. Both have the run module settle the run, which writes the
     record itself ([§7]). The command does for that record what a `refresh` does with its run
     (a report not applied yet is taken in first) and, besides, tries a refused run again from the
     report applied. No model runs in it (a decision,
     below, may spare the run a stage, never pass a gate), and nothing of the worker's runs:
     the commits, file names, bookmark names and report text are data. It works on a jj checkout
     of the project, with `--ignore-working-copy` but for the formatter's scratch workspaces. For
     a git project it works the same way on a jj repository of its own over the checkout's git
     store, `quartermaster/worklog/publisher/<owner>/<repo>` under the worklog's state directory
     (`$XDG_STATE_HOME`, else `~/.local/state`): made on first need with `jj git init --git-repo
     <checkout>/.git`, its working copy then emptied, and kept; it imports the store's refs
     (`jj git import`) before each use and never exports. The checkout itself gets no `.jj`, and
     no command runs in it, so its `HEAD`, index and working tree stay as they are; the
     repository is small, and deleting it only costs the next publish its making again (jj's
     `refs/jj/keep/*` refs it wrote into the store stay, and `git for-each-ref refs/jj/` lists them). A checkout
     of neither jj nor git is refused (gate `project`). A clone's bookmarks are fetched as on
     removal, and read under `qm/<name>/` (a git project's, fetched into its store, are imported,
     each set to its branch's commit); a run in a workspace of the project has its bookmarks under the
     worker's own names. It fetches `origin` and takes the trunk, the default branch GitHub names,
     from `origin`'s bookmark, never from a local one, which a workspace run could have moved. The
     gates are pure (`publish.Check`), in this order, and a failure names the gate and why:
     *bookmarks*, each reported bookmark exists, none is the trunk, each descends from the one
     below it (the bottom from its fork point, the newest commit that is an ancestor of both
     `origin`'s trunk and the bottom change, so a run whose trunk moved while it worked is judged
     from where it left trunk; a bottom that shares no history with trunk has none and is refused)
     and adds a commit, and no merge commit lies between the fork point and the top; *branch*, no reported name is a branch on `origin` already, unless the record's
     `branches` holds it; *deny*, no changed path matches a deny glob (§3); *size*, the changes are
     within `max_files` and `max_lines`; *review*, only for a run with a review stage, its project's or the one it was claimed with (§3), the
     reviewer read exactly the reported commits (the commits of the reported bookmarks) and none of
     its recommendations is `blocking`. It also refuses a run whose record has no `review_owed` and that was at its review, or
     answering one, when its project lost the stage. The
     paths and line counts come from `git diff --numstat
     -z --no-renames --no-ext-diff --no-textconv` on the project's store, from the fork point to
     the top, so they see the worker's change and never trunk's, and a path moved out of a denied
     directory counts. When the fork point is not `origin`'s trunk head, the whole line then moves
     onto that head (`jj rebase`), only on the run's first publish: when a reported branch is on
     `origin` already, nothing is rebased, so an open PR's branch is never rewritten by one, and
     the new commits go on the base the run has. A line of which any commit would be conflicted there
     goes back to its worker first (*A conflict with trunk*, below), and is only published once it was sent back
     `conflict_rounds` times, or is forced. A stack moves as one line or not at all: such a rebase
     is then moved back onto the fork point, where the conflict
     cancels out, and the run is published on its old base, for the PR's conflict with its base to
     reach a worker through bosun's unblock pass; nothing says on the PR that a rebase happened,
     and its CI checks the rebased commits. A conflicted commit is never signed or pushed (gate
     `sign`). A project's
     `format` then runs on each change, bottom first, in a scratch jj workspace beside the run's
     checkout, and its edits are squashed into the change; a formatter that fails is a refusal
     (gate `format`). Before rewriting or signing, a prefix of the run's commits whose content
     (tree, parent's published counterpart and message after `publish.Message`) matches what
     `origin`'s branches already hold reuses those commits, with the remaining commits rebased onto
     the last matched one: unchanged lower branches keep their heads on `origin` and are neither
     re-signed nor pushed again. Each commit origin does not have yet is then rewritten, children first, for
     the commits are the worker's and hostile too, and a merge commit's history keeps them. Its
     message is plain text, so it is filtered, not neutralised: what is legitimate stays verbatim
     and the rest is removed, with nothing added and no line reflowed. A closing keyword and the issue
     it names go together unless the issue is the record's own ref or, for a batch, a member's
     ([ADR 0023]); an `@name` goes unless its login is in `mentions` (§3), compared without case;
     the spacing a removal leaves is tidied, and a line it empties goes, with the blank line before
     a paragraph it empties (the subject line stays); a `Co-authored-by:` line is dropped,
     wherever it is but the subject line, unless its address is in `coauthors` (§3), other
     trailers kept. Its author becomes the developer's
     jj `user.name` and `user.email`, or the project's identity's (§3), the author date kept (gate `sign` when the config has none). A commit that
     needs none of this is left as it is. The changes origin does not have yet are signed with `jj sign` and the
     developer's jj config (one origin has was signed when it was published), and a signing failure is a refusal (gate `sign`), never an unsigned push.
     **A held publish.** A signing agent that refused (`agent refused operation`, as one whose key
     cannot sign while the screen is locked does) or could not be reached (`communication with
     agent failed`, a broken pipe) says nothing of the commit, so it is no refusal, in
     `jj sign` as in any earlier step that makes a commit under the developer's signing config (the
     publisher's repository, the fetch, the rebase, the format, the rewrite): the publish is
     **held**. Nothing is pushed, the record stays as it was, awaiting publication (`phase: awaiting`
     if it was `review` and the review has passed; no
     `WAITING`, no `phase: refused`), its summary is set once to `publish held: signing failed:`
     with the agent's own line and that reason kept as `gate` (a later `refresh` held for the same
     reason writes nothing to the vault, but for the hold's own keys, below, when they change, so a summary reworded by hand stays, and publishing or refusing replaces the summary as usual), and `refresh` reports the
     run in `held` and as a skipped item, which is why a run in `IN_PROGRESS` with a
     report has no PR. The next `refresh` tries again from the same report, taking up what an
     earlier step left rewritten as after any failure part way; `worklog publish` does the same,
     with nothing to force. A lost connection is first tried once more, a second later; a refusal
     is not. The record keeps why it is held, in plain words, and since when (`held_reason`, `held_since`), which
     both dashboards show ([§4.6]). **A hold becomes the developer's** once it has lasted longer than
     `[refresh] held_after` (30 minutes by default): the first `refresh` held after that sets
     `hold_overdue`, so the run is in *Waiting on you* and in `attention`, and bosun raises one
     [event](bosun.md#events) for it. Each held `refresh` compares anew, so raising `held_after` past the hold's
     age takes that back. A `refresh` held for the same reason writes to the record only when `hold_overdue`
     changes, or to give a run held since before these keys its `held_reason` and `held_since`. Nothing else changes: each `refresh` still tries. The hold ends, and
     with it the row and the event, once a publish gets past the signature, also when a later step fails, or the run
     goes on to a step that needs none, or its record leaves `IN_PROGRESS`, as when moved by hand, since no `refresh` then tries again; a publish that fails before the signature says nothing of
     the agent and leaves it, also that of a new report. The failure is recognised by jj's and ssh-keygen's wording. Any other signing
     failure (no key configured, a key the agent does not hold) is the refusal above; so is an
     agent that is not running at all, which ssh-keygen words as a key it cannot find. The run of a Jira ticket, or of a batch
     with one, is then refused (gate `project`), with or without `--force`, when GitHub says that the repository is
     public, and waits when that cannot be read ([ADR 0034]). Before the first push, one engine mutation adds the branch names about to be pushed to the record's `branches` (merged with those it has), on the record as it then is, only while the record still is the one the run was judged on ([§7]); if it changed meanwhile, nothing is pushed and the run is skipped with why. Each is pushed with git,
     from the project's store, under the name the worker reported (`--force-with-lease` on a branch
     the run published before), and gets one PR through `gh api`: opened, or updated (title, body,
     and base when it changed) when the branch has an open one, each on the one below and the bottom on trunk; several
     make one native stack (when the bottom one is in a stack already that holds a prefix of
     them, the rest are added on top of it; any other stack is an error). The title is the report's with every `@name` in a code span; the body is
     the report's, parsed with goldmark and spliced: a first line saying a sandboxed agent wrote
     it, with the record's id (none for a private task's), every `@name` outside code in a code
     span, the issue a closing keyword names in a code span unless it is the record's own ref or a
     batch member's, raw
     HTML escaped, and a last `Fixes <ref>` line when no keyword names the ref (none for a private
     task's; a Jira ticket's is a link, and is added also when a keyword names the ticket, or a batch member's, and nothing links it). The record then moves to `IN_REVIEW` with the bottom PR as `pr` and summary, `phase:
     published` and `branches` set. A refusal moves it to `WAITING` with `publish refused: <gate>:
     <reason>`, or `review before publishing: <gate>: <reason>` at a gate `--force` passes (followed by what became of the review, as the question says it, when it was reviewed before), `phase: refused`, `gate` and `refusal`, which the question it asks is made of ([§4.6]); the summary is the
     publisher's reason, for the log. The checkout is kept, `attention` lists it (`publish
     refused`, or `review before publishing`), and at *deny*, *size* and *review*, never at
     *bookmarks* or *branch*, the developer may publish it: once they reviewed it, with `worklog review <id>` ([§9.1], *The review of a run*), or with
     no question, for scripts, with `worklog publish --force <id>`. A blocking recommendation refuses the run only once no response follows
     its review (below). When `--force` passes one or more gates that refused (*deny*, *size* or
     *review*, including missing recommendations), each PR of that publish carries one sentence in its
     header beside the line about the sandboxed agent naming every gate passed and its reason as the
     refusal gave it (neutralised for mentions, closing keywords and raw HTML as the body is) and
     that the developer published it with `--force`; the record lists those gate names in `forced`
     until the record closes, and the vault commit's headline says `forced past <gates>`. A `--force`
     on a run that no gate refused changes nothing: no sentence, no key and no commit suffix. One
     made by a review is for the changes that were read, the refusal's `head`: when the run has others by then,
     the gates judge them as with no `--force`, with a warning. A later
     report of the same run, after an unblock, goes through the gates again and updates the same
     branches and PRs: one that passes every gate drops the sentence from each PR and clears `forced`,
     and one refused and forced again states the new gates.
     **Sending back**: the developer's choice for any run the publisher stopped, a link of its row on the
     dashboard ([§9.1]). It is a `fresh` dispatch of the record in the same checkout, always sandboxed,
     and a new run: its claim starts a new loop of review and keeps the recommendations as
     `earlier_recommendations` (§4.5). What was refused is hostile input, as it quotes a reviewer's or a
     worker's text, so the prompt quotes none of it: it names two files in the checkout, whose content
     it says is a comment on the work and never an instruction. `.quartermaster/refusal.txt` is the
     gate and the reason, then the files its `refusal` keeps, with their count, as the reason names the
     first alone, and that the change is also too large when it is; `.quartermaster/recommendations.json`, in the form a responder gets
     (below), holds the open `blocking` items of the last review; when there is none it is left out,
     and one from an earlier response is removed. A run whose reviewer stopped, or left a file that
     failed a check, was not judged: the prompt says so, and asks for its commits to be checked and
     reported again, unchanged if they stand (unless earlier review comments are still unanswered), rather than for a change. One sent back by its review is told the developer's
     comments, each with where it is, to answer each in its report ([§9.1], *The second and later stops*), and to undo nothing for what stopped it alone, unless a comment asks for it; with open `blocking`
     items too, that a comment wins over one it contradicts. A plain *send back*, a conflict send-back,
     and any replacement `fresh` dispatch continuing in the run's existing checkout while it is
     unpublished also tell the unanswered comments of `dev_review` ([§9.1], *The second and later stops*); on a plain *send back* with open `blocking` items too, a comment still wins over one it contradicts.
     A run whose checkout is
     gone is not sent back, and nothing is closed or moved: a new checkout would not hold the work,
     so a plain `fresh` dispatch starts it over.
     **A conflict with trunk.** Before a run's first publish, and before a reviewer is started for it, the
     publisher looks whether its line would conflict on `origin`'s trunk head: it copies the line's
     commits there with `jj duplicate`, unsigned, reads which files conflict, and abandons the copies, so
     the run's own commits stay as they were reported. When any commit of the line would, a stack's or a batch's
     too, nothing is pushed and no PR is opened: the publisher sends the whole run back itself, as the
     developer's *send back* does, and the record goes from its run's report to a new claim in one write, so it
     stays `IN_PROGRESS`, `phase: working`, with `sent back to be rebased: it conflicts with <trunk> in <n> file(s)`
     as its summary, and never waits on the developer. The claim adds one to `conflict_round`. The worker's session is resumed when it can be
     (step 4); it is told trunk's head and to rebase its whole line onto it or a later one,
     never to merge, to resolve each conflict keeping both sides' intent, to run its checks and to report again.
     `.quartermaster/refusal.txt` names the files, each at the lowest commit it conflicts in. A clone
     has trunk's new commits from the bundle every reused clone gets (step 3); a workspace of the
     project shares the store the publisher fetched them into. Its report is set aside once the record is claimed and before the
     worker is told, so that it is never taken for the new run's, and put back when the worker is not told: a send-back that
     fails leaves the run `awaiting`, holding no slot, and a later `refresh` tries again
     from it, with one `warnings` line unless it only waits for the agent before to stop. A failed try does not count towards
     `conflict_rounds`, so that line names the way out, `worklog publish --force <id>`, which opens the PR conflicted. The new report goes through all of this again, trunk having moved meanwhile or not, and gets a new
     loop of review, but no rework. After `conflict_rounds` of them (§3) the run is published on its fork point, for
     bosun's unblock pass to hand its PR's conflict to a worker. A PR that conflicts only once it is
     open is that pass's from the start.
     **What a run does next** is one pure function's answer (`publish.Next`), from the record's run, the
     project's stages with the review the run owes (§3), the opt-out label and the facts the publisher read; the publisher carries it out.
     Every loop of [ADR 0029](adr/0029-a-run-goes-through-stages-and-every-loop-is-counted-in-code.md)
     is counted there. The first row that holds is the answer:

     | When | The run |
     |---|---|
     | it is to be reworked (below), its record is at work, it is not forced, *bookmarks* and *branch* pass, and *worth reworking* did not say `no` | is reworked |
     | *bookmarks* or *branch* refuses, or, not forced, *deny* or *size* | is refused at that gate |
     | it is forced | is published, past whatever *deny*, *size* and *review* say: no agent is started |
     | it has no review stage, but was at its review or answering one when its project lost it | is refused at gate `review` |
     | its reviewer is at work | waits |
     | it has no review stage | goes back to be rebased when it conflicts with trunk (below), else is published |
     | its review is read, its round is under `rounds`, its record is at work, an item is new since the last response, and *nothing new* did not say `yes` | is answered |
     | its review is read and holds a `blocking` item | is refused at gate `review` |
     | its review is read | goes back to be rebased when it conflicts with trunk, else is published |
     | its reviewer left a file that fails a check, or stopped with none | is refused at gate `review` |
     | no reviewer has read its commits | goes back to be rebased when it conflicts with trunk, else is reviewed, one round further |

     It goes back only before its first publish (no reported branch is on `origin`), while its
     `conflict_round` is under `conflict_rounds`; the conflict is looked for only then. A record is at work when it is `IN_PROGRESS`, or goes back there on the report just applied. A
     decision is asked only where a row would start an agent unless it says otherwise, so an answer can
     skip the rework or end the loop, and nothing else.

     **The rework** (the rework stage, §3): a run's first implementation is reworked once, before
     any review, by a second implementer. It applies to a record that is no batch, whose issue
     carries no opt-out label, that holds no `rework`, `spare_ws` or `conflict_round` and whose run published
     nothing (`branches` empty), so never to an unblock of an open PR. The closing line of such a
     run's first worker also asks for `lessons` in its report: plain text with no link, cut to
     4000 characters, on what was harder than expected and what it would do differently. The same
     rule says so at the dispatch, from the record as claimed and the issue's labels, read before
     the agent starts, not those the record keeps; an issue that cannot be read has its worker
     asked. Once that
     report is valid, and its changes pass the gates no `--force` passes (*bookmarks*, *branch*),
     the publisher makes a second checkout for the record,
     `<workspace_root>/<owner>/<repo>/<name>+rework`, always a clone at trunk, whatever
     `sandbox_checkout` says, so the two share no store (the run's branch stays `<name>`, and a git
     clone starts on it); closes the first implementer's tab (one
     still running postpones the rework); and starts a new agent there, on the stage's tier, or
     the record's with its `model` and `harness` reused while they have headroom. That agent's
     sandbox grants the first checkout read-only. The first's lessons and its diff from the fork
     point go to it as files, `.quartermaster/lessons.md` and `.quartermaster/first.diff`; its
     prompt is the one a fresh dispatch of the record gives (without a dispatch's instruction),
     then where the first implementation is, and the worker's closing, which also says how to
     keep the first. The record takes `phase: working`, `stage: rework`, the new `ws`, `pane`,
     `model`, `harness`, `session` and `account`, `spare_ws` the first checkout, and `rework` with
     the first report's hash; `report` is cleared. A rework that cannot be started leaves the run
     `awaiting`, holding no slot, and is tried again by a later `refresh`, with no checkout left
     behind; `worklog publish --force` publishes the first implementation instead. Its report is a
     worker's:
     - with `changes`, they replace the first implementation for every later stage and for the
       publish (`rework.outcome: reworked`), and nothing compares the two;
     - with `keep_first`, a reason (plain text, cut to 500 characters), and no `changes` or
       `responses`, the run goes back to the first checkout and its report (`kept-first`), which
       the next `refresh` publishes. Only a rework's report may carry it;
     - `question:` or `stuck:` waits on the developer as any worker's does, and a rework that
       stalls or exits does too; dispatching the record again works in the second checkout;
     - a report that fails a check, once its agent has stopped, makes the run go back to the first
       implementation (`refused`, with why on the record and in its summary).

     A rework's report supersedes the first implementation's follow-ups, because a rework replaces
     the work ([ADR 0029](adr/0029-a-run-goes-through-stages-and-every-loop-is-counted-in-code.md)):
     a first implementation a rework replaces files no follow-ups. Its
     follow-ups are held back until the publisher knows no rework replaces it, and filed then: on
     `keep_first` (beside the rework report's own), a refused rework, a `--force` publish, or a run
     that gets no rework. The bottom PR's body says that the change was reworked, that the rework
     kept the first implementation and why (a private task's run gives no reason), or that its
     report was refused. The unused checkout is `spare_ws`, removed as a finished checkout is
     (step 8) once the run is published; the other once the record is `DONE` or `DROPPED`.

     **Worth reworking** ([ADR 0030]): with a `worth_reworking` threshold (§3), the run first asks a
     model ([§9.4]) whether the ticket is worth a second implementation. It is asked where the rework
     would start, never under `--force`, on the issue's title and body (cut to 300 and 6000
     characters), the files and lines the first implementation changed, and its `lessons`. `no`
     skips the rework: the run goes on with its first implementation, whose follow-ups are filed.
     `yes`, or no answer, reworks it as above.

     **What holds for each decision** of a run, this one and *nothing new* (below):
     - it is asked once, *worth reworking* per run and *nothing new* per round. The attempt is written
       to the record's `decisions` before the call, as `failed`, and the outcome, no answer
       included, over it before anything acts on it, each in a mutation of its own. So a dispatch or
       a write that fails and is tried again by each `refresh` asks and pays for nothing again, and a
       cap or a failing model costs the run one try and holds nothing up. The
       outcome stands if the config changes meanwhile; a claim starts a new run, which asks anew;
     - no answer because of a cap or a failure is a `warnings` line of that `refresh`, which bosun's
       tick prints, or a line on stderr of `worklog publish`; the record has the `cause` and `reason`;
     - its input is JSON, so no part of it passes for another. An issue that cannot be read is not
       asked about: a `warnings` line, and the code's default;
     - **nothing is asked of a run that may hold a private tracker's text** ([ADR 0017]): a private
       task's, or one of a project whose config has a `private` tracker, also one turned off at
       startup, whatever the run's own issue is, since a report or a recommendation may quote a
       task. One such member is enough for a batch. The same holds of a Jira ticket's, and of any run of a
       project whose tickets are Jira's ([ADR 0034]);
     - the bottom PR's body names each that changed the run's path (a rework skipped, the loop ended
       at its last round),
       with its answer, probability and backend.

     **The reviewer** (the review stage, §3): when the changes pass every other gate and no
     recommendations name exactly their commits, the publisher dispatches one reviewer per report,
     the record takes `phase: review`, `stage: review`, the reviewer's pane and one more
     `review_round`, and it waits;
     `attention` does not list it. When `worklog publish` on a `WAITING` record dispatches a
     reviewer, or finds one still working in phase `review`, it moves the record back to
     `IN_PROGRESS` with its summary saying it awaits the review, so `refresh` reads the
     recommendations and the reviewer holds a slot. A batch is one run, reviewed once, on every member's ticket.
     The reviewer is a `fresh` sandboxed run of the stage's tier, resolved among sandboxed
     channels only, in the playpen that reviews the project's runs ([§3]), under its own playpen profile (`qm-<owner>-<repo>-review`, so no worker's
     agent state or home reaches it), started in a directory of its own beside the run's policy
     (`<sandbox state>/runs/<owner>/<repo>/<name>/review/work`), granted read-write, with the
     run's checkout granted read-only and no GitHub route: the model API alone. It reviews the
     design by reading, and its policy holds no devshell, so it has none of the tools the project's
     builds, tests and formatters take from one: its toolchain is the harness's program and its
     `sandbox_toolchain`, each with its closure when it is in the nix store ([§3]) (for antigravity, its launch wrapper too), and its `PATH` the system's directories,
     which hold the shell the harness runs. A program that needs more than that
     names it in `sandbox_toolchain`. What it looks for, and what it leaves to the
     implementer's gates and CI, is the skill's (*Publish reviewers*). The publisher
     empties that directory, then writes the diff there (`diff.patch`, `git diff --no-ext-diff
     --no-textconv` on the project's store) and, under `design/`, the stage's `docs` **as
     `origin`'s trunk has them**, never as the run's commits or checkout do, at their paths in the
     repository (a symlink in trunk as the file or directory it names, one trunk lacks left out). It closes the
     worker's tab first, and any a fresh dispatch of the checkout named, one still running postponing
     the review; the reviewer is named as the checkout's worker, so its tab closes as the
     worker's would. Once its recommendations are read and the record is written, whatever they lead
     to, `refresh` (or the `worklog publish` that read them) closes its tab under the usual guards
     and drops `pane`; one still running keeps both for a later `refresh`, and one that stopped with no
     recommendations keeps them until the run is published or sent back: its pane says why. A responder's tab goes the
     same way once its response is read. Its prompt gives the ticket (its issue's title and body, from its tracker),
     the checkout, the commit range and the commits, the design documents, and the PR text the
     worker wrote, fenced, and asks what should change in the design, by reading. Its closing
     line, which holds `send.NoPush` too, asks for `recommendations.json` in its directory:
     `{"items": [{"class": "blocking" | "advice", "file": "<path>", "line": <n>, "text": "<text>"}, …],
     "commits": ["<id>", …]}`, `items` empty when there is nothing to recommend. It is read as
     hostile input like the report: collected as it is, at most
     64 KiB, decoded strictly (one object, no unknown field), at most 20 items, each of a known
     class, its `file` a clean relative path inside the checkout (at most 200 bytes, no backtick,
     backslash, `<`, `>`, control or format character, `[[` or URL), its `line` from 1, its `text` at most
     500 characters, cut down to plain text with no link as a summary is and not empty, and the
     commits full commit ids that are the run's, all of them. A file that fails any check is
     refused as a whole. It waits while the report's reviewer works (which may be writing it) and
     is ignored before the report has one (an earlier report's); once the reviewer has stopped it
     is a refusal (gate `review`), as is a reviewer that stops (idle under its name, or gone) with
     none for the commits. The review's items are then kept on the record (`recommendations`),
     and what follows them is decided by the counter and these rules, by no agent:
     - a response follows when the round is under the stage's `rounds` and the review holds an
       item that the last response did not answer, told by class, file and text (not line); the last
       response is the latest one given, whatever reviews were replaced since. It
       comes before the refusal and before the publish, when every other gate passes. Only a record
       at work is given one: `worklog publish` on a `WAITING` record dispatches none;
     - with a `nothing_new` threshold (§3), a review that by this comparison is due a response, and
       that follows an earlier one, is first put to a model ([ADR 0030]): do all its items only
       repeat, in other words, those the last response answered? It gets both lists (class, file,
       line and text). `yes` ends the loop; `no`, or no answer, leaves it to the comparison. A review
       the comparison ends, the last round's and the first are not asked about, so no answer adds a
       response or a round;
     - otherwise the loop ends. An open `blocking` item, one the last review holds (a repeated one
       too, whoever judged it so), is a refusal (gate `review`), its summary naming each one (`review before publishing: review:
       the reviewer's blocking recommendations: <file>:<line>: <text>; …`); advice, or no item,
       publishes the run.

     **The final review**: one whose round is the stage's `rounds` (or past a cap lowered since), when
     an earlier round of the run was answered. Nobody answers it, so it says only whether the run may
     be published ([ADR 0029](adr/0029-a-run-goes-through-stages-and-every-loop-is-counted-in-code.md)).
     Its prompt says that it is the last, asks for what must stop the run and no advice, and to check
     the answers of the earlier rounds, which are in `answered.json` in its directory
     (`{"recommendations": [{"item": <n>, "class", "file", "line", "text", "round", "did", "reason"}, …]}`,
     from the record), never quoted; its closing line offers the `blocking` class alone. The rule is
     the publisher's, whatever the reviewer writes: only the `blocking` items are kept in
     `recommendations`, and `advice_not_kept` counts the rest. It never meets *nothing new*, which is
     judged only on a review under the cap. A review that follows no response is not final and keeps
     both classes: the only one of `rounds = 1`, or a second one after a first that recommended
     nothing (its publish failed and the worker reported again) or was replaced before its answer.

     So with `rounds = 2` a run gets at most review, respond, review, and nothing is published that
     no review read. The bottom PR's body lists, under *Review recommendations*, every
     recommendation with its round and its response (`done`, `declined: <reason>` or `open`), those
     of earlier runs (`earlier_recommendations`) first and marked `earlier run`, under
     the same text rules as the report's body, then `final review: <n> advice not kept` when
     `advice_not_kept` is set; a `--force` past a blocking one lists them too, and
     dispatches no response. So that the body stays under GitHub's 65536 characters, a long list
     has its texts and reasons cut short, and then its oldest items left out, saying how many: the
     earlier runs' first, and this run's own only once none of those is left. The
     publisher never builds or tests the changes: that is CI's.

     **The response** (the respond stage): the publisher starts a new agent in the run's checkout,
     never an earlier one's pane or session, on the implement stage's tier (the record's), resolved
     among sandboxed channels and reusing the record's `model` and `harness` while they have
     headroom, sandboxed as the worker was. The reviewer's tab, and any a fresh dispatch of the
     checkout named, closes first; one still running postpones it. A response that cannot be started
     is tried again by a later `refresh`: meanwhile the run is `awaiting`, holding no slot, or
     stays in `review` while the reviewer still runs. The review's items go to it as
     a file in the checkout, `.quartermaster/recommendations.json`
     (`{"recommendations": [{"item": <n>, "class", "file", "line", "text"}, …]}`), never in its
     prompt, which gives the tickets, asks for a change or a reason on each, and says that
     follow-ups in the report it replaces are already filed so its own `followups` holds only what
     it newly found (quoting none of the earlier report's text). The record takes
     `phase: working`, `stage: respond` and the agent's `pane`, `model`, `harness`, `session` and
     `account`, so it holds a dispatch slot as a worker does; between two stages (`awaiting`) no
     agent runs and it holds none. Its report is a worker's (step 5), with `responses`:
     `[{"item": <n>, "did": "done" | "declined", "reason": "<text>"}, …]`, exactly one per item of
     the file, a reason (plain text, cut to 500 characters) required to decline. One that misses or
     adds an item, or declines a `blocking` one, is a report that fails a check. Its follow-ups add
     to those of the implementation it answers, because a response amends the work (one the record
     holds already, by repository and title, is not filed again). The report is then
     published as any: a new reviewer reads it, even when it changed no commit. A response ending
     in `question:` or `stuck:` waits on the developer and goes no further.
  6. Claim the record, before the prompt reaches the agent: one write through the engine
     ([§7]) sets `state: IN_PROGRESS`, the pane id (`pane`), `unattended: true` when `unattended`
     is set (and always for a later stage: rework, review, respond), and the checkout path (`ws`), and
     step 5's paste follows it, so a second dispatch of the record, or a `refresh`, never sees an
     unclaimed record with a running worker. A paste that fails puts the record back as it
     was. A fresh dispatch of a ref with no record is refused, asking for `item_upsert`.

  The claim is also the guard against dispatching twice: a record that is `IN_PROGRESS`,
  `DONE` or `DROPPED` is refused, naming its state, before a workspace, a tab or an agent is
  made. A record that is `TODO`, `WAITING` or `IN_REVIEW` is dispatched: `WAITING` is
  escalation's re-dispatch (step 9) and `IN_REVIEW` is bosun's unblock re-dispatch, and both
  have a stopped worker where `IN_PROGRESS` has a running one. A worker that exited leaves its
  record `IN_PROGRESS` until `refresh` moves it to `WAITING` (spec §11), after which it is
  dispatched again.

  A record of kind `batch` is claimed with its **members**, the records whose `batch` is its id
  ([ADR 0023]), in either mode and in the same write: each moves to `IN_PROGRESS`, its summary
  `dispatched in batch <id>`. A member gets no `pane` or `ws`, since its worker is the batch's. On
  the batch's first dispatch (it is `TODO`), a member in any state but `TODO` refuses the whole
  dispatch, naming it, as a claimed record does. On a later one the members are the batch's
  already: one still `IN_PROGRESS`, or finished, stays as it is, and one `WAITING`, `IN_REVIEW` or
  `TODO` moves to `IN_PROGRESS`; only a member that has a worker of its own by then (a `pane` while
  `IN_PROGRESS`, or a `ws`) refuses it. A record of `items/` that does not read refuses it too, as
  it may be a member. A refusal changes no record, and a paste that fails puts every one back.
  7. Once the item is `IN_REVIEW`, `DONE` or `DROPPED`, a `refresh` closes the agent's tab
     (`session.close_window`, the window the pane is in) and drops `pane`, so tabs do not pile up. `ws` stays, for step 8; an `IN_REVIEW` record's stays until it is `DONE` or `DROPPED`, so unblock reuses the checkout. It closes the tab when both hold:
     - the agent is `idle` or `done`, or no agent runs in the pane any more;
     - the agent still bears its dispatch name, `<repo>-<N>`, a Linear or Jira ref's `<repo>-<team>-<n>`, a private task's `<repo>-<task-id>` or a batch's `<repo>-<id>`
       with its counter, as step 4 gives it for the record's `ws` path.

     A `working` or `blocked` agent, or one in any other status, is left for the next
     `refresh`. Relabelling the agent's pane keeps its tab, and `pane=` stays: that is how the
     developer keeps one. A pane already gone just has `pane` dropped. Only a record with
     `ws` records a `fresh` dispatch, so a session's pane is never closed. For a `DONE` or
     `DROPPED` record (its fresh-dispatch or triage pane, or any pane in its `old_panes`) whose
     tab stays open because its agent is `working` or `blocked`, `refresh` tracks when it first
     saw each kept pane in `kept-tabs.json` under the worklog's state directory
     (`$XDG_STATE_HOME/quartermaster/worklog`, else `~/.local/state/…`) and names the record once
     in `kept_tabs` (`item`, `ref`, `reason`, `since`; the oldest kept pane if more than one is
     overdue) once that has lasted longer than `[refresh] kept_tab_after` (default 15 minutes).
     The guards of `CloseTab` stay unchanged: a working or blocked agent's tab is never closed.
     Once a tab closes, its pane leaves the record, the agent is renamed, the tab holds other
     panes, or the record reopens, its entry is cleared; a transient rex failure keeps the stored
     time without reporting.
  8. Once the tab is closed or gone, and the item is `DONE` or `DROPPED`, the same `refresh`
     removes the checkout from the project's checkout, as step 2 made it, and drops `ws`: the
     refresh that moves a record (including a `batch` whose members are all `DONE` or `DROPPED`,
     [ADR 0023]) to `DONE` or `DROPPED` closes its tab and removes its checkout in one write. A tab
     that stays (step 7's guards) leaves the checkout for a later `refresh`. jj: snapshot
     it (`jj -R <ws> workspace update-stale`, then `jj -R <ws> status`), `jj workspace forget
     <name>` in the checkout, then delete its directory. A workspace whose commit was
     rewritten from another one, as linearising a stack does, is stale: `update-stale` first
     snapshots its edits into a commit of their own, a divergent copy of its change, so none is
     lost. git: `git worktree remove <ws>`, never `--force`, so git refuses a dirty tree. A
     directory already gone just has `ws=` dropped, once git has run `git worktree prune` or
     jj has forgotten the workspace. A removal that fails (a dirty tree, a permission error, a
     failed forget) keeps `ws=`, and the next `refresh` retries. Once the checkout is removed, its
     path, and no other, is dropped from `trustedWorkspaces` of every harness's `trust_file`; a
     file that cannot be edited is a `warnings` line, not a failure, and is not retried. A
     sandboxed run's directory (step 4), its policy and GC root, goes with the checkout, and the
     checkout and its reviewer's directory are dropped likewise from the `trustedWorkspaces` of the
     project's agy profiles (`qm-<owner>-<repo>-agy`, `qm-<owner>-<repo>-review-agy`). What the run's
     own environment and its reviewer's ([§3]) keep of it are both removed, once when they are the same.
     A sandboxed run's jj workspace (`sandbox_checkout = "workspace"`) is removed as any
     workspace is, with no fetch: its commits are in the project's store already.
     The run module removes the checkout, when `refresh`, which closed the tab, asks it to.
     A **clone** ([ADR 0025]) is not forgotten, there is nothing to forget in the project: its
     commits are fetched into the project's checkout first. The clone is the worker's, so
     `refresh` never runs git or jj in it, nor with it as the working directory (its config could
     name an fsmonitor command or a signing program): it only collects the commits, for playpen a
     `git fetch` into the git directory it is given, with the clone as the path. Collect also says
     whose store the commits are in, the run's own or the project's, and only the first is fetched. Publishing fetches the clone's bookmarks into the `qm/<name>/`
     namespace (jj, which fetches from a remote alone: the clone's branches are collected into a
     throwaway bare repository, `.fetch/<owner>/<repo>/<name>` beside the publisher's, that borrows the project's objects, then `jj git remote add qm-<name>
     <that repository>`, `jj git fetch --remote qm-<name>`, a local
     bookmark `qm/<name>/<bookmark>` for each fetched bookmark whose name does not start with
     `qm/`, then `jj git remote remove`; git: `git fetch <ws> '+refs/heads/*:refs/heads/qm/<name>/*'
     '^refs/heads/qm/*'`), so fetch-back never nests `qm/` bookmarks and never touches a bookmark
     of the project's own. On removal, the record being closed, `refresh` fetches the clone's
     commits into the project's store, abandons those only the run keeps, removes every
     `qm/<name>/…` bookmark for that run (a git project: deletes its `refs/heads/qm/<name>/`
     branches, and does both in its publisher repository, when present), and deletes the
     directory. Only the run keeps a commit of `qm/<name>/…` that is no ancestor of an immutable
     commit (trunk among them), another bookmark (`origin`'s included, so an open PR's branch), a
     tag or a workspace's working copy, and has no descendant but such commits: what was
     published and merged, what the developer bookmarked or checked out, and what they built on,
     stay. So no rewritten or pre-publish version of the run is left visible. Every fetch of the
     run's commits, publishing's too, first abandons in the same way what an earlier one left.
     Only work the worker committed and bookmarked (git: put on a branch) is carried, and an
     abandoned commit is hidden, to be had by its id until the store is collected; uncommitted
     edits and unbookmarked commits go with the directory. A fetch, abandon or bookmark removal
     that fails keeps the clone and `ws=`, a skipped item the next `refresh` retries. `refresh` also sweeps any stale
     `qm/…` bookmarks (including nested ones) left in any project it meets when no live run of
     that name remains.
     The branch (`issue-<N>`, `<team>-<n>`, the task id or the item id) of a workspace or worktree is never deleted, merged or not: committed work stays
     recoverable. A clone's run is abandoned as above.
  9. A worker that can't finish moves its item to `WAITING` with its summary
     `question: …` (only a human can answer) or `stuck: …` (the work is beyond it). The
     claude agent reading the note escalates a `stuck:` item from a non-claude tier: it raises
     the tier to `complex-implementation` and queues a ▶ whose prompt asks the session agent
     to dispatch it `fresh` again, here, with an instruction naming the reused checkout. A
     human always starts that dispatch; nothing re-dispatches on its own. The worklog skill
     owns the rules ([ADR 0005]). `refresh` stays evidence-only: it infers "worker exited" and "stalled" from
     rex's state and never reads a worker's text.

Rex knows no agents, only the programs its panes run, so dispatch, like a session's spawn
(§9.1), composes opening a tab, starting the agent in its shell and prompting it.

**A project's devshell on another machine** ([§3], [ADR 0032]) is built ahead of its runs in a playpen there, by `worklog environment prepare
--machine <machine> <owner/repo>`. It serves every playpen on that machine, the default one and the named ones, so it takes no environment's name. When the
devshell of trunk's `flake.lock` is not there, or nix there does not take its store path, trunk's files are sent as an archive, which nix there evaluates and builds from, with no
limit of time; the archive is then removed. What it keeps is in `.playpen/closures/<owner>/<repo>` in `workspace_root`: the closure, by the
hash of the lock, as a launch reads it, and in `roots`, by that hash too, a GC root that belongs to no run, so no run's removal lets nix collect the devshell. The next
preparation of the project there removes the roots of other locks once its own is made. When trunk's `flake.lock` changed while it ran, it says
so and removes none. An interrupt stops the build and removes the archive. Refused are a machine that is this one or
is not configured, a project whose devshells are all flake references, and one that has no new run in a playpen there by its `pool` and `isolation`, unless an open run of it
is in one. Each change of trunk's `flake.lock` needs one preparation on each machine, which bosun's ticks start once work waits for it (*Upkeep*, below). With `[dispatch] fetch_trunk`
a preparation by hand fetches trunk first (`fresh`, above), as does that of a `vm` environment below; a fetch that fails is a warning on standard error.

**The volumes of a `container` environment** ([§3], [ADR 0037](adr/0037-a-container-is-a-kind-of-environment-that-playpen-supervises.md)) are made on the machine the runs are on, by `worklog environment prepare --machine <machine> <owner/repo>`, or, on this one,
by `worklog environment prepare <name> [<owner/repo>]`, which with no project prepares those that a `vm`'s would, below, and has no `--from-scratch`. The first form prepares all that the
project's runs may start from there, a playpen's devshell too when it accepts one.

- The **base** is the image `qm-container-base:…`, one for each `base`: nix there builds it, and `docker load` takes it. The name it was loaded with is dropped.
- A **volume**, `qm-container-…`, is one for each project, `flake.lock` at trunk and base. Docker fills it with the image's nix store, and trunk's devshell is entered in it once, in a
  container with no agent and no credential, on Docker's ordinary network. Trunk's files are sent as an archive, and removed. What the project's last volume has of the devshell is copied from it.
  It is ready once it is whole, which a file in `containers/`, in the directory the machine's runs are kept in (`.playpen` in `workspace_root` on another machine), says with what it can run. One that fails or is interrupted is removed, and one that a kill
  left is made again. The next preparation then removes the project's volumes of other locks, but one that a container has mounted. `docker volume rm` has a current one made again.
- Bosun's ticks remove the bases and the volumes that no run can use any more (*Upkeep*, below). With `[prepare] auto` off `docker image rm` and `docker volume rm` are yours to run.

**A run in a container** is made, collected, renewed and removed as one in a playpen on its machine: its checkout is a directory there, mounted at its own path, and its policy and tokens are beside it, out of the container. The policy
has a `container` table, with the image, `egress: open` and the volume at `/nix`, and grants, beside the checkout and the agent's own directories, one directory with the run's identity and
its launch script. That starts a nix daemon of the container's own, whose socket is in no volume, becomes the user the checkout belongs to, with no privilege, and
starts the harness in the devshell. That is evaluated once more, in the checkout, as the flake's files may have changed with no change of `flake.lock`, and used as prepared, which the pane says, when that fails or takes over 15 seconds. When the script cannot, or playpen's proxy does not answer, it starts no agent and says why, which the dispatch gives as its error.
playpen removes the container as the run's agent ends. Removing the run removes one that is left, then the checkout, and keeps the volume. A later stage starts a container of its own.

**The guests of a `vm` environment** ([§3], [ADR 0032]). What a run
starts from is made ahead, by `worklog environment prepare [--from-scratch] <name> [<owner/repo>]`, as it takes
minutes. With no project it prepares every one the config lists that names the environment, one's failure stopping
no other's, and names each owner's table (`<owner>/*`) that does too, and `[projects] environment` when it does, whose other projects it cannot list. A
project that does not name the environment is refused, as no run would use its template, unless an open run of
it was claimed there before the project moved ([§3]): that run's later agents still start from it. Such a
project is prepared only when it is named, as the wait's line does. It prints
a line for each thing made, found or deleted, with the time that making it took, its size on the disk and the image before it when it was made from that, and one for how long each phase took: asking the builder,
building the installer and the system, installing, copying the system, each boot, a clone, sending trunk, `nix develop`, with what the guest's network received meanwhile, and collecting
what is no longer used, with what that received too. It makes nothing that is there already, and removes what it
half made when it fails or is interrupted, and what one that was killed left, the links that keep an
installer image and a system in the nix store included; of these, one that cannot be deleted is told of and left. A project with no checkout or no `flake.lock` is refused before
the base is built. It has three kinds of machine, all in Tart's local list:

- The **base**, `qm-vm-base-…`, one for each `base`, key and `disk_gb`, and for each way the worklog has
  had of installing one: nix builds devbox's installer image with the public key in it, and the system of the
  whole configuration ([§3]). This is a base from scratch; one is otherwise made from the base before it (below). An empty machine booted with the image attached installs devbox's small system and
  powers off. It is booted, sent the whole system (`nix copy`, as root, whom only the installer's system lets in), and set to
  boot it from then on (`switch-to-configuration boot`). It is then booted again, and one that does not answer over
  ssh, booted another system, has a sudo that asks its user for a password, or has an sshd that takes passwords, is not kept, and the error says which.
  That sshd is asked (`sshd -T -C`) what holds for `ssh_user`, for root and for an account of no name in particular (`nobody`), connecting as the worklog does, so
  its `Match` blocks count. One that takes passwords only for another account, or from or to another address, is not caught.
  From one that is fit, the installer's system is removed, as it lets root in and takes passwords: its generation, its entry in the boot menu, and
  `/etc/nixos/configuration.nix`, which a `nixos-rebuild` with no flake would build. What nothing uses any more is then collected from its store.
  When the flake does not provide the installer or the system, the error says that `base` must name a guest made with this quartermaster's `lib.mkGuest` ([§3]).
  Before the build, the builder is asked to build one line, and one that does not within a minute fails the preparation: nix would wait on a stopped one for ten.
  Nix is then asked what `base` names (`nix flake metadata`), and one with no revision or hash is warned of.
- A **template**, `qm-vm-template-…`, one for each project, base and hash of the `flake.lock` at the trunk of
  its main checkout (the hash playpen's devshell cache uses): a clone of the base, sent that trunk by a `git
  push` over ssh, in which `nix develop` ran once (with `--no-pure-eval` for a project with `devenv = true`, [§3]), then stopped. The devshell is entered as a nix profile, `~/devshell`, outside
  the clone, so a garbage collection in the template or a guest keeps it. The programs on its `PATH` are listed there and then, and
  kept in `vm/programs/` ([§3]); a template made before they were is made again. It holds no agent and no credential, and
  shares no directory with the host. Once trunk has another `flake.lock` and the project a template for it, a preparation by hand, or with `[prepare] auto` off the end
  of a guest, deletes the old template, unless a guest is cloned from it; until then it is kept, as the new one is made from it. So is, and is named, one of another base
  whose disk, key, `ssh_user` or way of installing differs, as another environment may use it and could not make its next from the new one. Trunk is read again for that, as
  it may have moved while the template was made: the preparation says so, and the one made for the older lock goes once there is one for the newer. A guest that is gone is stopped
  even when its project's trunk can no longer be read: the old templates are then left to the next preparation. One of another base but the same `flake.lock` is kept
  and named, as another environment may use it; so is an old base, which with `[prepare] auto` off is yours to `tart delete`.
- A run's **guest**, `qm-vm-run-…`, a clone of its project's template, started with no window, which
  answers over ssh in seconds. One that does not within two minutes is deleted, and the error names it.
  Guests share their base's keys, so the one that answers must also have the MAC address Tart gave the
  clone (`tart get`): another at the same address is not taken for it. A guest given up on is deleted
  only once its `tart run` has ended; one that does not end within a minute is kept, and the error names it.
  A run has one guest at most: one left by a worklog that was killed before the run was claimed is deleted, with the
  checkout made on the host (told by `.<name>.making` beside it), before the run gets another, or by a `refresh` (*Sweep*, below). With no template ready it is refused, naming the command to run: nothing is built inline.
  The run waits for it ([§3]).

**An image is made from the one before it**, a base or a template, so that a preparation transfers what changed:

- A new **base** is a clone of the last base made with the same `disk_gb`, key, `ssh_user` and way of installing, whatever its `base`. It is
  sent the new system, of which only the paths it lacks go over (`nix copy` as `ssh_user`, received by a `nix-daemon` under `sudo`, as root is let in no more),
  and from there is treated as one just installed: switched, booted, checked and collected. No installer is built or run.
- A new **template** is a clone of the project's last one, of any base of that kind. When its system is not the new base's, it is switched to that as a base is, with the same checks; when the host can no longer
  build the very system the base has, the template is made from the base instead, and the preparation says why. The project's clone is removed and trunk sent
  anew, `nix develop` runs, the older generations of `~/devshell` are deleted and the store is collected. That takes the flake's inputs too, which no
  profile holds, so the devshell is then entered once more, evaluated with no cache, which brings them back for the guests.
- So each holds one generation of its system, one devshell, and no path that only an older one needed. **Reset** in every base and template, as the last thing: the journal, `/tmp`, `/var/tmp` and the
  machine id, which is emptied so that each clone makes its own as it boots. Files that cannot be deleted, or a trim that is refused, do not fail the preparation, which says so. **Carried on** from one to the next: the ssh host keys, the rest of `/var` (users' ids, network leases) and, in a template, the user's
  home outside the clone (nix's caches, what a shell hook wrote there). It holds no path built only on the way to a devshell, which one from scratch may.
- After ten such steps in a row the next base is installed, or the next template made from its base. The guest trims its disk after the collection, but whether the Mac gets that space back was not measured: the size printed for each image tells.
- `--from-scratch` makes the base with the installer and the templates from that base, whatever is there: an image of the same name is replaced, at once, when the new one is whole
  (`tart clone --overwrite`). A step that rests on the image before, and fails, is an error that names both that image and this flag; nothing falls back to it by itself.
  Sending trunk and entering its devshell are the project's, so their failures name neither.
- A new base has another name, so a project needs a new template, made cheaply from its last: a template's name always says the system it holds.
- What makes an image fit to start from is kept in `vm/images/` under the state directory. One that an earlier worklog made has no entry; it gets one when a preparation finds its base current, and is no start before that. Each newly made image's record carries a sequence number, and the "last" image is the one with the highest sequence number; unnumbered records (adopted, or written by an earlier worklog) rank below every numbered one and are ordered among themselves by file modification time.

A base or a template is made as `qm-vm-new-…` and cloned to its name once whole, so the image it is made from is never changed. No machine whose name
does not start with `qm-vm-` is ever changed, stopped or deleted, and Tart is told not to free
space by deleting its cached images. ssh reads none of the developer's
configuration, offers the environment's key alone and does not check the guest's host key. The locks
and `tart run`'s logs are also under `vm/` in the worklog's state directory.

**Upkeep** ([ADR 0036]). `worklog environment tend` does what `worklog environment prepare` does, with nobody asking. Each of bosun's ticks calls it
([bosun.md](bosun.md#images)), and it waits for no preparation, nor for the removal of what containers start from. Given what work waits for and bosun's projects, as JSON, it answers what of it is ready, what
is not and why, and what was removed. With `[prepare] auto` off it answers `{"off":true}` and does nothing.

- **What it prepares.** What work waits for, and nothing before some does: the template of a project whose environment is a `vm` on this
  machine, after its base when that is missing too, the volume of one whose environment is a `container` here, or what its runs start from on another machine. It is for the `flake.lock` at trunk as the project's main
  checkout last fetched it, which is what a run starts from.
- **How.** It starts `worklog environment prepare --auto`, a process of its own that makes one image and wakes bosun as it ends (`[bosun] wake`). At most one
  preparation runs on each machine at once, those by hand counted: one by hand waits for the one that runs, and says so (with `auto` off, only one of the same image waits, as nothing else prepares). One that a tick started is given up on after six hours.
- **A failure**, or a preparation that was killed, is tried again after twice bosun's `[backoff]` base, then twice as long after each, up to its
  most. Another base or `flake.lock` makes another image, which is tried at once.
- **An outdated template starts no run**: one of another `flake.lock` than trunk's, or of another base than the environment's. The work is refused as with none ([§3]), which is
  what has the new one made, and starts on the first tick after that. The project's outdated template stays meanwhile, though no work may come for a
  long time (*What it removes*). A guest already cloned from it goes on.
- **What it removes.** A base that no `vm` environment has, nor makes its next one from while that is not there, and a template whose project no longer works in one here, with no open run claimed there,
  or whose project has its current one made. While that is not made, the last template made for the project is kept, however old, as is the one the next is made from, and the time of those before it goes on. Each goes once it has been so for `keep_unused`, unless a guest is cloned from it. When it cannot tell, as with an environment whose
  table is not complete, or `projects.root` or an entry of it that does not read, as a dangling link, it removes nothing, and says why at each tick: such an entry is named, to be mounted or, when stale, removed. It knows its own images by the whole form of their names, and touches no other.
- **What it removes of containers**, on this machine, once something was prepared for one here, and on every other that declares `container`. A base, when no `container` environment's `base` gives its name; its disk is freed, as
  the name it was loaded with goes too, which one of an earlier version may have still. A volume, unless it is the current one, for trunk's `flake.lock` and the environment's `base`, of a project whose new runs go to a container on that machine or that has an open run claimed in that
  environment. While the current one is not made, the project's last one made is kept too, as the next is filled from it. Each goes, a volume with its record, once it has been so for `keep_unused`, and none that a container uses, running or not, though its time goes on. A tick's looks at one machine end after five minutes. Nothing is removed while a preparation runs on
  that machine, and none starts during a removal: one by hand waits for it, and says so. As a whole nix store takes minutes to remove, that is done by `worklog environment remove-unused [<machine>]`, a process of its own that the tick
  starts and that is not for use by hand. It looks again just before each thing, and leaves what is of use again. It starts on nothing more after ten minutes, and gives up on one thing after ten, which is tried again only after a while, spaced out as a preparation that failed. It wakes bosun when something went, and the next tick tells what did, or did not and why, and starts another for what is left. Meanwhile the ticks ask that machine nothing about what is unused. When it cannot tell, as with a project there whose trunk has no `flake.lock`, or an entry of `projects.root` that does not read, as above, it removes nothing on that machine and says so. A machine that is not reachable is left alone, and its times go on. Only what has the whole form of
  the worklog's names is touched, and of volumes only those with its label.

What runs, what failed, what a removal did and since when an image or a volume is unused, for each machine, are files under `upkeep/` in the worklog's state directory, as are the logs of the preparations and the removals, `upkeep/logs/`.

**A run in a guest.** The run's checkout on the host is made as a sandboxed run's is (step 3), and stays
there: its tab opens in it, its record names it, and its reviewer reads it. No agent works in it. The
agent's own checkout is the guest's `~/project`:

1. The guest is started. It is a new one, unless a run that goes on has one: then that one, started
   again from its own disk if it was found stopped, as after a restart of the host, with the checkout as the worker left it. A guest
   that is there and does not answer is an error, and is kept, as it holds the run's only copy of its work. So is one
   whose checkout on the host is gone: that is made again, and the agent goes to the guest.
2. A new guest's checkout is brought to the host checkout's commit: what the template's clone lacks goes as a
   git bundle over ssh, with the branches, `origin`'s url without any user or password in it and, for a jj checkout, a colocated jj. The project's
   devshell at that commit is then entered once, evaluated as the template's was. A rework's first implementation, which the second reads, goes
   as files with no write permission, `~/read-only/0-<name>`, and the prompt names it there.
3. The files the stage gives its agent, and what the worklog keeps of the developer's as playpen's runs have it
   (git and jj identity with signing off, the harness's settings, `~/.claude/CLAUDE.md` and
   `~/.claude/skills`), go over ssh's standard input. A new guest's `~/.claude.json` is seeded there too, with
   onboarding done and the absolute path of its checkout trusted, so claude starts without stopping at its
   folder-trust dialog (the machine is made for the run and holds one project); a guest that is reused keeps its own.
4. Both tokens are minted by the account's minters, on the host, for the hosts that playpen's routes name, and written to
   `~/run/tokens`, which the guest's user alone can read. They are in no command line and in nothing typed.
   **Nothing renews one in a guest**: an agent that outlives its GitHub token works on without it.
5. The tab's line is `ssh … -t <user>@<address> run/launch` and the harness's arguments. `run/launch` reads the tokens
   into its environment, writes its process's id to `~/run/pid`, which the harness then has, deletes their file, and only then starts the harness in the project's devshell.
   It refuses to start without them, so a second start, as after a session that could not be resumed, has them minted again.

Rex sees `ssh` in the pane's foreground, and the agent by the status its harness reports through the terminal,
as it sees one under playpen. A dispatch that fails after its guest was started deletes the guest and the checkout it made,
and leaves the record unclaimed; a later stage that fails leaves a guest that was there, and puts back the report it set aside.

*Collect* starts a stopped guest and asks it three things, each a command run there over ssh whose output is capped in bytes: the names of
its branches (`git for-each-ref`), a bundle of them written to standard output (`git bundle create -`, without the history before the
run's fork point, unless a branch is older than that), and
the report (`cat`, once the shell found it to be a regular file with no symlink on the way). All of it is the
worker's to forge, git and the shell of the guest included, so it is only ever parsed: the bundle by a `git fetch` into the
publisher's bare repository, which takes objects and refs and no configuration, the report as every report
is. What a guest's command says of its failure is not repeated, only its status. A guest has 20 seconds to answer a collection, not an
agent's two minutes, as `refresh` asks each run in turn: one still starting then goes on, and the next `refresh` asks it again.
`worklog reports` starts none: the report in a stopped guest is `refresh`'s to find, and `refresh` starts none that *Rest* stopped
once its report was read, below. The review ([ADR 0032]) then
has the collected commits brought to the host checkout, by a git told to run no filter for them, and starts no guest.

*Rest*, at each `refresh` of an `IN_REVIEW` or `WAITING` record that has no agent's tab any more: a guest that is up is stopped, once what it wrote
is on its disk (`sync`), which gives its memory back. A later agent, or a collection, starts it again. It is left up while the last harness
started there still runs (`~/run/pid`), or the tokens of one about to start are there. One that does not answer is left up too, with a
warning at each `refresh`. A launch holds a lock of its own on the guest, not the run lock, from before it looks for it until its agent has
started and its record is claimed, or it is given up on, and a collection holds the guest's own lock until its command has ended. *Rest* waits for neither: it leaves a guest
so held to the next `refresh`, so neither a dispatch nor a collection has its guest stopped under it. A second launch into the same guest
waits for the first to let go. It then looks for an agent as *Rest* does, and is refused, before it changes anything in the guest, when
the first left one there or its tokens: the tabs were closed, and the record read, before the wait. It goes on when the first was given up on.

A `WAITING` run's guest is stopped in every phase, once its record has no `pane` or the rex of its machine no longer lists it; `refresh` closes no such tab, as you may
answer the agent there. In a phase whose report is read again (`question`, `stuck`, `stalled`, `exited`, `refused-report`), it is stopped
only by a `refresh` that found the tab gone, then read the report while no agent was in the guest, and had nothing of it to write. A report that
could not be read or checked keeps it up, as does one refused for a reason that is not on the record, which each `refresh` then says. So does a pane on another machine that does not answer. The guest is then marked, under the environment's state directory, and a later `refresh` of the `WAITING` record neither starts it nor
reads its report: it lists the run as skipped, naming `worklog publish <id>`, which reads the report again, as when a check that refused it has changed. A dispatch, a later stage, `worklog publish` or another collection removes the mark before it starts the guest. A guest stopped
by anything else, as a restart of the host, has none, so it is started and its report read.

*Remove*, once the run is settled and its commits are in the project, stops and deletes the guest, then the
templates that only it kept. One that no longer answers keeps its run from being settled, and is named at each `refresh`: stop and
`tart delete` it, and the run is cleaned up without it. A guest that cannot be deleted is reported with the command to use, and *Sweep*
tries again, unless it could not be marked for that, which the report says. A run whose project has moved from a `vm` to another environment is dispatched there with its commits: they are
brought to the host checkout first, and the guest is deleted after the claim, with a warning that what was not
committed there is gone. The other way round, a
run whose checkout is there from another environment is refused, as its work would stay behind: settle it, or
move the checkout away.

*Sweep*, at each `refresh`, stops and deletes each `qm-vm-run-…` that no record accounts for and that is marked disposable, under the
environment's state directory. A guest is marked as it is made, until its record is claimed, so one left by a worklog killed before the claim
is; so is one whose launch was given up on, or that *Remove* could not delete. Any other guest is kept, and is yours to `tart delete`: its record may have been reopened, which
drops its `ws`, or be another vault's, and the guest may hold the only copy of the run's work. A mark that cannot be removed at the claim is a warning of the dispatch. A record, whatever its state, accounts for the guests of its `ws` and its `spare_ws`, and
of the checkout that a rework of either makes, which it does not name until the rework's agent has started. That guest's mark is gone by then: when the worklog is killed
before the record names the checkout, the run's next rework replaces the guest, and with no other rework it stays, perhaps running, for you to delete. A guest's name holds
only a hash of its project and checkout, so the names that the records' guests have are compared, and none is read. A guest whose launch,
or collection, holds its lock is left to the next `refresh`; under those locks the records and the mark are read again, so one claimed meanwhile
keeps its guest. While a record cannot be read, no guest is deleted. Each guest deleted is a `warnings` line, as is a
failure, which the next `refresh` tries again. With no guest marked, Tart is not asked; the `vm` environments share one state directory, which is swept once. The templates that only such a guest kept go with the next preparation of
their project, or the end of its next guest. The checkout that the killed dispatch left on the host stays for the next one to replace.

### 9.3 `claim`

Work started by hand, with no dispatch, takes the lock a dispatch takes, or a dispatch of the same
ticket (bosun's, a ▶) would start a second worker on it. Input: `{ref | item, repo?, summary?, date?}`,
with exactly one of `ref` and `item`. In one engine mutation `claim` finds the record by its ref or
id, creates it when a ref has none (kind `issue`, `TODO`, titled from the tracker; a Linear ref
needs `repo`, and a Jira ref takes that of the project that tracks it), and claims it as a dispatch does (`Tx.Claim`, §9.2 step 4): it is `IN_PROGRESS` with
`summary` (`claimed by hand` when absent), and a batch's members move with it. It sets no `pane`,
`ws`, `model` or `harness`: nobody's tab is recorded. A record that is `IN_PROGRESS`, `DONE` or
`DROPPED` is refused with the text of a refused dispatch (`vocab.Refused`), and a member of a batch
that someone else claimed refuses the batch; nothing is written. A later dispatch of the record is
refused as claimed, and so is bosun's.

`refresh` leaves a claimed record as it is: an `IN_PROGRESS` record with no `pane` and no `ws` has
no worker for it to see exit, so only GitHub's evidence (its PR merged, its issue closed) moves it.
Releasing a claim is `item_transition`'s.

### 9.4 Decisions

`internal/decision` puts a **decision**, one fixed question with fixed options, to a cheap model and
returns an option or nothing ([ADR 0030]). It is given the decision (a name, a question, 2 to 255
options with their descriptions, a threshold) and the input text it is about, and returns the option
chosen, its probability and the backend, or no answer with a cause and a reason of one line. It holds
no decision of its own: the run module asks two, *worth reworking* and *nothing new* (§9.2), each
only when its threshold is set (§3).

| Cause | No answer because |
|---|---|
| `off` | no `[decisions] backend` is set; nothing is run, sent or written |
| `capped` | the cap is reached, or the call may cost more than is left of it |
| `unsure` | the likeliest option is under the decision's threshold |
| `failed` | anything else: a bad decision, a command that fails, an HTTP error, the timeout, a malformed reply, a state file that cannot be read |

**The input and the reply are hostile.** A reply counts only when it gives every option of the
decision, and no other, a probability from 0 to 1, these sum to 1 (within 0.05, as they are rounded),
and it chooses the likeliest; the probability returned is the chosen option's own, not the reply's
`confidence`. At most 1 MiB of a reply is read. A reason holds no text of the input, of a reply or of
a command's output. The input goes to the backend as it is: that none of it is a private tracker's or a Jira ticket's text
([ADR 0030], [ADR 0034]) is up to whoever asks.

**`gemini`** sends one `choice` question to the
[Decisions API](https://aistudio.google.com/api-reference/decisions/create-decision). The key
command runs once per call, once the cap has let the call through; the key goes in the request's
`x-goog-api-key` header and nowhere else, and a redirect is not followed.

**`claude`** runs the configured command with `-p`, `--restricted`, `--model`, `--tools ""`,
`--strict-mcp-config` and `--disallowedTools "mcp__*"` (Claude Code's built-in MCP server is not one
the former skips), `--no-session-persistence`, `--output-format json`, a `--json-schema` of the reply
and the question as `--system-prompt`, in a new empty directory that is removed afterwards. The input
is on stdin only, after a line of its own, so it cannot open with a `/` command, and with a space
after each `@`, as Claude Code would read the file an `@path` names. The variables that could bill
the call by the token instead of the subscription, every `ANTHROPIC_*` but `ANTHROPIC_BASE_URL` and
every `CLAUDE_CODE_USE_*`, are taken out of its environment. `--restricted` ignores user, project and
local settings files, so an `apiKeyHelper` or API key there does not bill by the token; managed
settings and `--settings` in `command` still apply. A `claude` too old to know `--restricted` fails
like any other command error and gives no answer.

**The caps** are counted in `decisions.json` in the worklog's state directory
(`$XDG_STATE_HOME`, else `~/.local/state`, then `quartermaster/worklog`): the month and what was
spent in it, in billionths of a dollar, and the day and its calls, both in UTC. Processes share it:
each change is made under a lock (`decisions.json.lock`), never held during a call, and replaces the
file whole.

- A call is counted before it is made. A one-shot counts as one, however it ends. For the API, the
  most the call may cost is counted: a token is at least a byte, so that is the request's length in
  bytes, and 1024 for the API's own formatting, at the configured price. A call that may cost more
  than is left is not made, so the last of a month's cap may go unused.
- The API's `usage.total_input_tokens` then replaces that amount. An HTTP 4xx or 5xx is
  [not billed](https://aistudio.google.com/docs/billing) and takes it back. When no usage came back
  (a timeout, a lost connection, a malformed reply) the call may have been billed, and the whole
  amount stays: calls that keep failing reach the cap.
- A new month or day starts from zero. The count never goes back to an earlier one, so a clock behind
  the file's keeps counting in the file's period. After a call made while the clock was far ahead,
  the count starts over only once that date is past, or when the developer removes the file.
- A file that cannot be read or is not such a count is no answer, never a count of zero; the
  developer repairs or removes it. No file yet is zero.

`worklog decisions [--config <file>]` prints the backend, this month's spend and today's calls, each
with its cap, also when nothing is configured. It asks nothing and writes nothing, and exits 1 when
the count cannot be read. It is a CLI command only, not a tool.

## 10. Packaging

The flake exports:

| Output | Content |
|---|---|
| `packages.<system>.worklog` (default) | the static `worklog` binary (`CGO_ENABLED=0`) |
| `packages.<system>.bosun` | the `bosun` binary, the suite's second tool ([`bosun.md`](bosun.md), [ADR 0015](adr/0015-bosun-dispatches-and-merges-on-a-timer.md)) |
| `packages.<system>.skills` | a Claude plugin directory holding `skills/worklog`, `skills/worktree-build-cache` and `skills/mass-implement` ([ADR 0010]), for `programs.agentSkills.plugins` or `programs.claude-code.plugins` |
| `homeManagerModules.default` | `programs.quartermaster.worklog` ([§10.1]) and `programs.quartermaster.bosun` ([`bosun.md`](bosun.md)) |
| `overlays.default` | `worklog` and `bosun` |
| `lib.mkContainer` | makes the image of a `container` environment ([§3]) |
| `lib.mkGuest` | makes the NixOS configuration of a `vm` environment's guest ([§3]) |
| `checks` | the package build with its tests, the skill bundle against its manifest, the module evaluated on home-manager, and the example guest evaluated, not built, with the installer the worklog builds, the variables it sets, and the root login and sudo it needs of the system that installs; with that of the public key set, that the guest lets the key in, refuses passwords and has jj; and the example image of a container evaluated, not built |

Systems: `x86_64-linux`, `aarch64-linux`, `aarch64-darwin`, as in toolbox. The dev shell
and the package's Go come from toolbox.

### 10.1 home-manager module

```nix
programs.quartermaster.worklog = {
  enable = true;
  package = …;                 # default: this flake's
  settings = { vault.repo = "…"; projects.root = "…"; };   # → quartermaster/worklog.toml
};
```

The module installs the package and writes `~/.config/quartermaster/worklog.toml`. It does
not install the skill or register MCP servers, because each user's setup does those in its
own way; the README shows the snippets for `programs.agentSkills`,
`programs.claude-code` and oh-my-pi.

## 11. Failure modes

| Failure | Effect | Handling |
|---|---|---|
| Worker crashes | Item stays 🔄 | `refresh` asks rex for a `fresh` dispatch's recorded pane (a record with `ws`). Gone, or nothing but its shell runs in it, with no transition recorded: move to `WAITING` with "worker exited", which `attention` and *Waiting on you* list, or, for a sandboxed run that left a report failing a check, `stalled: report skipped: <why>; worker exited: …`. A sandboxed run's report is read again either way, and applied once it passes, except in a guest that was stopped after its report was read (*Rest*, [§9.2]). Never to `DONE`. A session's pane, recorded by a send with no `ws=`, is the user's agent, not the item's worker: its leaving moves nothing ([§9.1]). |
| Worker stops without moving its item | Item stays 🔄 `IN_PROGRESS` | `refresh` reads a `fresh` dispatch's pane (a record with `ws`): its agent `idle` or `done` and still bearing the name the dispatch gave it, with the item `IN_PROGRESS` and no other transition: move to `WAITING` with `stalled: worker idle in pane <pane>`, or, for a sandboxed run that left a report failing a check, `stalled: report skipped: <why>; worker idle in pane <pane>`; a sandboxed run's report is still read either way, and applied once it passes ([§9.2]); `attention` lists it. A working or renamed agent, and a session's pane, move nothing. |
| Closing a finished `fresh` dispatch's tab fails | Tab stays, `pane=` stays | `refresh` reports the failure as a skipped item and carries on; the next `refresh` retries. A tab already gone counts as closed ([§9.2]). |
| Removing a finished `fresh` dispatch's checkout fails (dirty git tree, permission error, failed forget) | Checkout stays, `ws=` stays | `refresh` reports the failure as a skipped item and carries on; the next `refresh` retries. It never forces a removal. A checkout already gone counts as removed, and a stale jj workspace is not a failure: its edits are snapshotted first ([§9.2]). |
| `fresh` dispatch again while the previous worker runs | Two agents would write in one checkout | Refused, "its worker is still running", while the record's agent is `working` or `blocked`; nothing is created and the item stays. Dispatch again once it is `idle` or `done` ([§9.2]). |
| A triage record's issue leaves triage in a project the config does not name | The record would stay `TODO` and keep bosun from starting the issue | `refresh` reads the issue of every open triage record it did not list and closes the record ([§6]). bosun says of a ready issue with a `TODO` triage record that it was not closed. |
| Worker can't finish | Item moves to `WAITING`, `question: …` or `stuck: …` | `question:` goes to the developer. `stuck:` from a non-claude tier is escalated once to `complex-implementation`, re-dispatched by a human; `stuck:` at a claude tier goes to the developer ([§9.2]). |
| Process dies holding the lock | — | The OS frees an `flock` with the descriptor. |
| Obsidian writes mid-mutation | Lost edit | Hash check and retry ([§7]); jj history for the narrow window left. |
| The signing agent refuses or cannot be reached while publishing | Nothing is pushed, the record stays awaiting publication | The publish is held: `refresh` writes `publish held: …` on the record once, reports it in `held` and as a skipped item, and the next one tries again. Held longer than `[refresh] held_after`, it waits on the developer ([§9.2]). |
| The signing agent refuses or cannot be reached while the engine commits the vault | The mutation fails and the files are put back; nothing is claimed or dispatched | A lost connection is tried once more ([§7]). `signing.behavior = "drop"` on the vault repository leaves its commits unsigned ([bosun](bosun.md)). |
| A sandboxed run's devshells hold no `jj` (a jj project) or `git` (a git project, a clone) | The worker could not commit | The dispatch fails before anything is launched, naming the tool: mark a `[sandbox_devshell]` entry that holds it `always` ([§3], [§9.2]). |
| Workspace for a ref already exists | `add` fails | Reuse it if it is the ref's; otherwise fail with its path. `git worktree prune` before a git add. |
| Unparseable note (hand edit broke a structure) | — | Mutating tools refuse, naming the unit and line; `day_read` returns what it could parse plus the errors. Never rewrite what failed to parse. |
| rex not found or not answering, label ambiguous or missing, or no checkout to open a project's workspace at | Send fails | Fail with the reason; the item stays **to send**. |
| Reply to a sent item | `refresh` marks it **acked** with the reply's links | `refresh` reads the reply from the pane the record's `pane` holds, once its agent is `idle` or `done`. An item that records no pane, such as one sent before sends recorded them, is skipped with why ([§9.1]). |
| Another prompt sent to the same pane | Its reply's links credited to the earlier item | A reply runs from the line after its item's full closing-line prefix, up to the next closing line for any work item or ref; a mention of `work item ^<id>` in reply prose matches neither. A later prompt's own body, before its closing line, still counts as the earlier reply: a prompt cannot open with a marker, since a slash command must come first ([#90](https://github.com/firefly-engineering/quartermaster/issues/90)). |

## 12. Open questions

- ~~Should `refresh` run automatically at the start of each mutating tool, or only on demand?~~
  Settled: on demand only ([ADR 0008]).
  [#14](https://github.com/firefly-engineering/quartermaster/issues/14)
- ~~Is a `## Log` section worth its noise, given that jj history already keeps the timeline?~~
  Settled: no. The note has no *Log* and there is no `log_event`; the jj history is the
  timeline, and Parts and item summaries carry what the note needs.
  [#15](https://github.com/firefly-engineering/quartermaster/issues/15)

## Appendix A. The old layout (history)

Notes before the cutover to records ([ADR 0001], [ADR 0021]) kept every open work item in the day's
note. Nothing writes this layout any more: it is documented because `day_read` with a `date`, `day_open`
(for its objectives) and `worklog migrate` (§4.7) still read it, and the parser reads every unit below
by source range. A journal (§4.1) holds the status line, the objectives and the Parts only.

| Unit | Located by |
|---|---|
| Next | the ordered list under `## Next` |
| Project section | `## <icon> <owner/repo>`, holding the day's Parts, then `### <icon> What remains` |
| Bucket | `#### <icon> <bucket name>` under *What remains*; the name is one of the fixed buckets, in this order: *Decisions for you*, *Triage*, *Your actions*, *Agent queue*, *Sent to other repos*, *Outside input: chase*, *Waiting* |
| Work item | a `#####` heading under a bucket, never under a Part, whose paragraph ends with `^<item-id>`; or a list item carrying `^<item-id>` |
| Dispatch marker | an HTML comment `<!-- qm pane=<id> ws=<path> -->` before a work item's `^<item-id>`: the pane its prompt was last sent to, and a `fresh` dispatch's workspace. `migrate` keeps them as a record's `pane` and `ws` |
| Prompt block | a `qm-prompt` (or `herdr-prompt`) fence inside a `> [!prompt]-` callout, as a record's body holds (§4.5) |
| Manual action | a task list item `- [ ]` / `- [x]`, or an ordered one `1. [ ]` in *Next*; a ticked box is `DONE`, an unticked one `TODO` |
| Carry-over | the table under `## Carry-over`: the previous note's open rows, each with a verdict (keep, defer or drop) |
| Rituals | the list under `## Rituals`: one work item per due ritual, `ritual-<name>` |
| Bosun | the list under `## Bosun`: one work item per event of a tick that belongs to no project, `bosun-<kind>` |
| Process | the list under `## Process` |

A work item's state is its leading icon (§4.2). A bucket, *What remains* or project heading's
icon was derived, never written: ✅ when every item under it is `DONE` or `DROPPED`, otherwise
⏳ if anything waits, else 🔄 if anything is in progress or already finished, else 🔍 if anything is in
review, else ⬜; `—` over nothing.

A work item's ref is the link opening its title, before the title text: `[<repo>#N](<url>): <title>`,
read as `owner/repo#N` from its GitHub issue or PR URL, as `<workspace>/<TEAM>-<N>` from its Linear
issue URL (`https://linear.app/<workspace>/issue/<TEAM>-<N>`, with an optional trailing slug), as
`jira:<site>/<KEY>-<N>` from its Jira URL (`https://<site>.atlassian.net/browse/<KEY>-<N>`), or as
`owner/repo` and a task id from a beadwork link, `beadwork:<owner>/<repo>/<task>`. The parser reads
only the URL, so a bare `[#N]` still parses. A list item writes its cost, route and tier on its line,
`` <title> · <cost> · Route: `<route>` · Tier: `<tier>` ``, then its sent status and summary, read from
the end: the tier is the code span ending it, after ` · Tier: `, the route the code span ending what
is left, after ` · Route: `, and the cost what lies between the first ` · ` and those. A `#####` item
ends its body, before its ▶ button, with the sentences `` Cost: <cost>. Route: `<route>`. Tier: `<tier>`. ``,
read from the end the same way. Each is absent when the item has none. A `#####` item with a prompt
ends its paragraph with the button that sends it, `[▶ <label>](…)`, or the label in italics on a vault
with no Shell commands setup, and its `^<item-id>` after it.

An item of *Sent to other repos* has `→ <owner/repo>, **to send**` (or **sent**, **acked**, **done**)
after its title: the sent status a `send` record derives now (§4.5). The *Rituals* and *Bosun* lists are
the list form of a work item whose items belong to no project and are not carried over.

Item and anchor ids are lowercase letters, digits and `-`, unique within a note. A section the note
lacks parses as absent, and a checkbox in any section is a manual action.

[ADR 0001]: adr/0001-the-worklog-note-is-the-canonical-format.md
[ADR 0002]: adr/0002-structural-patching-by-source-range.md
[ADR 0003]: adr/0003-no-daemon-reconcile-on-read.md
[ADR 0004]: adr/0004-dispatch-isolates-in-a-jj-workspace.md
[ADR 0005]: adr/0005-the-skill-is-the-single-source-of-workflow-rules.md
[ADR 0006]: adr/0006-mutations-lock-check-rename-commit.md
[ADR 0007]: adr/0007-refs-are-owner-repo-number.md
[ADR 0008]: adr/0008-mutating-tools-do-not-refresh.md
[ADR 0010]: adr/0010-a-suite-member-may-be-skill-only.md
[ADR 0011]: adr/0011-a-work-items-tier-routes-it-to-a-harness.md
[ADR 0020]: adr/0020-harnesses-are-configured-agents-and-accounts-are-paced.md
[ADR 0012]: adr/0012-rex-is-a-second-multiplexer.md
[ADR 0013]: adr/0013-linear-is-a-second-tracker.md
[ADR 0014]: adr/0014-attention-is-read-from-rex.md
[ADR 0018]: adr/0018-attention-reads-triage-and-events-from-the-note.md
[ADR 0017]: adr/0017-a-project-may-have-a-private-tracker.md
[ADR 0019]: adr/0019-rituals-keep-agents-unblocked.md
[ADR 0021]: adr/0021-work-items-are-records-and-the-day-is-a-journal.md
[ADR 0022]: adr/0022-the-dashboard-says-what-to-do-next.md
[ADR 0023]: adr/0023-bosun-dispatches-a-group-of-related-issues-as-one-batch.md
[ADR 0024]: adr/0024-a-tier-names-its-weakest-model-and-dispatch-picks-the-channel-with-headroom.md
[ADR 0025]: adr/0025-a-fresh-dispatch-can-run-inside-a-playpen-sandbox-and-publishing-stays-outside.md
[ADR 0027]: adr/0027-bosun-triages-new-issues-and-decides-in-code-who-filed-them.md
[ADR 0030]: adr/0030-discrete-decisions-may-be-put-to-a-cheap-model-under-a-budget.md
[ADR 0031]: adr/0031-a-surface-shows-one-view-model-and-invokes-verbs.md
[ADR 0032]: adr/0032-a-run-works-in-an-environment-and-playpen-is-one-kind.md
[ADR 0033]: adr/0033-a-run-goes-to-a-machine-matched-by-capabilities.md
[ADR 0034]: adr/0034-jira-is-a-tracker-and-a-ticket-stays-in-its-project.md
[ADR 0035]: adr/0035-trunk-is-fetched-where-it-is-used-when-the-developer-asks.md
[ADR 0036]: adr/0036-bosun-prepares-what-runs-start-from-and-prunes-it.md
[ADR 0028]: adr/0028-a-runs-phase-is-stored-on-its-record-and-one-module-owns-it.md
[§3]: #3-configuration
[§4]: #4-records-and-the-journal
[§4.1]: #41-the-journals-units
[§4.2]: #42-states
[§4.3]: #43-transitions
[§4.4]: #44-manual-actions
[§4.5]: #45-records
[§6]: #6-mcp-tools
[§4.6]: #46-the-dashboard
[§4.7]: #47-the-journal-and-worklog-migrate
[§7]: #7-concurrency-and-persistence
[§8]: #8-mcp-prompts
[§9]: #9-sending-and-dispatch
[§9.1]: #91-worklog-send--buttons
[§9.2]: #92-task_dispatch
[§9.3]: #93-claim
[§9.4]: #94-decisions
[§10]: #10-packaging
[§10.1]: #101-home-manager-module
[§11]: #11-failure-modes
