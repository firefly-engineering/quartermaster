# bosun triages new issues, and decides in code who filed them

bosun dispatches only `ready-for-agent` issues, so a new issue waited until the developer ran
`/triage` on it. The developer asked on 2026-12-24 for bosun to triage new issues itself and bring
up only those that need a decision
([#492](https://github.com/firefly-engineering/quartermaster/issues/492)).

A triage agent labels and comments, so it runs unsandboxed, in the project's session, with GitHub
write access. It reads issue text that anyone may have written. So (decided with the developer):

- **The agent may settle only the developer's own issue.** It may set `ready-for-agent`, or close
  a duplicate or an implemented request, only on an issue filed by the developer or their agents.
  An outside reporter's ends as a question with the proposed brief.
- **Who is the developer is decided in code**: the login `gh` is authenticated as, or one listed
  in `[triage] trusted_authors`. The agent is told the result. With no login to compare against,
  bosun triages nothing.
- **No text of an issue goes into a prompt.** The agent gets the URL. The only comments quoted are
  trusted logins', each line marked, and only they, or the record's own summary, count as the
  developer's answer. Another login's comment can start a new triage, and answers nothing.
- **A comment by anyone else also takes the settled end away** from a developer's issue until the
  developer answers, since its text could reach the agent brief.
- **Agent and developer share a login**, so the triage disclaimer marks the agent's comments, and
  what is new is what follows the last of them.
- **A finished triage is no claim on its issue.** One ref has one record
  ([ADR 0021](0021-work-items-are-records-and-the-day-is-a-journal.md)), so a `DONE` record of
  kind `triage` reopens: as the issue's work for the dispatch pass and `claim`, or for another
  triage.
- **A stalled triage reopens too**, by hand only. Two in a row in a project that end stalled with
  no comment stop its triage, so that an agent that cannot work is not fed the backlog.

## Consequences

The rule is in the prompt. The agent holds a token that can label any issue, so an agent that
follows an injected instruction can still set `ready-for-agent`; bosun cannot tell that label from
the developer's, who has the same login. Closing this needs an agent that cannot write the tracker
and reports instead, as a sandboxed worker does
([ADR 0025](0025-a-fresh-dispatch-can-run-inside-a-playpen-sandbox-and-publishing-stays-outside.md)).
The implementing agent also reads the issue and its comments, which this rule does not cover.

## Amendment, 2026-12-25: an agent per triage

"In the project's session" means in the project's workspace and checkout, with an agent of its own
there ([#591](https://github.com/firefly-engineering/quartermaster/issues/591)). A session send
reuses an idle agent, so one agent triaged issue after issue: it carried each issue's untrusted
text, and the developer's answers, into the next triage, and each later triage paid for the
earlier ones' context. Now each triage starts an agent, which stays while its record waits on the
developer and is sent the answer; `refresh` closes its tab once the triage is over, or once the
record no longer uses it ([#610](https://github.com/firefly-engineering/quartermaster/issues/610))
([spec §9.1](../spec.md#91-the-button-and-worklog-send)).

Amended by [ADR 0034](0034-jira-is-a-tracker-and-a-ticket-stays-in-its-project.md): bosun triages Jira tickets
too. There the developer is a Jira account, told by its id, and the agent brief is a comment that code
chooses by who wrote it.

## Amendment, 2027-01-01: no preflight hold

A triage is held by no preflight—neither an environment's nor the harness's own entry
([#834](https://github.com/firefly-engineering/quartermaster/issues/834)). The preflight checks the
sandboxed launch under the timer's `PATH`, whereas a triage agent works unsandboxed in the
project's session and starts in the project's shell, with that shell's `PATH`; if its program is
missing there, the spawn fails, backs off and raises the `triage` event.
