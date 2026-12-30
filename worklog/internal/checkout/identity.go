package checkout

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
)

// Identity reads the developer's user.name and user.email from jj, for the commits of a run of project
// inside a boundary. A jj project queries the repository, so repo-scoped config applies. A git project
// (jjRepo false) queries jj's user config outside any repository, in outside, rather than git's config,
// because the publisher publishes git projects through its own jj repository in the state directory and
// signs and sets authorship with the developer's jj user identity (ADR 0025).
// Under a GitHub identity (host.Identity, as hosttools.Tools.For gives it) they are that one's.
func Identity(ctx context.Context, host hosttools.Tools, project, outside string, jjRepo bool) (name, email string, err error) {
	if who := host.Identity; !who.Default() {
		return who.UserName, who.Email, nil
	}
	get := func(key string) (string, error) {
		dir, args := outside, []string{"config", "get", key}
		if jjRepo {
			dir, args = project, append([]string{"-R", project, "--ignore-working-copy"}, args...)
		}
		if host.JJ == nil {
			return "", command.NotFound("jj")
		}
		v, err := host.JJ(ctx, dir, args...)
		if err != nil {
			return "", fmt.Errorf("the jj identity of a sandboxed run: %w", command.Failure("jj", args[:3], err))
		}
		return strings.TrimSpace(string(v)), nil
	}
	if name, err = get("user.name"); err != nil {
		return "", "", err
	}
	if email, err = get("user.email"); err != nil {
		return "", "", err
	}
	return name, email, nil
}

// JJConfig is the jj config of a run inside a boundary: the developer's identity and unsigned commits,
// since no key is reachable there.
func JJConfig(name, email string) ([]byte, error) {
	var b bytes.Buffer
	err := toml.NewEncoder(&b).Encode(map[string]any{
		"user":    map[string]string{"name": name, "email": email},
		"signing": map[string]string{"behavior": "drop"},
	})
	return b.Bytes(), err
}

// gitEscaper escapes the characters git-config(1) interprets inside a double-quoted value; UTF-8
// passes through verbatim.
var gitEscaper = strings.NewReplacer(
	`\`, `\\`,
	`"`, `\"`,
	"\n", `\n`,
	"\t", `\t`,
	"\b", `\b`,
)

// GitConfig is JJConfig for git, of a git project.
func GitConfig(name, email string) []byte {
	return fmt.Appendf(nil, "[user]\n\tname = \"%s\"\n\temail = \"%s\"\n[commit]\n\tgpgsign = false\n",
		gitEscaper.Replace(name), gitEscaper.Replace(email))
}

// ClaudeOnboarded, ClaudeProjects and ClaudeTrustAccepted are keys of claude's .claude.json.
// ClaudeOnboarded, when true, has claude start with no onboarding;
// ClaudeProjects[<dir>][ClaudeTrustAccepted], when true, marks the folder at <dir> trusted so claude
// starts without its folder-trust dialog (confirmed against claude 2.1.220).
const (
	ClaudeOnboarded     = "hasCompletedOnboarding"
	ClaudeProjects      = "projects"
	ClaudeTrustAccepted = "hasTrustDialogAccepted"
)

// bypassFlags are claude's arguments that start it with every permission bypassed, which asks
// for a consent on first use.
var bypassFlags = []string{"--dangerously-skip-permissions", "--permission-mode=bypassPermissions"}

// ClaudeSettings is the settings.json of a claude started unattended with args inside a boundary: it
// gives the consent of bypassed permissions only when args ask for that mode.
func ClaudeSettings(args []string) ([]byte, error) {
	settings := map[string]bool{}
	for i, a := range args {
		if slices.Contains(bypassFlags, a) || a == "--permission-mode" && i+1 < len(args) && args[i+1] == "bypassPermissions" {
			settings["skipDangerousModePermissionPrompt"] = true
		}
	}
	return json.MarshalIndent(settings, "", "  ")
}
