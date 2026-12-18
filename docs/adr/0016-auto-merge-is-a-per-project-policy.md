# Auto-merge is a per-project policy, and merges a whole stack at once

Status: proposed

bosun ([ADR 0015](0015-bosun-dispatches-and-merges-on-a-timer.md)) merges a PR stack with
no human when the project's policy in `bosun.toml` allows it. A project with no policy is
never auto-merged. A policy is deterministic gates, all of which every PR in the stack must
pass:

- every required check green, and the stack free of jj conflicts;
- no changed path matching the policy's `deny` globs, and, when it sets `allow`, every
  changed path matching one;
- at most `max_files` files and `max_lines` lines changed, per PR;
- no `no-automerge` label on the PR or its issue, and no PR of a `ready-for-human` issue;
- only stacks bosun dispatched: a head branch named for a ref its marker recorded.

A stack that passes is merged as one unit: `merge-async` on its top PR, which merges it and
everything beneath atomically. Each merge is written to the note as a Part, "Auto-merged",
listing each PR, its gates and the commit to revert.

## Why

GitHub refuses to merge one PR of a native stack (403), and merging bottom-first leaves the
rest of the stack to restack and re-run CI after each merge. Merging the top merges the
stack whole, the way the developer merges stacks by hand.

Gates are deterministic so a policy means the same thing every pass. The policy lives in
bosun's config, not in the repo, so a developer's risk appetite never lands in a shared
work repo.

## Considered options

- **Bottom PR only, then restack.** Rejected: refused by GitHub on a native stack, and slower.
- **An in-repo `.quartermaster.toml`.** Rejected: it publishes one developer's policy to a team.
- **A reviewer agent scoring risk.** Deferred. Claude Approvals (`.claude/approvals.yml`)
  may already give an AI-reviewed approval GitHub's own rules can gate on; evaluate it before
  building one.
- **A soak window with a veto.** Deferred until a project needs one.

## Consequences

- One PR failing a gate holds the whole stack for a human.
- bosun needs merge rights on the repo; that is a credential the developer grants per project.
- Agents still never merge: bosun is not an agent, and the ship and steward skills are unchanged.
