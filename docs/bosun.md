# bosun

bosun is the suite's second tool ([ADR 0009](adr/0009-quartermaster-is-the-suite.md)): it
feeds agents and merges on a timer, one pass at a time
([ADR 0015](adr/0015-bosun-dispatches-and-merges-on-a-timer.md)). It is off unless installed and
enabled. This page specifies what exists; the pass itself arrives with the epic's later
tickets ([#185](https://github.com/firefly-engineering/quartermaster/issues/185)).

It lives apart from `docs/spec.md`, which specifies the worklog.

## Commands

| Command | Does |
|---|---|
| `bosun version` | prints the version |
| `bosun tick [--config <file>]` | runs one pass |

`tick` loads the config, then takes the pass lock. The pass itself does nothing yet.

## The pass lock

`tick` takes an exclusive, non-blocking `flock` on `pass.lock` in bosun's state directory,
`~/.local/share/quartermaster/bosun/` (created if missing). A `tick` that finds the lock held
prints `bosun: another pass is running; nothing to do` and exits 0, since the timer fires
again. The lock is the open descriptor's, so the OS frees it when its holder dies. The
worklog's lock (spec §7) waits up to a timeout; bosun's never waits, so the two share no code.

## Configuration

`$XDG_CONFIG_HOME/quartermaster/bosun.toml` (`~/.config/...` when unset); `--config <file>`
replaces it and must exist. A missing default file is not an error. Built-in defaults are
neutral. An unknown key is a load error, as in the worklog's config (spec §3). The skeleton
has no keys yet.

`main` resolves the config path and the state directory; no package reads the environment or
the cwd.

## Packaging

The flake exports `packages.<system>.bosun` and the overlay attribute `bosun`; `worklog`
stays the default package. Both come from `nix/package.nix`, which builds the one named by
`pname` from a shared `vendorHash`.

`homeManagerModules.default` also provides `programs.quartermaster.bosun`:

```nix
programs.quartermaster.bosun = {
  enable = true;
  package = …;       # default: this flake's
  interval = 300;    # seconds between passes; required, no default
  settings = { };    # → quartermaster/bosun.toml
};
```

`interval` is whole seconds: launchd's `StartInterval` takes nothing else, and one number
gives both platforms the same schedule. It has no default (built-in defaults stay neutral), so
`enable = true` without it fails evaluation with an assertion. The module installs, on darwin,
a launchd agent running `bosun tick` every `interval` seconds, logging to
`~/.local/share/quartermaster/bosun/tick.log`; on Linux, a systemd user service (`Type=oneshot`)
and a timer (`OnBootSec` and `OnUnitActiveSec` of `interval`).
