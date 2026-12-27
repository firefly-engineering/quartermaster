# A run goes through stages, and every loop is counted in code

A sandboxed **run** went from one worker's report straight to the **publisher**. An optional
reviewer ([ADR 0025](0025-a-fresh-dispatch-can-run-inside-a-playpen-sandbox-and-publishing-stays-outside.md),
`publish.review`) could only approve or refuse it: nothing went back to the worker, and the
developer's review was the first place a second opinion changed the code. So (decided with the
developer, 2026-12-25):

- **A run goes through stages, in order: implement, rework, review, respond, publish.** A stage is
  which agent's turn it is. The record keeps it as `stage`, beside `phase`
  ([ADR 0028](0028-a-runs-phase-is-stored-on-its-record-and-one-module-owns-it.md)), with one
  record for the whole run. The run module moves a run to its next stage during a reconcile; bosun
  still decides only which issues start.
- **Rework runs once.** A new agent in a new checkout gets the issue, the first implementation
  read-only and the `lessons` its report gave, and writes its own. Its result replaces the first,
  unless it reports that the first is better and should be kept. No agent judges between the two.
- **Review recommends; it no longer gives a verdict.** The reviewer reads the final implementation
  in a read-only sandbox with no route to GitHub, as before, against the project's design
  documents as trunk has them, never the run's branch. It writes recommendations, each
  `blocking` or `advice`. This replaces `publish.review`'s approve or refuse.
- **Respond answers them.** A new agent in the run's checkout gets the recommendations as a file
  and, for each, changes the code or says why not. Advice may be declined; a blocking one may not.
- **Every loop is counted in code, and a run only moves forward.** Rework is a stage, so it cannot
  repeat. Review rounds are a counter on the record with a cap, two by default. A round that
  recommends nothing new ends the loop. The last round is not followed by a respond, so nothing is
  published that no review read. No agent decides whether another round is due.
- **At the cap, open advice is published; an open blocking recommendation stops the run** as
  `refused`, waiting on the developer, whom `worklog publish --force` still obeys.
- **Recommendations are hostile input.** The reviewer read code anyone may have written. They
  cross as a file of a strict shape (a bounded count and length, a class, a file and a line), never
  inside a prompt, and are rendered into the PR body as a report's text is.
- **The stages are a project's choice**, with a tier each and a label that opts an issue out. A run
  holds one dispatch slot while an agent of any stage runs, and none between stages. A rework's
  report supersedes the first implementation's follow-ups, unless the first is kept or the rework is
  refused, because a rework replaces the work; a response's report adds to those of the
  implementation it answers, because a response amends it (amended 2026-12-26,
  [#630](https://github.com/firefly-engineering/quartermaster/issues/630)). A run that ends on a
  question or stuck goes no further. A batch is reviewed as one run and is not reworked.

## Considered options

- **A judge picks between the first implementation and the rework.** A third agent, and a second
  place a loop could start.
- **Review before rework.** It reads code that is about to be rewritten.
- **One record per stage.** The dashboard would show a ticket several times, and the counters
  would have no single home.
- **bosun advances the stages.** The run module is already the phase's only writer and starts the
  reviewer; a second driver would have to agree with it.
- **Keep the verdict beside the recommendations.** Two reviewers' outputs to reconcile; a
  `blocking` recommendation is the verdict's refusal.

## Consequences

- A ticket with every stage on costs about three to four agent runs in place of one. Rework is the
  largest part, and is built last.
- The PR body lists each recommendation and what was done with it, so the developer's review
  starts from the agents' disagreement, not from nothing.
- `publish.review` and the verdict file go; a project that set it gets the review stage.

## Amendment: the last review only blocks (2026-12-26)

The first live runs showed what "at the cap, open advice is published" costs. The last review is
never answered, so every `advice` it gives is printed in the PR body as open: ten on
[#663](https://github.com/firefly-engineering/quartermaster/pull/663), six on
[#666](https://github.com/firefly-engineering/quartermaster/pull/666). It reads as advice ignored,
when nobody was asked. And a later reviewer does not converge: it finds new advice once the first
is answered. So (decided with the developer):

- **A review that follows a response and is the run's last gives `blocking` recommendations only.**
  Its job is to say whether the run may be published: it checks the answers the earlier rounds
  got and anything that must stop the run. It is told so.
- **The rule is the publisher's, not the reviewer's.** An `advice` in such a review is not kept:
  not on the record, not in the PR body. The record keeps how many were left out.
- **A project's only review keeps both classes** (`rounds = 1`): it answers no earlier round, and
  its advice is the only advice the developer gets.

Considered and not taken: printing the last round's advice under its own heading (the look is
fixed, the pile stays), and filing it as a follow-up issue per PR (an issue to triage for every
run). Either may come back once it is known how much of that advice mattered.

## Amendment: the reviewer reads for design and runs nothing (2026-12-26)

On the same first day the reviewers ran tests and wrote probes, and most of what they recommended
was edge-case bugs found by execution. Tests, formatting and lint are the implementer's gates and
CI's. So (decided with the developer,
[#671](https://github.com/firefly-engineering/quartermaster/issues/671)):

- **The review is of the design, by reading.** The worklog skill lists what the reviewer looks for
  and what it leaves to the gates. What makes an item `blocking` is unchanged.
- **The sandbox takes the project's tools away; the skill's rule covers the rest.** A reviewer's
  policy holds no devshell, the project's or an `always` one: only what its harness needs. It is
  no barrier to execution: the shell, and whatever interpreters and build tools the OS ships in
  its own directories, still run.
- **It is given the glossary.** `GLOSSARY.md` joins the default `docs`, since the terms are among
  what it judges against.
- **Its default tier is `quality-review`**, in place of the `security-review` of
  [ADR 0025](0025-a-fresh-dispatch-can-run-inside-a-playpen-sandbox-and-publishing-stays-outside.md).

## Amendment: a conflict with trunk goes back before the review (2026-12-27)

A run whose line conflicted with trunk's head was published on its old base, and its PR opened red,
for bosun's unblock pass to hand to a worker later
([#746](https://github.com/firefly-engineering/quartermaster/issues/746)). So:

- **The check sits after the rework and before the review**, and again before the publish, as trunk
  may move while a reviewer reads. A rework is written from trunk, so an earlier check would be of
  commits it replaces; a later one would spend a review on commits about to be rewritten.
- **It is no stage.** The publisher sends the run back to its worker, as the developer may a refused
  one, and it starts again at implement, without a rework. A review already answered begins a new loop.
  The run's outcome is written by the claim that sends it back, with the check and the apply of
  [ADR 0028](0028-a-runs-phase-is-stored-on-its-record-and-one-module-owns-it.md): a write before it
  would leave a run refused, and waiting on the developer, whenever the dispatch fails.
- **The loop is counted in code**: `conflict_round` on the record, capped by `publish.conflict_rounds`, two by
  default. At the cap the run is published as before, and the unblock pass remains the net.
