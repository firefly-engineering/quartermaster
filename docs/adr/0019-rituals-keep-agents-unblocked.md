# Rituals: declared checks for what only the developer can renew

Some things only the developer can do, and agents stall when they lapse: a harness's login, a
cloud CLI's daily reauthentication. A **ritual** declares one in `worklog.toml`:

```toml
[[rituals]]
name    = "gcloud"
scope   = "project:acme/infra"          # or "harness:<name>", or "global"
check   = ["gcloud", "auth", "print-access-token", "--quiet"]
action  = ["gcloud", "auth", "login"]   # or a sentence, for a step only a browser can take
timeout = "30s"                         # optional; 30s by default
```

- **Check.** An argv, run directly with its stdout discarded: exit 0 means fine, anything else
  or a timeout means due. "Expires soon" is the check's to say, as in a shell one-liner over
  `claude auth status --json`. There are no built-in check kinds and no cadence field.
- **Who runs it.** `worklog note rituals` runs every check and keeps the note's new top-level
  `## Rituals` section: one `ritual-<name>` item per due ritual, moved to `DONE` once its check
  passes. `refresh` runs the same code, and `bosun tick` calls the verb first.
- **Surfacing.** `attention` lists open ritual items. An item's ▶ opens a rex tab running its
  `action`; a sentence action has no ▶.
- **Gate.** While a ritual is due, bosun dispatches nothing its scope covers: a harness's
  tiers, a project, or everything.
- **Never unattended.** quartermaster never runs an action itself and never holds a
  credential.

## Why

A check that asks whether the credential still works beats a timer, and one exit-code contract
covers every tool without quartermaster parsing any of them. Of the developer's tools, only
Claude Code exposes an expiry (`loginExpiresAt`); Gemini CLI and gcloud say only "already
invalid", so a built-in kind per tool would be a parser per tool, and one developer's tools
made into defaults. One section holds every ritual, because a ritual is the developer's
environment, not a project's work. Calling the verb from bosun keeps one declaration and a fresh
gate on every tick, written through the worklog CLI ([ADR 0015](0015-bosun-dispatches-and-merges-on-a-timer.md)).

## Considered options

- **Built-in check kinds with `warn_before`.** Rejected for the reasons above.
- **Rituals in each project's *Your actions*.** Rejected: harness and global rituals have no
  project, and splitting one concept across two places costs more than it shows.
- **Declared in both configs, checked by both tools.** Rejected: two declarations drift.
- **Running a non-interactive action unattended.** Rejected: it would make quartermaster a
  holder of credentials.

## Consequences

- The docs carry curated, worked checks for Claude Code, Gemini CLI and gcloud, with each one's
  caveats: Gemini's check costs a model request; a cached gcloud token can pass for up to an hour
  after its session ends; never print a token.
- `attention` gains a `ritual` kind; amends [ADR 0018](0018-attention-reads-triage-and-events-from-the-note.md).
