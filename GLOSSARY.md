# quartermaster — glossary

The ubiquitous language of the worklog. Definitions only; behaviour lives in
[`docs/spec.md`](docs/spec.md).

## Quartermaster

The suite: several MCP servers, skills and tools under one repo and one plugin bundle. Each
tool in it has its own name ([ADR 0009](docs/adr/0009-quartermaster-is-the-suite.md)).

## Suite member

Anything the suite ships: a **tool**, with its own binary, or a skill-only member, a skill in
the plugin bundle and nothing else, such as `worktree-build-cache`
([ADR 0010](docs/adr/0010-a-suite-member-may-be-skill-only.md)).

## Worklog

The suite's first tool: it keeps the day's **note** and dispatches its work. Also the name
of its skill.

## Note

One markdown file per working day, `YYYY-MM-DD.md` in the vault: the day's **journal**. It
holds the status line, the day's objectives, views of the **records** that landed, opened or moved
that day, and its Parts, which link the **work items** they concern; what is open lives in their **records**, not in the note. The **previous note** is
the latest dated note before today.

## Day section

One of a **note**'s *Landed*, *Opened* and *Still moving*: a live view of the **records** closed,
created or changed on the note's date, never a copy of them.

## Objective

A goal for the day, naming its project and a checkable **done-condition**.

## Next

The ordered list of the user's next actions, shown by the **dashboard**: PRs waiting on review
first, then questions and stuck work, then decisions and triage, then the **work items** the user
pinned by hand ([ADR 0022](docs/adr/0022-the-dashboard-says-what-to-do-next.md)).

## Project

A GitHub repo, `owner/repo`. A day's **journal** has a section for each project it has a Part for.

## Active project

A **project** the developer leaves on from the **dashboard**, in `Projects.md` (`owner/repo: true`, or
no key): bosun works only on active projects among those it is configured for, and the views show only theirs. _Avoid_:
enabled project, which is bosun's config.

## Profile

A named list of **projects** in the worklog's config, such as `work`. With one in force, chosen by the
developer from the **dashboard**, bosun starts its projects' issues before any other's; it leaves no
project out, unlike **active project**. In place of a profile the developer may choose `none`, every
project alike, or `off`, nothing new started. Not a playpen profile, which is a sandbox's. A profile
also serves as a **view filter**, a separate choice.

## View filter

The **profile** whose **projects** alone the **dashboard**'s views show, beside the records of no project,
or `none`, every project. The developer chooses it apart from the profile **bosun** works on, and neither
choice changes the other: this one is about what is seen, and bosun never reads it. The **pulse** counts
the rows it hides that wait on the developer; the **journal**'s views and `attention` are not filtered.
_Avoid_: bosun's `[filter]`, which narrows the issues it picks.

## Part

A dated chunk of a project's day: a human session, an agent batch, or a land. An agent
batch Part records the run of a **batch**, or of one ticket's `/implement`.

## Bucket

History: a fixed-name group under a project's *What remains*, in notes before **records**. Superseded
by the **dashboard**'s views. _Avoid_ in new text.

## Work item

A unit of work with an **item id**, a **kind** and a **state**, kept as a **record**. Its id comes from
its ref (`quartermaster-268`), or is a slug when it has none. A **manual action** is one the user ticks
and belongs to them.

## Batch

A work item covering several tickets, run by one `/mass-implement` on one **harness**. It
has no ref, and its tier is any one of its tickets' tiers; one bosun forms of tickets whose tiers
differ takes `complex-implementation`. Each ticket it covers is a **member**: it
keeps its own **record**, which names the batch, and is claimed with it.

## Route

The next skill that moves a work item, such as `/triage`, `/implement` or
`/grill-with-docs`.

## Prompt

The self-contained text a work item sends to a session, kept in its **record**'s body (in a
`qm-prompt` block; `herdr-prompt` in older notes, still read).

## Button

