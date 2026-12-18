# Refs are `owner/repo#N`

One note spans several projects, so an integer issue id is ambiguous. Every ref the server
handles is `owner/repo#N`. A config entry maps each `owner/repo` to its checkout path and
the label of its herdr workspace.

## Consequences

- A bare `#N` is accepted only where the project is already in scope, such as inside a
  project section.
- In the note, refs render as full links, as the skill already requires. The label names the
  repo, `[<repo>#N]`, even in its own project: a bare number is as ambiguous to the reader.
- Amended by [ADR 0013](0013-linear-is-a-second-tracker.md): a ref may also be a Linear
  ref, `<workspace>/<TEAM>-<N>`. A project stays keyed by `owner/repo`.
