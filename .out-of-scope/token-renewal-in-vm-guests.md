# Renewing tokens in a running `vm` guest

The host does not renew the tokens of a run in a `vm` guest. An agent that outlives its GitHub
token works on without it.

## Why this is out of scope

- The GitHub token is read-only and the publisher works on the host, so no work is lost. A long run
  only loses `gh` reads until its next launch, which mints again.
- The real runs of
  [#749](https://github.com/firefly-engineering/quartermaster/issues/749) reported no run that lost
  `gh` to an expired token.
- The harness gets its tokens as environment variables, which cannot change under a running
  process. Renewal would keep the token in a file in the guest for the life of the run, where today
  the launch wrapper deletes it before the harness starts.
- Only harnesses of kind `claude` run in a `vm`, and their model token lasts a year.

A run seen to fail because its GitHub token expired is the reason to reconsider. `worklog renew`,
which renews the tokens of runs in a playpen on another machine, is where to start.

## Prior requests

- [#755](https://github.com/firefly-engineering/quartermaster/issues/755): "Renew the tokens of a
  run in a vm guest"
