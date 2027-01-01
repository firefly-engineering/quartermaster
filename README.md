# quartermaster

quartermaster is a suite of MCP servers, skills and tools
([ADR 0009](docs/adr/0009-quartermaster-is-the-suite.md)). Its first tool, `worklog`, is a
single Go binary that keeps the worklog in an Obsidian vault and dispatches its work to
agents running under rex, a terminal multiplexer
([ADR 0012](docs/adr/0012-rex-is-a-second-multiplexer.md)). Each work item is a **record**,
a note of its own, and a **dashboard** shows the open ones; each day's **journal** says what
the day was ([ADR 0021](docs/adr/0021-work-items-are-records-and-the-day-is-a-journal.md)).
It serves their operations as MCP tools, so Claude Code, oh-my-pi or any MCP client
mutates the vault through one state machine instead of rewriting markdown by hand. [Status](#status) lists what is built.

The design is in [`docs/spec.md`](docs/spec.md), decisions in [`docs/adr/`](docs/adr/),
terms in [`GLOSSARY.md`](GLOSSARY.md).

## Status

Built today:

- `worklog version`.
- `worklog serve`: a stdio MCP server with the `workflow_rules` and `phase` prompts
  ([spec §8](docs/spec.md#8-mcp-prompts)) and the tools of the verb table below
  ([spec §6](docs/spec.md#6-mcp-tools)).
- `worklog note <verb>`: the same tools from the command line.
- `worklog dashboard [--force]`: write `Work items.base` and `Dashboard.md` into the vault
  (beside the dated notes), then open `Dashboard` in Obsidian: the views over the records. `refresh`
  keeps them up to date with the binary, but for the parts you edit, which only `--force` replaces.
  Refused when `[dashboard] surfaces` in the config leaves out `obsidian`, as `worklog dash` is without
  `terminal` ([spec §3](docs/spec.md#3-configuration)).
- `worklog dash`: the same dashboard in a terminal, live, with each record's detail and every action a row
  offers (`a`), passing its `--config` (when given) and `--vault` to every command it runs; piped, it
  prints the view once ([spec §4.6](docs/spec.md#46-the-dashboard)).
- `worklog migrate [--date <date>]`: a one-off that turns the open work of the latest note of the
  old layout into records ([spec §4.7](docs/spec.md#47-the-journal-and-worklog-migrate)).
- `worklog quota record --account <name>`: keep an account's usage from a status line's JSON on stdin,
  which bosun paces by ([spec §6](docs/spec.md#6-mcp-tools)). A reserved Claude account's status
  line pipes into the same command with its own `--account <name>`.
- `worklog decisions`: this month's spend and today's calls of the optional decision module, with
  their caps ([spec §9.4](docs/spec.md#94-decisions)). A CLI command only.
- `worklog jump [--machine <name>] <record-id | pane-id>` and `worklog jump --back`: focus a pane in rex, or return
  to where focus was ([ADR 0014](docs/adr/0014-attention-is-read-from-rex.md)). A CLI command only.
- `worklog send [--config <file>] [--vault <repo>] <vault> <date> <record-id>`: the ▶ button handler;
  flags are read before the first positional argument, and any `--config` or `--vault` given is handed on
  to the review, ritual and publish tabs it opens ([spec §9.1](docs/spec.md#91-worklog-send--buttons)).
- The configuration ([spec §3](docs/spec.md#3-configuration)): the config-reading subcommands (`serve`,
  `note`, `send`, `dash`, `ritual`, `review`, `publish`, etc.) read `worklog.toml` and take `--config`
  and `--vault`.
- The `skills` flake package: the `worklog`, `worktree-build-cache` and `mass-implement` skills
  as a Claude plugin directory.
- The home-manager module.

## Usage

```sh
worklog serve [--config <file>] [--vault <repo>]
worklog note [--config <file>] [--vault <repo>] <verb> [<json input>]
worklog config check [--config <file>] [--file-only]
worklog preflight [--config <file>]
worklog renew [--config <file>] [--vault <repo>]
worklog decisions [--config <file>]
```

The config file defaults to `$XDG_CONFIG_HOME/quartermaster/worklog.toml`, else
`~/.config/quartermaster/worklog.toml`; a missing default file is not an error.
`worklog config check [--config <file>]` loads the config and exits 0 when valid without touching
the vault, state directory or network. It refuses an `[identity.<name>]` that a project names and `gh` has no login
of, or whose `signing_key` is a path with no file there; `--file-only` leaves that out (the home-manager module runs it so when building `worklog.toml`). `--vault`
overrides `vault.repo`, the repo that holds the vault. `[dashboard] surfaces = ["obsidian", "terminal"]` says
where you see the dashboard; the one you leave out writes nothing, and with no such key both are on. `[harness.<name>]` names the agent
programs, `[[model]]` lists the models they serve, weakest first, each with its channels (a
harness, the arguments that select the model on it, and the quota it draws on), and
`[tier_minimum]` maps each work item's tier to the weakest model that may run it; by default
every tier runs on the built-in `claude` harness ([spec §3](docs/spec.md#3-configuration)).
A project (or `[projects."<owner>/*"]`) may set `accounts = [...]` as its **perimeter**, and
`[account.<name>] reserved = true` restricts an account to projects that name it; a reserved
Claude account's status line pipes into `worklog quota record --account <name>`.

### Quota

Dispatch paces each account's plan by its 5-hour and weekly usage
([docs/bosun.md](docs/bosun.md#quota)). A Claude account's usage comes from that status line, or,
with no live session, from one of two keys, not both:

- `[account.<name>] token_command = [...]`: the command prints the subscription's OAuth token and
  nothing else, and quartermaster reads Claude's usage endpoint with it. The endpoint is
  **undocumented** and may change without notice.
- `[account.<name>] usage_command = [...]`: the command prints status-line JSON (`rate_limits`).

bosun has its own `[account.<name>]` in `bosun.toml`: set the two alike.

Each `note` verb runs the MCP tool of the same operation. It takes the tool's input as one
JSON object argument, `{}` when left out, and prints the tool's output as JSON.
`worklog note --help` lists the verbs, and `worklog note <verb> --help` a verb's input fields:

```sh
worklog note open                          # day_open: create today's journal
worklog note read '{"date": "2026-10-17"}' # day_read: a journal as JSON, plus the open records
worklog note transition '{"item": "web-14", "to": "DONE", "summary": "merged in abc123"}'
```

| Verb | Tool | Does |
|---|---|---|
| `open` | `day_open` | creates today's journal, with the previous note's unmet objectives and the views of the day's records |
| `sections` | `day_sections` | adds those views to the note of an earlier day |
| `read` | `day_read` | returns a journal as structured data, and the open records |
| `record` | `record_read` | returns one record by id or ref, in any state |
| `preflight` | `preflight` | checks, on the process's `PATH`, that each sandboxed harness can be launched |
| `attention` | `attention` | lists what waits on the user: blocked agent panes and open questions and decisions |
| `objective` | `objective_set` | adds, refines, progresses or settles an objective |
| `item` | `item_upsert` | creates or rewrites a work item, a record, with its kind and prompt |
| `batch` | `batch_upsert` | creates or rewrites a batch: several issues run by one agent, each marked as its member |
| `transition` | `item_transition` | moves a record to a new state, or ticks a manual action; with `part`, links it into a Part |
| `part` | `part_write` | creates or rewrites one Part whole |
| `action` | `action_upsert` | creates, rewords or moves a manual action |
| `process` | `process_set` | edits the *Process* list of a note of the old layout |
| `next` | `next_set` | ranks *Next*: up to five records, by id |
| `status` | `status_set` | rewrites the status line |
| `verdict` | `carryover_verdict` | removed: the journal has no carry-over |
| `migrate` | `migrate` | turns the open work of the old layout into records |
| `dashboard` | `dashboard` | writes `Work items.base` and `Dashboard.md`, for Obsidian |
| `refresh` | `refresh` | reconciles the records with GitHub, Linear, Jira and rex |
| `rituals` | `rituals` | runs the configured rituals' checks and keeps their records |
| `projects` | `projects_read` | lists the configured projects and `<owner>/*` tables, with their Linear teams or Jira projects and effective accounts |
| `send` | `prompt_send` | sends a record's prompt to its session |
| `dispatch` | `task_dispatch` | starts work on a ref or a record, in its project's session or a fresh agent |
| `private_task` | `private_task` | writes to a project's private tracker |
| `ticket` | `ticket` | reads or changes a Jira ticket, for the agent that works on it |

The write tools change the vault through one lock, check, rename and commit sequence
([ADR 0006](docs/adr/0006-mutations-lock-check-rename-commit.md)), one jj change each, and
never refresh first ([ADR 0008](docs/adr/0008-mutating-tools-do-not-refresh.md)). Most take
an optional `date`, today (UTC) by default, which names the journal and the commit; records are
not dated. Times are UTC from the clock unless an `at` is given. `worklog serve` lists every
tool's input schema.

## The dashboard and the records

A work item is a record, `items/<id>.md` in the vault: its frontmatter holds its `state`, `kind`,
`title`, `repo`, `ref`, `tier`, `route`, a `next` rank and a `run` link, its body its prompt and free
notes. Its id comes from its ref (`quartermaster-268`), so one issue has one record. A record in any state
but `TODO` is claimed, whatever the day, and bosun never picks its issue; a closed one stays in `items/`,
filtered out of the views. The kinds are `issue`, `decision`, `triage`, `action`, `ritual`, `event`
and `send` ([spec §4.5](docs/spec.md#45-records)).

`worklog dashboard` writes `Dashboard.md`, `Work items.base` and a CSS snippet
(`.obsidian/snippets/quartermaster-dashboard.css`, which you enable once in Obsidian under Appearance, CSS snippets)
at the vault's root. The page embeds the views of the base, each a filter over the records: *Next* (derived: PRs in
review, then `question:`/`stuck:`, then decisions and triage, then `next` pins), *Quick feedback* and *Design
session* (what waits on you, split by tier `design`/`architecture` or a `stuck:` summary), *In progress*, *In review*,
*Agent queue* and *Backlog*. A record's action column is a link built from its `run` property (`🔍 review`,
`▶ <route>`, `💬 discuss`, `🔁 ritual`, or `↩ send back` for a run the publisher refused; `🔍 review` is also the ▶ of a run to read before it is published). Open `Dashboard` in Obsidian once and the views refresh as the records change. A view or
formula is yours once you edit it: `refresh` and a later run bring the others up to date and keep yours, unless `--force` is given ([spec §4.6](docs/spec.md#46-the-dashboard)).

A vault of the old layout, where every open item lived in the day's note, moves over once: `worklog migrate`
writes the records, and leaves every note as history.

`day_open` — or today's first journal write (`objective_set`, `part_write`, `status_set`) — writes
today's journal (UTC) from the template: the status line and the previous note's unmet objectives,
copied as written, then, for Obsidian, *Landed*, *Opened* and *Still moving*, views of the records closed, created
and changed that day.
Nothing else is carried over; the open work is on the dashboard. A journal that
already exists (prepared ahead or opened lazily) is kept by `day_open`, which adds only the unmet
objectives and views it lacks; `worklog note sections` adds the views to an earlier day's note. A journal has no buckets, no *Next* and no carry-over:
its Parts link the records they concern, which `item_transition` with `part` files.

`refresh` reconciles the records on demand ([ADR 0003](docs/adr/0003-no-daemon-reconcile-on-read.md),
[spec §11](docs/spec.md#11-failure-modes)), in one write, and moves a record only on evidence.
It asks `gh` about the issue or PR each open record's ref names: a merged PR, or an
issue closed as completed, is `DONE` with the PR or the commit that closed it; an issue closed
as not planned or as a duplicate is `DROPPED`. It asks `rex` about the pane in each
`IN_PROGRESS` record's `fresh` dispatch, one with a `ws`: a pane gone, or no agent in it, is `WAITING` ("worker
exited"), never `DONE`. For a `send` record that was sent, it
reads the pane of the agent it was sent to (`rex capture`); GitHub links in the reply after the
prompt mark it **acked** and are added to its summary; once GitHub moves it to `DONE`, it
reads **done**. It also keeps a `triage` record for each issue that waits on triage. It returns what it
changed, and every record it checked and left as it was, with why.

`prompt_send` takes `{date, item}` and does what `worklog send` does
([spec §9.1](docs/spec.md#91-worklog-send--buttons)): it sends the record's prompt block,
with its closing line, to the workspace the block names. The record's tier picks a
channel: the weakest model its `[tier_minimum]` allows that has a quota ahead of nothing, by
the quotas' slack ([ADR 0024](docs/adr/0024-a-tier-names-its-weakest-model-and-dispatch-picks-the-channel-with-headroom.md)),
and the prompt goes to the first `idle` or `done` agent of that harness and model there whose cwd is in the
project's checkout; with none, it spawns one in a new tab there, which stays as the session. It records the agent's pane, model and harness in the record's `pane`, `model` and `harness`; `pane` is what `refresh`
reads the reply from, unless the record has a `ws`: a `fresh` dispatch's pane stays, its
worker still the record's agent. It leaves the record's state; recording the send is the skill's.

`task_dispatch` takes `{ref, mode, instruction}`, the ref as `owner/repo#N`, and finds the
ref's record ([spec §9.2](docs/spec.md#92-task_dispatch)). In place of `ref` it takes `item`, a record's
id: a batch, which has no ref, runs in its project with its own prompt, and its workspace,
branch and agent are named after the id. It claims the record, `IN_PROGRESS`, before the prompt reaches the
agent, and refuses one that is already claimed or closed. Mode `session`, the default, sends the record's
prompt, or `/implement <url>`, to the project's session as `worklog send` does,
and records the pane. Mode `fresh` creates the ref's checkout at
`<dispatch.workspace_root>/<owner>/<repo>/issue-<N>` (a Linear issue's or Jira ticket's lowercased key, `eng-412`, for `issue-<N>`) with `jj workspace add`, or with
`git worktree add -b issue-<N>` when the project has no `.jj`
([ADR 0004](docs/adr/0004-dispatch-isolates-in-a-jj-workspace.md)), and reuses one that exists
for the ref. With `[dispatch] fetch_trunk = true`, it first fetches the project's default branch from `origin`, so the run
starts from the current trunk. An unsandboxed checkout then starts at trunk too, no longer where the main checkout stands: unpushed
work there is not in it, even when the fetch failed
([ADR 0035](docs/adr/0035-trunk-is-fetched-where-it-is-used-when-the-developer-asks.md)). It then starts the agent of the channel the record's tier resolves to (`default`'s minimum model when it
has none) in a new tab of the project's workspace, prompts it, and records the `pane`, `ws`, `model` and `harness`
on the record. If rex fails, the checkout stays and the record is put back; if the record
cannot be written, the error names the agent's pane.

## Sandboxed harnesses

A project that names an [environment](docs/spec.md#3-configuration) of kind `playpen`, or takes one as
the default (`[projects] environment`), or, with neither, a harness with the deprecated `sandbox = "playpen"`, has its `fresh` dispatches start inside
[playpen](docs/adr/0025-a-fresh-dispatch-can-run-inside-a-playpen-sandbox-and-publishing-stays-outside.md)
([spec §9.2](docs/spec.md#92-task_dispatch)). Whatever process dispatches needs these on its own
`PATH`, which for [bosun](docs/bosun.md#packaging)'s timer is not your shell's:

- the harness's program, `sandbox_command` when set, else `command`. It may be a wrapper script, such as Homebrew's for `agy`, only if what
  the script runs lies under the harness's `sandbox_toolchain`, or playpen refuses the launch. One in the nix store needs no
  such list: it is granted its closure. On another
  machine it is what `[machine.<name>.harness.<harness>]` says, else that program's name on the `PATH` there;
- `nix`, which builds the project's devshell closure;
- playpen (the environment's `command`, else `playpen.command`; on another machine `[machine.<name>] playpen_command`, else that command, an
  absolute one by its name);
- the program of the account's `model_minter` and `github_minter`;
- the interpreter of any launch script quartermaster generates for the run (`/bin/sh` for `agy-phantom` in a playpen, or for the token wrapper on another machine's bare host), which must resolve to an executable file and, in a playpen when it leads into `/nix/store`, have a known closure (granted automatically, with no `sandbox_toolchain` needed).

A command given as an absolute path needs no `PATH` entry. `worklog preflight` checks all of it
with your `PATH`: it prints one line per thing missing and exits 1, else exits 0. With a `vm` or a `container` environment configured, it checks the same for a reviewer in the default playpen. A harness's own program that is
a script gets a `warning:` line, which fails nothing, unless it is in the nix store and its closure is known. On another machine, a
script whose interpreter, or the program it ends by running, is not granted is a failure. The check only reads files, and asks nix for the closure of a program in its store, so it checks no login, no minter's output and no network. A `fresh` dispatch
runs the same check before it makes a checkout, and bosun runs it at the start of every tick
([preflight](docs/bosun.md#preflight)).

## Runs on another machine

A second machine is reached only through its rex server
([ADR 0033](docs/adr/0033-a-run-goes-to-a-machine-matched-by-capabilities.md)). Run `worklog preflight` after each step:
it checks that a declared machine answers, its `workspace_root` and capabilities, not `git` or `jj`; a failure reads
`machine shirka: its workspace_root … is not a directory there` ([§6](docs/spec.md#6-mcp-tools)).

1. **There:** a rex server serving file copies (restart an older one if they fail), `git`, `jj` for a jj project, and
   `nix`, `playpen` and the harness on its rex tabs' `PATH`. Or give the last two absolute paths: `playpen_command` in
   `[machine.<name>]` and `sandbox_command` in `[machine.<name>.harness.<harness>]`. Nix store wrappers are granted their
   closures. NixOS needs [playpen's module](https://github.com/firefly-engineering/playpen/blob/main/docs/install.md#nix).
   Create `workspace_root` there (absolute path), away from your checkouts; runs use `<root>/<owner>/<repo>/<name>`
   ([§3](docs/spec.md#3-configuration), [§9.2](docs/spec.md#92-task_dispatch)).
2. **Here:** once the other has a `[machine.<name>]`, give this one a table, so its `max` (all runs) and `max_by`
   (one isolation) cap runs here. This machine's table holds for every project with no `pool`: list every capability they
   use ([§3](docs/spec.md#3-configuration)).
3. **A project** goes there by `pool` and `isolation`; `needs:<capability>` issue labels ask for capabilities. The
   account needs both minters, run here ([§3](docs/spec.md#3-configuration)).
4. **Devshell:** the project's own, if used, must be built there first, by bosun or
   `worklog environment prepare --machine shirka <owner/repo>` ([§3](docs/spec.md#3-configuration)).
5. **Tokens:** only bosun's timer or `worklog renew` renews a playpen run's
   ([§9.2](docs/spec.md#92-task_dispatch)).

```toml
harness.claude = { kind = "claude" }
account.claude = { model_minter = ["my-model-minter"], github_minter = ["my-github-minter"] }
[machine.ash]                               # this machine
capabilities = ["macos", "nix", "playpen", "host", "claude"]
max = 3
[machine.shirka]
rex = "shirka"                              # rex host label; none here
workspace_root = "/home/you/quartermaster"
capabilities = ["linux", "nix", "playpen", "claude"]
[projects."you/thing"]
pool = ["ash", "shirka"]
isolation = ["playpen"]
```

Leave shirka's `quartermaster commands` workspace alone: the worklog runs commands there
([§9.2](docs/spec.md#92-task_dispatch)). No `vm` goes there yet; `nix` in the boundary needs a `container`
([§3](docs/spec.md#3-configuration), [ADR 0037](docs/adr/0037-a-container-is-a-kind-of-environment-that-playpen-supervises.md)).

## Install

The flake exports, for `x86_64-linux`, `aarch64-linux` and `aarch64-darwin`
([spec §10](docs/spec.md#10-packaging)):

| Output | Content |
|---|---|
| `packages.<system>.worklog` (default) | the `worklog` binary |
| `packages.<system>.skills` | the skill bundle, a Claude plugin directory |
| `homeManagerModules.default` | `programs.quartermaster.worklog` |
| `overlays.default` | `worklog` |
| `lib.mkContainer` | makes the image a `container` environment's `base` names ([example](docs/examples/container/flake.nix), [spec §3](docs/spec.md#3-configuration)) |
| `lib.mkGuest` | makes the guest a `vm` environment's `base` names ([example](docs/examples/guest/flake.nix), [spec §3](docs/spec.md#3-configuration)) |

Add it to your flake's inputs:

```nix
inputs.quartermaster.url = "github:firefly-engineering/quartermaster";
```

## home-manager

The module installs the `worklog` binary and writes `settings` to
`~/.config/quartermaster/worklog.toml`, key for key
([spec §3](docs/spec.md#3-configuration)). It does not install the skill or register the
MCP server ([spec §10.1](docs/spec.md#101-home-manager-module)); the sections below do.

```nix
{ inputs, ... }:
{
  imports = [ inputs.quartermaster.homeManagerModules.default ];

  programs.quartermaster.worklog = {
    enable = true;
    settings = {
      vault.repo = "~/src/github.com/sigma/worklog";
      # The default; every project's checkout is <root>/<owner>/<repo>.
      projects.root = "~/src/github.com";
      # Prefix on the tabs of unattended implementers; "" turns it off. The other
      # roles keep theirs: set dispatch.unattended_label_prefixes.<role> (implement,
      # rework, review, respond, triage) to change or, with "", turn off one role's.
      # dispatch.unattended_label_prefix = "🤖";
      # dispatch.unattended_label_prefixes.review = "";
      # Optional, only for a project that breaks the convention.
      projects."arbora-partners/IaC" = {
        path = "~/work/IaC";
        workspace = "infra";
      };
    };
  };
}
```

Projects need no entry: any `owner/repo` has its checkout at `<projects.root>/<owner>/<repo>`,
and dispatch finds its workspace live, as the one with a pane in that checkout, else
the one labelled with the repo's name ([spec §9.2](docs/spec.md#92-task_dispatch)). An entry
under `projects."owner/repo"` overrides the `path`, the `workspace` label, or both.

`package` defaults to this flake's build.

`programs.quartermaster.bosun` installs [bosun](docs/bosun.md#packaging) and its timer. State how
often it runs: `interval`, in seconds, or on macOS the four [pace](docs/bosun.md#pace) options,
which make it react to your own actions at once and run faster while things change:

```nix
programs.quartermaster.bosun = {
  enable = true;
  probeInterval = 30;    # how often the timer looks at local state
  activeInterval = 60;   # between ticks while things are changing
  idleInterval = 300;    # between ticks otherwise
  activeHold = 900;      # how long after a change it stays active
};
```

None has a default. Linux takes `interval` only.

### The skills

The `skills` package holds `.claude-plugin/plugin.json`, `skills/worklog`, and
`skills/worktree-build-cache` and `skills/mass-implement`, skill-only suite members
([ADR 0010](docs/adr/0010-a-suite-member-may-be-skill-only.md)). Home-manager's
`programs.claude-code.plugins` installs it, passing it to `claude` as `--plugin-dir`:

```nix
{ inputs, pkgs, ... }:
{
  programs.claude-code = {
    enable = true;
    plugins = [ inputs.quartermaster.packages.${pkgs.stdenv.hostPlatform.system}.skills ];
  };
}
```

Or with `programs.agentSkills.plugins`, which links the skills into every agent's skill
directory. `programs.agentSkills` is not a home-manager option: it is the module in
[sigma/systems](https://github.com/sigma/systems/blob/main/home-modules/agent-skills.nix),
which you import yourself.

```nix
{ inputs, pkgs, ... }:
{
  programs.agentSkills.plugins = [
    inputs.quartermaster.packages.${pkgs.stdenv.hostPlatform.system}.skills
  ];
}
```

A harness without skills gets the worklog skill's text from the `workflow_rules` prompt
([ADR 0005](docs/adr/0005-the-skill-is-the-single-source-of-workflow-rules.md)).

## Register the MCP server

The server is `worklog serve`, over stdio.

### Claude Code

With the CLI, for every project:

```sh
claude mcp add --scope user worklog -- worklog serve
```

For one session, from a file:

```json
{
  "mcpServers": {
    "worklog": {
      "command": "worklog",
      "args": ["serve"]
    }
  }
}
```

```sh
claude --mcp-config worklog.json
```

From home-manager, next to the plugin above:

```nix
{ config, lib, ... }:
{
  programs.claude-code.mcpServers.worklog = {
    command = lib.getExe config.programs.quartermaster.worklog.package;
    args = [ "serve" ];
  };
}
```

Note that `lib.getExe` expands to an immutable `/nix/store/...` path that never points elsewhere, so
`worklog serve`'s `restart to run the new version` warning cannot fire when started that way. If you
want that warning after upgrades, point `command` at a stable profile path instead (for example
`"${config.home.profileDirectory}/bin/worklog"`, or `"worklog"` when your profile is on `PATH`).

### oh-my-pi

oh-my-pi reads the same `mcpServers` JSON from `~/.omp/agent/mcp.json`, or from
`.omp/mcp.json` in a project. Put the file above there.

## Obsidian ▶ buttons

With `obsidian` among your surfaces, each ▶ in a record's `run` property runs `worklog send` through the community
[Shell commands](https://publish.obsidian.md/shellcommands) plugin
([spec §9.1](docs/spec.md#91-worklog-send--buttons)).

The shell command, set up once per vault:

```sh
PATH="/etc/profiles/per-user/$USER/bin:$PATH" worklog send {{vault_path}} {{_date}} {{_item}}
```

An Obsidian started from the Dock does not have the nix profile on `PATH`; the prefix lets
it find `worklog` and `rex`. If jj signs through an SSH agent, also prefix
`SSH_AUTH_SOCK="<your agent's socket>"`: a Dock-started Obsidian gets macOS's own agent,
which holds no keys.
[`skills/worklog/buttons-setup.md`](skills/worklog/buttons-setup.md) has the steps and why
the URI carries only a reference. If `data.json` changes outside Obsidian, read
[After `data.json` changes outside Obsidian](skills/worklog/buttons-setup.md#after-datajson-changes-outside-obsidian)
before you open the plugin's settings.

## Development

See [`AGENTS.md`](AGENTS.md).

## License

[MIT](LICENSE).
