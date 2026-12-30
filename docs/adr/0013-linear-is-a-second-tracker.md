# Linear is a second tracker; a Linear ref is `<workspace>/<TEAM>-<N>`

The developer's professional projects track their work in Linear, and the personal ones in
GitHub Issues. Spec §1 made "any issue tracker other than GitHub" a non-goal, and
[ADR 0007](0007-refs-are-owner-repo-number.md) made every ref `owner/repo#N`. Both give way:

- A ref is either a GitHub ref, `owner/repo#N`, or a Linear ref, `<workspace>/<TEAM>-<N>`:
  the workspace's URL key, then the issue's identifier (`acme/ENG-412`). The two never
  collide: only a GitHub ref has a `#`.
- In the note, a Linear ref renders as a link labelled with its identifier,
  `[ENG-412](https://linear.app/acme/issue/ENG-412)`, and the parser reads only the URL, as
  it does for GitHub.
- A **project** stays keyed by `owner/repo`: it is a checkout, and code lives on GitHub
  whatever tracks its work. A Linear issue belongs to the project whose section holds its
  work item. Config maps a project to the Linear team (and, optionally, the Linear project)
  whose issues the tools may pick up for it.
- A tracker is an interface with two implementations, behind every call `refresh`,
  `task_dispatch` and the dispatcher make: read an issue's state and body, list the
  `ready-for-agent` issues, comment, and set a label or state.
- The Linear client speaks Linear's GraphQL API with the standard library: no dependency.
  Its API key comes from a command named in config (`api_key_command`), run by `main`, never
  from the environment and never written in config.

## Why

Two trackers exist today, so the interface has two callers' worth of shape, not a guess.
Keying projects by repo keeps everything that touches a checkout (dispatch, workspaces,
PRs, auto-merge) unchanged: only the ref and the issue's state come from Linear. Including
the workspace in the ref keeps a ref unambiguous across Linear workspaces, as ADR 0007 kept
it unambiguous across repos.

## Considered options

- **A bare `ENG-412`.** Rejected: ambiguous once a second Linear workspace is configured,
  the same reason ADR 0007 rejected a bare `#N`.
- **A project keyed by Linear team.** Rejected: one team ships from several repos, and a
  dispatch needs a checkout.
- **Linear through its MCP server.** Rejected: `refresh` and the dispatcher run without an
  agent; they need a client in the binary.

## Consequences

- A `fresh` dispatch of a Linear ref names its checkout, jj workspace and branch after the
  lowercased identifier (`eng-412`), so Linear's GitHub integration links its PRs: Linear
  links a PR whose branch name includes the issue ID
  ([Linear docs](https://linear.app/docs/github)). Those docs do not say the match ignores
  case, but Linear's own suggested branch names (`Issue.branchName`) are lowercased, as
  `ffe-20-phase-5-…` for `FFE-20`, read from a real workspace: the lowercase form is Linear's
  own, so dispatch relies on it.
- `refresh` maps a Linear issue's workflow-state type: `completed` is evidence for `DONE`,
  `canceled` for `DROPPED`. Every other type proves nothing on its own.
- The triage labels (`ready-for-agent`, `ready-for-human`, …) are the same strings in both
  trackers.
- An issue read carries one PR fact, that the ref names a PR and whether it merged: a
  note links an issue and a PR alike, so `refresh` cannot tell which from the ref. CI,
  review and merging stay outside the interface.
- Amends ADR 0007 and spec §1.
- Amended by [ADR 0017](0017-a-project-may-have-a-private-tracker.md): a project has one shared
  tracker, and may have a private one.
- Amended by [ADR 0034](0034-jira-is-a-tracker-and-a-ticket-stays-in-its-project.md): Jira is a third
  shared tracker, whose refs start with `jira:`.