A **record**'s action link, which makes Obsidian run `worklog send` for it; the terminal's
**surface** runs the same command from a key. Every open record
has one while Obsidian's surface is on, and what it does depends on the record when clicked: review its PR, send its
**prompt**, or start a discussion about it with an agent
([ADR 0022](docs/adr/0022-the-dashboard-says-what-to-do-next.md)).

## Session

An available agent of a **harness** in the project's **workspace** and checkout,
picked for each prompt rather than fixed. Its workspace may be created on demand, and the
tool never closes it ([ADR 0011](docs/adr/0011-a-work-items-tier-routes-it-to-a-harness.md)).
Not rex's session, which is a workspace.

## Agent session

The conversation a claude or antigravity agent keeps on disk. A claude one is under an id a
`fresh` **dispatch** chooses and the **record** keeps as `session`; an antigravity one has no
id on the record, and is the latest of its checkout. A later dispatch on the same **harness**,
**model**, **account** and checkout resumes it. Not a **Session**, which is a live agent.

## Workspace

A rex session: the **tabs** a project's agents run in
([ADR 0012](docs/adr/0012-rex-is-a-second-multiplexer.md)). Not a jj workspace, which is a
`fresh` **dispatch**'s checkout.

## Tab

A rex window: one view of a **workspace**, holding its **panes**.

## Pane

A rex block: one terminal in a **tab**, running a shell, or an agent in the foreground of
its shell.

## Dispatch

Starting work on a ref or a work item, by prompting a session (`session`) or by creating an
isolated checkout and a new agent (`fresh`). Its mode is independent of the **tier**.

## Sandbox

The boundary a `fresh` **dispatch** runs inside when its project's **environment** is one, or, with
none named nor taken by default, when its **harness** opts in: the worker sees
only its own checkout and the project's tools, and holds no credential that can write. It
commits, writes its **report** and stops. Publishing happens outside. A run's reviewer is always in one,
whatever the run's environment.

## Environment

Where a **run**'s agent works, and the only thing the worklog asks to prepare, launch, collect
from and remove ([ADR 0032](docs/adr/0032-a-run-works-in-an-environment-and-playpen-is-one-kind.md)).
A **sandbox** is the environment of kind playpen; a virtual machine, a run's **guest**, a **container** and the host
itself are the others. The config names environments, and a project or an owner picks one, or one of each kind, or takes
the default, which holds for every project that picks none. An open run
keeps the one it was claimed in, which its **record** holds.
_Avoid_: sandbox, for the general case.


## Machine

Where a **run** happens: a computer with a rex server, reached by its host's label
([ADR 0033](docs/adr/0033-a-run-goes-to-a-machine-matched-by-capabilities.md)). The **main
machine** holds the worklog, bosun, the vault and the publisher; any other holds a checkout and
an agent's tab. A machine offers **environments**; the two are independent.
_Avoid_: worker machine (a worker is an agent), host (rex's word for the label, and a kind of
environment).

## Capability

Something a **machine** declares it has: a system, an architecture, nix, an isolation it offers,
a harness. A project's **needs** are capabilities, and a run goes only to a machine that has them
all. An issue adds one with a label. A run starts only on a harness its machine declares.

## Pool

The **machines** a project's runs may go to. Dispatch picks one by capabilities first, capacity
next. With none listed it is the **main machine** alone.

## Isolation

How a **run** is kept apart from its **machine**: the kind of its **environment**. A machine offers
some, and a project lists those it accepts, in order.

## Base

What the **templates** of a `vm` **environment** are cloned from: a virtual machine installed once, from
the image nix builds of the configured reference, or cloned from the base before it, then switched to that
reference's whole configuration. It holds no project.
A `container` environment's is the Docker image that its containers and **volumes** are made from.

## Template

A clone of the **base**, or of the project's template before it, that holds one project's trunk and its devshell, entered once: one per project
and `flake.lock`, kept stopped, and made before the **run** that needs it: by bosun's ticks once work waits for it, or by `worklog environment prepare`.
A playpen on another **machine** has none: the project's devshell is built there by the same command, and bosun's `template`
event covers that wait too.

