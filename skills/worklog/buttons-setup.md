# Button setup (once per vault)

The ▶ buttons need the community **Shell commands** plugin
([docs](https://publish.obsidian.md/shellcommands)) and one command that runs
`worklog send`.

1. Turn on the plugin. Go to Settings → Community plugins, then install and enable
   **Shell commands**.
2. **Obsidian 1.13 or later:** the plugin's settings tabs are blank. This is
   [Taitava/obsidian-shellcommands#483](https://github.com/Taitava/obsidian-shellcommands/issues/483),
   and no release fixes it yet. Work around it with a CSS snippet:
   - put `.obsidian/snippets/shellcommands-tabs.css` in the vault, containing
     `.SC-tab-content { display: block; }`;
   - enable it in Settings → Appearance → CSS snippets. Reload the list if the snippet
     doesn't appear.

   Every tab's content then shows on one page, stacked. Delete the snippet once the bug
   is fixed in a release.
3. Create the custom variables `_date` and `_item`. Go to the plugin's settings, find the
   *Variables* section, and use *New custom variable*. If the name field already shows
   the `_` prefix, type only `date` and `item`.
4. Add the shell command. Go to the *Shell commands* section, use *New shell command*,
   and enter:

   ```sh
   PATH="/etc/profiles/per-user/$USER/bin:$PATH" worklog send {{vault_path}} {{_date}} {{_item}}
   ```

   If you pass `--config` or `--vault`, put them before `{{vault_path}}`: `worklog send`
   stops reading flags at the first positional argument, so `{{_date}}` and `{{_item}}`
   must never come first.

   Obsidian started from the Dock does not have the nix profile on `PATH`, so the
   prefix is what finds `worklog` and lets it find `rex`, which must be in the profile too.
   No environment variables of either are needed: each reaches its running server on its
   own.

   If jj signs commits with an SSH key held in an agent, also prefix
   `SSH_AUTH_SOCK="<your agent's socket>"`. Without it, `worklog send` fails at the
   commit with `No private key found`. Every app the Dock starts gets macOS's own
   `ssh-agent` socket. That agent holds no keys, and `launchctl setenv` cannot replace its
   socket: SIP keeps the agent running even when it is disabled. `ssh-keygen -Y sign`
   reads only `SSH_AUTH_SOCK`, never `IdentityAgent` in `~/.ssh/config`.
5. Pick an output channel. A notification works well: it shows `sent <id> to <workspace>`,
   or the reason it refused.

`worklog` finds the command's id by itself, in
`.obsidian/plugins/obsidian-shellcommands/data.json`. Once the command exists, and
with the `obsidian` surface on (`[dashboard] surfaces` in the config lists it, or is not set), every
record with a prompt that it writes carries its ▶ in its `run` property, which the dashboard shows.

## After `data.json` changes outside Obsidian

The plugin reads `data.json` only when it loads. The file can change while Obsidian runs:
by hand, by a nix or home-manager switch, or by sync. The buttons then keep running the
old command.

To load the new command, do one of these:

- go to Settings → Community plugins, then turn **Shell commands** off and on again;
- restart Obsidian.

Do this **before** you open the plugin's settings. Otherwise the plugin can write the old
command back over the file.

## Why the URI carries only a reference

The plugin runs a URI's command with no confirmation, and its own docs say its variable
escaping "cannot guarantee the escaping to be 100% secure". Any web page or email can
open an `obsidian://` link.

`worklog send` accepts `--config` and `--vault` only before the first positional argument,
and validates the vault, date and id. What keeps a forged link from setting flags is that
the Shell command puts `{{vault_path}}` before the URI's variables: keep any flag of your
own before `{{vault_path}}`, and never put `{{_date}}` or `{{_item}}` first. It reads the
prompt from your own record, and passes it to `rex` as an argument, never through a shell.
A forged link can only resend a prompt you already wrote.

An id may be followed by a choice, `--send-back` or `--publish-anyway`, for a run the publisher
refused. No other record takes one. A forged link can at most start a sandboxed run again on work
that was refused, or open a tab that asks you before it publishes.

It also refuses to type into an agent that is `blocked`, because there the text
could answer an approval prompt.
