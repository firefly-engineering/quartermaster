# Ritual examples

Worked `[[rituals]]` entries ([spec §3](spec.md#3-configuration),
[ADR 0019](adr/0019-rituals-keep-agents-unblocked.md)) for the logins agents most often stall on.
None is a default: copy the ones for the tools you use into your `worklog.toml`, and change the
scope to match your setup. A `harness:<name>` scope must name a harness in your `[harness]`
table; a `project:` scope here uses the placeholder `acme/infra`.

A check runs with no shell, so an example that needs a pipe, an exit-code test or an environment
variable runs `sh -c`. It sets the variable for its own child only, never in quartermaster's
environment. Its standard output is discarded and the first line of its standard error becomes
the item's summary, so each script below prints a one-line reason on stderr when it is due.

A check runs with the `PATH` of the timer that runs `bosun tick`, not your shell's: the
home-manager profile's `bin`, then the `extraPath` entries of `programs.quartermaster.bosun`,
then `/usr/bin:/bin:/usr/sbin:/sbin` and NixOS's `/run/current-system/sw/bin`
([bosun packaging](bosun.md#packaging)). A tool installed elsewhere, Homebrew's
`/opt/homebrew/bin` for instance, must be added to `extraPath`, or the check reads as due with
`command not found` (exit non-zero means due) and bosun holds the dispatches its scope covers.

## Claude Code

`claude auth status --json` exits 1 when logged out and otherwise prints `loggedIn` and
`loginExpiresAt`, an ISO time in UTC with milliseconds (`2026-12-26T19:10:23.001Z`). The CLI
refreshes its access token itself, but using it does not push `loginExpiresAt` back: the login
lapses on that date whatever you do. This check is due a day before it.

```toml
[[rituals]]
name   = "claude-login"
scope  = "harness:claude"
check  = ["sh", "-c", '''claude auth status --json | jq -e '.loggedIn and ((.loginExpiresAt[:19] + "Z" | fromdate) > now + 86400)' >/dev/null || { echo "claude: login expires within a day" >&2; exit 1; }''']
action = ["claude", "auth", "login"]
```

- **Due:** logged out, or `loginExpiresAt` less than 24 hours away (change `86400` for more
  notice).
- **Action:** `claude auth login` signs in through the browser.
- **Caveats:** jq's `fromdate` takes only `%Y-%m-%dT%H:%M:%SZ` and refuses the milliseconds, so
  the check cuts the time to its first 19 characters and adds the `Z` back. The check needs `jq`
  on `PATH`. The JSON also holds your email address and organisation: read only the two fields,
  and never log the whole object.
- **Sources:** [CLI reference](https://code.claude.com/docs/en/cli-reference),
  [authentication](https://code.claude.com/docs/en/authentication),
  [jq's date functions](https://jqlang.org/manual/#dates).

## Antigravity CLI

Gemini models run through Antigravity's CLI, `agy`. `agy login --status` checks the stored login
and exits: 0 when signed in, 1 otherwise. It sends no model request, so it spends no quota and
is cheap to run on every `refresh` and `bosun tick`.

The harness scope needs a `[harness.agy]` table (`kind = "antigravity"`, `command = "agy"`) in
your config. A harness scope names a harness, not a kind: with `[harness.fast]` and `[harness.deep]`
both of kind `claude`, `harness:deep` gates only the tiers whose qualifying channels all run on `deep`.

```toml
[[rituals]]
name   = "antigravity-login"
scope  = "harness:agy"
check  = ["agy", "login", "--status"]
action = ["agy", "login"]
```

- **Due:** `agy login --status` exits 1: signed out. Its standard output, which names the
  account, is discarded.
- **Action:** `agy login` signs in through the browser; `agy login --no-browser` prints the URL
  instead, for a machine with none.
- **Caveats:** the check reads the stored login and asks no server, so a server-side revocation
  (a revoked grant, a password change) shows only when a request fails, not here.

## gcloud

`gcloud auth print-access-token --quiet` exits non-zero when the active account needs
reauthenticating; `--quiet` stops it prompting. `gcloud auth application-default
print-access-token --quiet` does the same for Application Default Credentials (ADC), which
client libraries and Terraform use. They are separate logins, so each is its own ritual; keep
only the ones you use.

```toml
[[rituals]]
name   = "gcloud"
scope  = "project:acme/infra"
check  = ["gcloud", "auth", "print-access-token", "--quiet"]
action = ["gcloud", "auth", "login"]

[[rituals]]
name   = "gcloud-adc"
scope  = "project:acme/infra"
check  = ["gcloud", "auth", "application-default", "print-access-token", "--quiet"]
action = ["gcloud", "auth", "application-default", "login"]
```

- **Due:** gcloud cannot hand out an access token without a new login, or ADC is not set up.
  Its first stderr line, such as `ERROR: (gcloud.auth.print-access-token) There was a problem
  refreshing your current auth tokens: Reauthentication failed. cannot prompt during
  non-interactive execution.`, becomes the summary.
- **Action:** `gcloud auth login`, or `gcloud auth application-default login`, in the browser.
- **Caveats:** **stdout is the token.** quartermaster discards it; when you run the check by
  hand, discard it too (`>/dev/null`). A Google Workspace reauthentication policy (1 to 24 hours
  from login) is invisible to gcloud until it bites, and a cached access token keeps the check
  passing for up to an hour after the session has ended. Use a `global` scope instead if every
  project needs gcloud.
- **Sources:** [`gcloud auth print-access-token`](https://cloud.google.com/sdk/gcloud/reference/auth/print-access-token),
  [`gcloud auth application-default print-access-token`](https://cloud.google.com/sdk/gcloud/reference/auth/application-default/print-access-token),
  [session length for Google Cloud](https://support.google.com/a/answer/9368756).

## Verification

Every check was run once, read-only, on 2026-12-18 on macOS, standard output discarded and no
login, logout or config change:

| Check | Version | Exit | Meaning |
|---|---|---|---|
| `claude-login` | Claude Code 2.1.352, jq 1.8.2 and 1.7.1 | 0 | logged in, `loginExpiresAt` eight days away; the same script with ten days' notice exited 1, and `fromdate` on the raw value failed as above |
| `antigravity-login` | agy 1.6.0 | 0 | signed in, so not due |
| `gcloud` | Google Cloud SDK 592.0.0 | 1 | due: reauthentication required |
| `gcloud-adc` | Google Cloud SDK 592.0.0 | 0 | ADC token available |

`ritual_examples_test.go` in `worklog/internal/config` loads every TOML block on this page
through the config loader.