## Image

What **runs** start from and bosun's ticks keep up: a **base**, a **template**, a **volume**, or a project's devshell on another **machine**. The
**upkeep** has those made that are missing and that work waits for, and removes the bases, templates and volumes that nothing can use.

## Upkeep

What `worklog environment tend` does on each of bosun's ticks: it looks at the **images**, starts a preparation of one that work
waits for, says how those that run or failed stand, and removes the bases, templates and volumes that nothing can use. It waits for no
preparation, nor for the removal of what containers start from. _Avoid_: preparation, which is the separate process, `worklog environment prepare`, that makes one image, whether the
upkeep or the developer started it.

## Container

One **run**'s Docker container, in which its agents work, but for its reviewer: started by playpen, which supervises it from outside, holds its tokens and is its only
way out, and removed as the agent ends ([ADR 0037](docs/adr/0037-a-container-is-a-kind-of-environment-that-playpen-supervises.md)). A later stage of the run gets another. The run's checkout is a directory
of the **machine**, not the container's. Also the kind of **environment** that gives a run one.

## Volume

What the **containers** of one project have for their nix store: a Docker volume filled from the **base**, with the project's devshell in it, one per project and `flake.lock`, made as a **template** is, before the
**run** that needs it. Runs of the project share it, each through a nix daemon of its own container, and it outlives them.

## Guest

One **run**'s virtual machine: a clone of its project's **template**, started for the run, stopped while its pull request waits, or its run does with the agent's tab closed, and deleted
once it is settled, or when the run was never claimed. The run's agents work in it, but for its reviewer; a rework has a guest of its own. _Avoid_: vm, which is the kind of **environment**.

## Report

The file a sandboxed worker leaves in its checkout to say how its work ended and what it asks
to have published. The worklog reads it as untrusted input.

## Run

One attempt on a **record**, from its **dispatch** to its changes being published or given up,
through its **stages**: several agents may take a turn in it. A record has at most one at a time;
dispatching it again starts a new one.

## Phase

How far a **run** has got: working, waiting on the developer, stalled, awaiting the **publisher**,
under review, refused, published. Stored on the **record** and written by one module
([ADR 0028](docs/adr/0028-a-runs-phase-is-stored-on-its-record-and-one-module-owns-it.md)).
Not the record's state, which says whether the work is claimed and done, nor its **stage**, which
says whose turn it is. _Avoid_: status.

## Choice

What the developer can make of a **run** the publisher stopped: *review*, which opens its whole change
before it is published, and *send back*, which dispatches it again with what stopped it. A review ends in
one of three ways: its comments send the run back, a yes to its one question publishes it past the gates
it was stopped for, and anything else leaves it to be reviewed later. A run sent back with comments and stopped
again keeps them with its worker's answers, and its next review opens on what changed since. A run stopped at a gate the developer cannot
pass is *refused*, and is only sent back.
The publisher sends a run back on its own in one case, before anything is refused: its first publish
would conflict with trunk.

## Stage

Which agent's turn it is in a **run**: implement, rework, review, respond, publish
([ADR 0029](docs/adr/0029-a-run-goes-through-stages-and-every-loop-is-counted-in-code.md)). A
**phase** says how far that agent has got.

## Rework

The **stage** in which a second agent implements the ticket again, from the first implementation
and its lessons. It runs once.

## Recommendation

What the reviewer asks of a **run**'s implementation: `blocking`, which stops the run until it is
met or the developer overrules it, or `advice`, which the implementer may decline with a reason. The
**final review** of a run, the last its cap allows once an earlier one was answered, gives
`blocking` ones only.

## Published run

A **run** whose agent reports its work and publishes none of it: the worklog collects its commits and its
**report**, has them reviewed, and hands them to the **publisher**. Every sandboxed run is one, and so is
every run on another **machine** than the main one, though its agent may work there in no boundary. The agent of any other
run, bare on the main machine, pushes and opens its own PRs. _Avoid_: sandboxed run, when what matters is who publishes.

