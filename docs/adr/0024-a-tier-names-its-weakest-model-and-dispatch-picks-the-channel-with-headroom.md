# A tier names its weakest model, and dispatch picks the channel with the most headroom

[ADR 0020](0020-harnesses-are-configured-agents-and-accounts-are-paced.md) routes each tier to
one harness and holds the tier while that harness's account is ahead of pace. A held tier waits
even when a stronger model has quota to spare, sometimes the same model through another
harness: agy serves Claude Opus 5.5 from its own "Claude and GPT models" pool, separate from
both the claude login and agy's "Gemini Models" pool. ADR 0020 deferred falling back to another
account as a quality call. We now make that call in config, with four layers:

- **A model** is a logical name for a model at an effort, such as `opus-high`. The developer
  lists models in one order, weakest first: that order is each model's **rank**.
- **A channel** is one way to run a model: a harness, the arguments that select the model on
  it, and the **quota** it draws on. A model has one or more channels.
  - The arguments differ by harness: agy takes `--model claude-opus-5-5-high`, with the
    effort in the id, while claude takes `--model claude-opus-5-5` and sets effort apart.
  - A harness keeps its kind, command, `trust_file` and the arguments every model shares. The
    channel's arguments follow them.
- **A quota** is an account's pool of usage windows: the claude login, or one `agy usage`
  group. A channel names its pool. Pools are never derived from `agy usage`'s group
  descriptions, which are prose.
- **A tier names its minimum model.** Any model ranked at or above it qualifies. A tier left
  unlisted, and an item with no tier, use the `default` minimum.

```toml
[[model]]                         # weakest first: the order is the rank
name = "gemini-carbon"
channels = [{ harness = "agy", args = ["--model", "gemini-4-carbon-medium"], pool = "Gemini Models" }]

[[model]]
name = "opus-high"
channels = [
  { harness = "claude", args = ["--model", "claude-opus-5-5", "--effort", "high"] },
  { harness = "agy", args = ["--model", "claude-opus-5-5-high"], pool = "Claude and GPT models" },
]

[tier_minimum]
default = "opus-high"
basic-implementation = "gemini-carbon"
```

**Resolving a dispatch.**

1. Take the qualifying models in rank order, weakest first.
2. For each, find its available channels. A channel is available when its quota's **slack** is
   0 or more. Slack is `max(elapsed / length + pace_margin, grace) - used`, taken over the
   quota's worst window. A window with no reset time does not limit it.
3. The first model with an available channel wins. Among that model's channels, the one with
   the largest slack wins. A channel whose quota reading is unknown is available, but ranks
   after every channel with a known reading. A tie goes to the channel listed first.

Going up a rank is how work moves to a stronger model, so tiers need no order of their own:
`research` and `troubleshooting` sit on no ladder, yet each still has a weakest acceptable
model.

**Where it applies.** Every send resolves this way: bosun's picks, batches and unblocks, and
▶, `prompt_send` and `task_dispatch`.

- bosun holds an item when no qualifying model has an available channel. The hold line names
  the tier and why each qualifying channel was unavailable.
- A dispatch the developer starts is never held. With no available channel, it takes the
  weakest qualifying model and, among its channels, the largest slack, and says the quota is
  ahead of pace.
- An agent is reused only for the same harness and the same model, since its model was set
  when it started.

**The record** keeps its tier, which says what the task needs, and gains `model` and `harness`,
which say what ran it. The dashboard shows when work ran above its minimum. An unblock reuses the
record's channel while it is available, and otherwise resolves again.

**A perimeter** fences a project's work to some accounts. A work repo, for example, must run only
on the work subscription, through a `claude-azentic` harness of its own account.

- A project lists the accounts its work may use as `accounts`. Resolution considers only channels
  whose harness draws on one of them, and still goes up ranks inside that set. Set on
  `projects."<owner>/*"`, it applies to all of the owner's repos; a repo's own entry overrides it.
- An account marked `reserved` (`[account.<name>] reserved = true`) is used only by projects
  that list it. Without this, a held personal tier would fall back onto the work quota.
- Config refuses a perimeter that leaves a tier with nothing to run on, naming the project and
  the tier. For each tier, some model at or above its minimum must have a channel inside the
  perimeter. A gap is a load error, never a silent hold.
- The perimeter binds every send, including the ones the developer starts. Quota is a
  preference the developer may override; the perimeter says which subscription pays. Inside
  it, what the developer starts is still never held.

## Why

The developer's real constraint is the weakest model good enough for a task, not a program.
Several programs serve the same model on separate quotas, so a tier tied to one harness leaves
paid-for capacity idle while work waits. A minimum model is the quality call ADR 0020 deferred,
written once per tier. Ranking models instead of tiers needs one ordered list. Picking the
weakest qualifying model first spends the strong models' quota only when the weak ones are
used up. Among the channels of one model, the largest slack evens out the spend across quotas.

## Considered options

- **An explicit per-tier fallback map** (`basic-implementation → complex-implementation`).
  Rejected: it chains harnesses, not models. It cannot use the same model on another quota,
  and it needs a fallback written for each tier.
- **Ordered tiers, each with a set of models.** Rejected: most tiers sit on no ladder. A tier
  could exclude a stronger model, but nothing needs that yet.
- **Pools derived from `agy usage`'s group descriptions.** Rejected: the model list is prose,
  and it names models by display name, not by id.
- **An unknown reading as unavailable.** Rejected: one status line that stops reporting would
  silently close a quota. It stays available, as under ADR 0020, but ranks last.
- **Holding a dispatch the developer starts.** Rejected: as under ADR 0020, what the developer
  starts runs. The only change is that it now takes the best channel.
- **A perimeter of harnesses or of quotas.** Rejected: the subscription that pays is the
  account. Harnesses are how it is reached, and quotas are its pools.
- **Inferring a reserved account from the projects that name it.** Rejected: naming an account
  in one project would silently close it to every other, an action at a distance.
- **Letting a dispatch the developer starts cross the perimeter.** Rejected: a perimeter is about
  who pays, not about pace, and the developer has no reason to break it by accident.
- **Rewriting the record's tier when a stronger model runs it.** Rejected: the tier says what
  the task needs, and that did not change. `model` records what ran it.

## Consequences

- Supersedes ADR 0020's tier-to-harness routing and its per-harness `pool`. Its pacing formula,
  its quota readings and its rule that what the developer starts is never held still stand.
  Supersedes ADR 0011's `[tiers]` map. Its tier list and the tier's default mode still stand.
- `[tiers]` and a harness's `pool` are removed. Config refuses each one and names its
  replacement. The built-in default is one model, `default`, with one channel: the
  `claude` harness with no arguments. `[tier_minimum]` names only `default`.
- **Escalation** raises the tier, so it now raises the minimum model.
- bosun's `quota-<account>` events become one per quota. The pulse shows each quota.
- The `rituals` tool returns models and their channels in place of `tiers`, so bosun can tell
  which quotas a tier draws on. A ritual scoped `harness:<name>` holds every channel on that
  harness.
- Records gain `model` and `harness`.
- The worklog's `[projects]` gains `"<owner>/*"` tables, as bosun's already has, and a project
  gains `accounts`. The worklog's config gains `[account.<name>]`, with `reserved`.
- A reserved account's Claude usage is read like any other: its own status line pipes into
  `worklog quota record --account <name>`.
