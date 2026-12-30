# Jira is a tracker; a Jira ref is `jira:<site>/<KEY>-<N>`, and a ticket's text stays in its project

Some projects track their work in Jira while their code is on GitHub
([#784](https://github.com/firefly-engineering/quartermaster/issues/784)). Jira becomes the fourth
tracker, beside GitHub, Linear ([ADR 0013](0013-linear-is-a-second-tracker.md)) and beadwork
([ADR 0017](0017-a-project-may-have-a-private-tracker.md)):

- **A ref names its tracker**: `jira:<site>/<KEY>-<N>`, such as `jira:acme/ENG-412`, for the ticket
  `https://acme.atlassian.net/browse/ENG-412`. In the note it is a link labelled with the key, and the
  parser reads only the URL. A bare `ENG-412` is refused.
- **Jira Cloud's REST API, with a personal API token** and the account's email. The token is printed by
  a command named in config (`[jira.<site>] api_token_command`), run by `main`, at most once. An error
  names the site and the command's exit code, and nothing that the command printed.
- **One Jira project is one repository's**: `projects."<owner>/<repo>".jira`, never an `<owner>/*`
  table's. No ticket needs to be resolved to a repository, and a record of a ticket in any other project
  is refused.
- **The state labels are GitHub's**: `ready-for-agent`, `needs-triage`, `needs-info`,
  `ready-for-human`, `tier:<name>`. An open "is blocked by" link holds a ticket back.
- **A ticket is in triage only when it is labelled so**, `needs-triage` or `needs-info`. On GitHub an issue
  with no state label is a candidate too ([ADR 0018](0018-attention-reads-triage-and-events-from-the-note.md)).
- **`refresh` moves a ticket's status**, at three points of its record: in progress, in review, done. The
  project names a status for each, and a point with none moves nothing. Each point is answered once
  (`ticket_point`) and only forward, so a person who moves the ticket elsewhere is not undone.
- **A ticket's text is its project's.** It may go into the commits and pull requests of that
  project's repository, which must be private, and to agents on an account that the project's perimeter
  admits, which must name its accounts. The config does not load with a Jira project whose accounts neither
  its own table nor its owner's names. Whether the repository is private is read from GitHub each time it
  matters, and a repository that is public, or cannot be read, is refused: when a ticket's work is dispatched,
  when an agent reads the ticket with the `ticket` tool, unless to triage it, and before a sandboxed run is
  pushed. Sending a ticket's record, or a batch with one, to another project's session, as its
  prompt block may ask, is refused. A send in the project takes only an agent whose name gives its channel,
  and so its account, never one started by hand. The text never goes to a
  decision model ([ADR 0030](0030-discrete-decisions-may-be-put-to-a-cheap-model-under-a-budget.md)), nor
  to another project's records, branches or pull requests.

## Why

`acme/ENG-412` is already a Linear ref, and a company may have a Linear workspace and a Jira site of one
name, so only a prefix tells the two by form alone, as `beadwork:` does. The site stays in the ref for the
reason the workspace does.

GitHub closes an issue when its pull request merges, and Linear's integration moves its own. Nothing does
so for a Jira ticket unless the site has an integration, so something here must: `refresh` already
reads the ticket, its record and its pull requests, and bosun runs it at every tick.

An agent has no access to the site: a sandboxed one reaches no tracker, and the token is not to be handed
out. So a worker's prompt carries the ticket's text, and a triage agent, which must also write, has the
worklog's `ticket` tool, for a ticket whose record was handed to an agent.

## Considered options

- **`<site>/<KEY>-<N>`, told from Linear by config.** Rejected: a ref would mean another thing on a
  machine with another config, and in a note read years later.
- **OAuth, or Jira's MCP server.** Rejected: `refresh` and bosun run with no agent and no browser.
- **Every non-reserved account by default**, as another project has. Rejected: a personal account would get
  the employer's text with no word said, and a setting that the developer is trusted to keep fails unseen
  ([ADR 0017](0017-a-project-may-have-a-private-tracker.md)).
- **The agent finds the brief among the comments.** Rejected: anyone who may comment may write one, under
  any name, after the ticket was approved, and the worker and its reviewer would both take it.
- **Every ticket with no state label is a triage candidate**, as on GitHub. Rejected: a Jira project is
  shared with people who label nothing for an agent, so its backlog and the work in progress of others would
  each become a record at the first `refresh`, and more than 2000 of them would fail every listing.
- **A JQL scope for triage in the project's table.** Rejected: one more key to get right before the first
  `refresh`, where a label is a word said on the ticket itself. A Jira automation rule may set it on each
  new ticket.
- **bosun moves the status.** Rejected: work started by hand, with no bosun, would leave its ticket where
  it was.
- **Status names by default** (`In Progress`, `Done`). Rejected: a workflow is each project's own.

## Consequences

- Who filed a ticket is judged by its creator, which nobody can change, and not by its reporter, which is a
  field. `needs-info` waits on the reporter. A trusted author is named by account id, `jira:<accountId>`,
  as a Jira display name is free text. `[jira.<site>] trusted_authors` in the worklog's config is the only
  list of them: bosun takes it with the project's mapping, and refuses a Jira account in its own.
- Anyone who may edit a ticket may edit its description, so a triage agent writes its brief in a comment, and
  leaves the description alone. The worklog chooses the brief in code: the last comment under the heading
  `## Agent Brief` that the site's own account or a `[jira.<site>] trusted_authors` one wrote, and that no
  other account edited. The worker and the reviewer are given the same one, first, and every other
  comment as trusted or untrusted. With none, the title and description say what is asked.
- A status that the workflow does not allow from where the ticket is leaves a warning that names the ticket,
  once. A failed call, or a conflict with somebody's change, is tried again at the next `refresh`.
- A record is `DONE` when its pull request merged and closes the ticket (`Fixes [ENG-412](<url>)`), with a
  status named for it or not. A merged one that closes no such ticket, as a first part's, leaves both open.
  With no status named for done the ticket stays open, and bosun, which reads blockers from Jira, holds what
  it blocks until a person closes it: `refresh` warns once. A ticket in a done status category makes it
  `DONE`, or `DROPPED` when its resolution says that it was not done. A resolution has only a name, so the
  known names are a list in the code, and one that is not on it reads as done.
- A batch's merged pull requests finish the tickets that they close, and no other member's.
- The ticket of a `DONE` record whose pull requests were closed unmerged, or do not close it, is left open
  with one warning, and those pull requests are not read again.
- A warning of a timed `refresh` is easily missed, so a ticket left open under a `DONE` record, for any of
  these reasons, is noted in the record's summary too.
- A repository made public after a dispatch is noticed before a sandboxed run is pushed: the publisher
  refuses it, at the gate `project`, which nothing forces past. An agent that pushes its own work, in a
  session or unsandboxed, is not stopped: what it has by then it may publish. Nor is what was pushed
  before taken back.
- A triage's agent reads its ticket whatever the repository is: it writes on the ticket and has no work in the
  repository.
- Reopening the record of a ticket whose batch is finished takes it out of the batch, or the merged pull
  request would finish it again.
- The `ticket` tool cannot tell which agent calls it: it reads any ticket that an agent works, so it is
  the instructions that keep a ticket's text in its project there.
- A pull request for a ticket has the line `Fixes [ENG-412](<url>)`, which closes nothing on GitHub.
- A follow-up of a project whose tickets are Jira's is listed and not filed: creating tickets is out of scope.
- A sandboxed run of such a project puts no decision to a model: its default applies.
- Amends [ADR 0013](0013-linear-is-a-second-tracker.md) and [spec §1](../spec.md).
- Amends [ADR 0018](0018-attention-reads-triage-and-events-from-the-note.md): a Jira ticket with no state label
  is not a triage candidate.
- Amends [ADR 0027](0027-bosun-triages-new-issues-and-decides-in-code-who-filed-them.md): bosun triages a
  second tracker, on which the developer is a Jira account, and code chooses the agent brief, a comment.
- Amends [ADR 0030](0030-discrete-decisions-may-be-put-to-a-cheap-model-under-a-budget.md): a run of a project
  whose tickets are Jira's puts nothing to a decision model.
