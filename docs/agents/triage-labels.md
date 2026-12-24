# Triage Labels

The skills speak in terms of five canonical triage roles. This file maps those roles to the actual label strings used in this repo's issue tracker.

| Label in mattpocock/skills | Label in our tracker | Meaning                                  |
| -------------------------- | -------------------- | ---------------------------------------- |
| `needs-triage`             | `needs-triage`       | Maintainer needs to evaluate this issue  |
| `needs-info`               | `needs-info`         | Waiting on reporter for more information |
| `ready-for-agent`          | `ready-for-agent`    | Fully specified, ready for an AFK agent  |
| `ready-for-human`          | `ready-for-human`    | Requires human implementation            |
| `wontfix`                  | `wontfix`            | Will not be actioned                     |

When a skill mentions a role (e.g. "apply the AFK-ready triage label"), use the corresponding label string from this table.

Edit the right-hand column to match whatever vocabulary you actually use.

`ready-for-agent` is what bosun picks from, never a lock: before working such a ticket by hand, `claim` it.

`bosun` can triage for a project that opts in ([`docs/bosun.md`](../bosun.md#triage)): its agent
sets `ready-for-agent` only on an issue filed by the maintainer or their agents, or one the
maintainer approved.

## Tier label

When triage makes an issue `ready-for-agent`, it also adds `tier:<name>`, `<name>` being a tier of
the worklog skill's `## Tiers` table (`tier:basic-implementation`, `tier:complex-implementation`).
bosun copies it onto the work item it creates ([ADR 0020](../adr/0020-harnesses-are-configured-agents-and-accounts-are-paced.md)).
No label leaves the item with no tier, which the worklog runs on `[tier_minimum] default`.
