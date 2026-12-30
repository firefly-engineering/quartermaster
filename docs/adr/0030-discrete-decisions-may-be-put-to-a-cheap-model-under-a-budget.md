# Discrete decisions may be put to a cheap model, under a budget

Some of what the worklog decides about a **run** is a judgement with a few possible answers:
whether a ticket is worth the rework **stage**, whether a review round brought nothing new
([ADR 0029](0029-a-run-goes-through-stages-and-every-loop-is-counted-in-code.md)). Code can only
approximate those, and asking a working agent spends the strongest model on a yes or no. So
(decided with the developer, 2026-12-25):

- **A decision is one fixed question with fixed options**, put to a model that returns a
  probability for each. The module returns an option or nothing, never text. Each decision has a
  threshold in the config; below it, and whenever no model answers, **the code's default applies**.
- **It is optional and off by default.** With no backend configured the worklog behaves as if the
  module did not exist. Nothing may depend on it.
- **Two backends, one question format.** Gemini Decision 2, through its API, billed per token
  against the developer's cloud credits; and a one-shot of a small Claude model on the
  subscription, started with no tools, no MCP servers and a fixed output shape. The API key comes
  from a configured command and is never kept.
- **Each backend has a cap counted in code**: dollars a month for the API, from the tokens sent;
  calls a day for the one-shot. A cap reached is the code's default, and a line on the tick.
- **A decision never opens a gate or lengthens a loop.** Its input is hostile (an issue's text, a
  worker's diff), so its answer may be steered: it may only skip an optional stage or end a loop
  early. Whether a run is published, refused or reviewed again stays in code. Text of a private
  tracker is never sent.
- **Every decision is kept on the record** (the question, the answer, its probability, the
  backend), and named in the PR body where it changed the run's path.

## Considered options

- **Let the working agent decide.** It already has the context, but it is the party the decision
  is about, and it costs the strongest model.
- **Gemini Decision 2 only.** It would make a service billed per token a requirement for anyone
  wanting the feature. The second backend keeps a subscription enough.
- **Decide the next stage with it.** ADR 0029 counts every loop in code; a steerable answer must
  not be what continues one.

## Consequences

- The first two decisions are "worth reworking" and "nothing new"; an issue's tier stays with
  triage.
- A wrong answer costs quota or a skipped rework, and is visible on the record.
- This is the suite's first paid, per-token dependency. It is bounded by its cap and by being off
  until a developer configures it.
- Amended by [ADR 0034](0034-jira-is-a-tracker-and-a-ticket-stays-in-its-project.md): a run of a Jira
  ticket, or of any project whose tickets are Jira's, puts nothing to a model: each decision's default applies.