## Publisher

The deterministic step on the main **machine**, outside any **sandbox**, that decides whether a **published
run**'s reported changes go out: it checks them against fixed gates, may format them with the project's trunk
formatter, signs them with the developer's key, or that of the project's **identity**, pushes them and opens the PRs. No model runs in
it, and it never builds, tests or runs the worker's code. _Avoid_: publishing gate, release step.

## Harness

A named agent program configuration: its kind, the program it runs, and the arguments every
**model** it serves shares. Several may share a kind. An agent started for one harness and
model is never reused for another. A prompt reaches a harness through a **channel**, never by
naming it.

## Model

A model at an effort, by a name the developer chooses, such as `opus-high`. Models are listed
weakest first, and that order is each model's **rank**. A model runs through one or more
**channels**.

## Channel

One way to run a **model**: a **harness**, the arguments that select the model on it, and the
**quota** it draws on. The same model may have channels on different harnesses and quotas.
_Avoid_: route, lane.

## Tier

The class of work a work item belongs to, such as design or well-specified implementation,
from a closed list the worklog skill owns. A tier names its minimum **model**: any model
ranked at or above it may run the task. A task's tier is set at triage, as a label on its
issue; with none, the default tier applies.
_Avoid_: lane.

## Account

The login a **harness**'s agents draw on, such as one Claude subscription.

## Identity

The GitHub login a **project**'s work is done under, with the name, email and signing key of its commits. A
project or its owner names one; with none, it is the developer's default. An **account** pays for the
model, an identity signs the work.
_Avoid_: account, profile, user.

## Perimeter

The **accounts** a **project**'s work may run on. A reserved account runs only the work of
projects whose perimeter names it.

## Quota

An **account**'s pool of usage windows, such as the Claude login or one of agy's model groups.
**Channels** draw on it. A quota is **on pace** while no window is used faster than it
renews; its **slack** is how far its worst window is behind pace.

## Escalation

Raising a work item's **tier** after its worker reports it stuck, so its next dispatch needs a
stronger **model**.

## Ref

An issue, PR or task, unambiguous across projects: `owner/repo#N` on GitHub,
`<workspace>/<TEAM>-<N>` on Linear ([ADR 0013](docs/adr/0013-linear-is-a-second-tracker.md)),
`jira:<site>/<KEY>-<N>` on Jira ([ADR 0034](docs/adr/0034-jira-is-a-tracker-and-a-ticket-stays-in-its-project.md)), or
`beadwork:owner/repo/<task>` for a task on a project's private tracker, such as
`beadwork:acme/web/bw-a1b2`, written as the link `[bw-a1b2](beadwork:acme/web/bw-a1b2)`
([ADR 0017](docs/adr/0017-a-project-may-have-a-private-tracker.md)).

## Tracker

Where a project's issues live: its shared tracker and, optionally, the developer's private
tracker. Code always lives on GitHub.

## Shared tracker

The tracker the project's team works in: GitHub Issues, Linear or Jira. Every project has one.

## Private tracker

A tracker only the developer sees, kept beside a project's shared tracker: beadwork, synced
to a private remote and never to the project's own. _Avoid_: local tracker, personal backlog.

## Attention

What waits on the developer: an agent **pane** reporting `blocked` (a sandboxed agent started
unattended only once it has been blocked longer than `[refresh] blocked_after`, as its prompts
may expire on their own), a publish the signing agent has held for longer than `[refresh] held_after`, a work item waiting on a `question:`, a `stuck:` or a decision, or an
issue needing triage
([ADR 0014](docs/adr/0014-attention-is-read-from-rex.md),
[ADR 0018](docs/adr/0018-attention-reads-triage-and-events-from-the-note.md)).

## Ritual

Something only the developer can renew, that agents stall without: a harness's login, a cloud
CLI's reauthentication. Declared with a check, and kept as a **record** while due
([ADR 0019](docs/adr/0019-rituals-keep-agents-unblocked.md)). _Avoid_: chore, routine.

## Triage candidate

An issue or private task that waits on the developer's triage: unlabeled, `needs-triage`, in
Linear's triage state, or `needs-info` with a reply from its reporter. A GitHub issue
with sub-issues and no state label, an epic parent, is not one. Nor is a Jira
ticket with no state label. _Avoid_: untriaged issue.

## Bosun

The suite's second tool: on a timer, it merges what an **auto-merge policy** allows and
dispatches `ready-for-agent` issues while slots are free
([ADR 0015](docs/adr/0015-bosun-dispatches-and-merges-on-a-timer.md)).

## Auto-merge policy

A project's deterministic gates under which bosun merges a PR stack with no human
([ADR 0016](docs/adr/0016-auto-merge-is-a-per-project-policy.md)). _Avoid_: auto-approve.

## Record

A work item's note, `items/<id>.md`: its state and what views show in frontmatter, its
prompt in the body. Its state outlives the day: in any state but `TODO`, it claims its issue.

## Kind

What a **record** is: an issue to work, a decision for the developer, an issue to triage, a manual
action, a ritual, one of bosun's events, or work sent to another repo. The **dashboard**'s views tell
records apart by it.

## Claim

A **record** in any state but `TODO`: its issue is taken, whatever the day, and bosun never picks it.
The one exception is a `DONE` record of kind `triage`, which finished the triage and not the issue's
work ([ADR 0027](docs/adr/0027-bosun-triages-new-issues-and-decides-in-code-who-filed-them.md)).
A `DONE` record may be reopened, which ends its claim
([ADR 0028](docs/adr/0028-a-runs-phase-is-stored-on-its-record-and-one-module-owns-it.md)).
Creating a record claims nothing; dispatching it does.

## Journal

See **Note**: the day's note, which says what the day was and holds no work items.

## Surface

A way the developer sees the **dashboard** and acts on it: Obsidian's generated files, the
terminal dashboard in rex, the `attention` tool. A surface shows the one view model and invokes
verbs; it holds no rule. The config turns Obsidian's and the terminal's on; `attention` is always there ([ADR 0031](docs/adr/0031-a-surface-shows-one-view-model-and-invokes-verbs.md)).

## Dashboard

The views over the **records** that every **surface** shows, in Obsidian a static note; they show *Waiting on you* (the agents and publishes
waiting on the user for something specific), *Next*, what waits on the user (quick
feedback and design sessions apart), what runs, what is in review, the agent queue and the
backlog, led by the **pulse**.

## Pulse

The verdict at the top of the **dashboard**, kept current by **bosun**: how full the pipeline
of agent work is, what waits on the developer, how much of each **quota** is left,
and whether the developer can step out, owes quick feedback, or needs a design session
([ADR 0022](docs/adr/0022-the-dashboard-says-what-to-do-next.md)).

## Carry-over

History: the open items of the previous note, each given a **verdict**: keep, defer or drop. Only in
notes before **records**, which need none. _Avoid_ in new text.

## Pace

How often bosun runs a full tick when its timer fires more often than that: the **active**
interval while it has lately seen or made a change, the **idle** one otherwise
([ADR 0026](docs/adr/0026-bosun-probes-often-and-ticks-at-a-pace.md)).

## Wake

The file the worklog writes after a verb the developer ran by hand, which makes bosun tick at
once. Only the developer's own actions write it, never bosun's or an agent's tools.

## Decision

One fixed question with fixed options about a **run**, put to a cheap model that answers with a
probability; below a threshold, or with no model, the code's default applies
([ADR 0030](docs/adr/0030-discrete-decisions-may-be-put-to-a-cheap-model-under-a-budget.md)).
It may skip an optional step or end a loop early, never open a gate.

