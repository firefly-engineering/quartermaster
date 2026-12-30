package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/identity/identitytest"
)

const identityWork = "[identity.work]\ngh_config_dir = \"~/gh-work\"\nname = \"Octo\"\nemail = \"o@w.example\"\nsigning_key = \"~/.ssh/work.pub\"\n"

func TestLoadIdentity(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	other := strings.ReplaceAll(identityWork, "work", "other")
	other = strings.Replace(other, `"~/.ssh/other.pub"`, `"ssh-ed25519 AAAA"`, 1)
	body := identityWork + other + "github_minter = [\"mint\"]\n[projects.\"acme/*\"]\nidentity = \"work\"\n" +
		"[projects.\"acme/oss\"]\nidentity = \"other\"\n[projects.\"acme/app\"]\nworkspace = \"w\"\n[projects.\"acme/mine\"]\nidentity = \"\"\n[projects.\"o/r\"]\nworkspace = \"w\"\n"
	cfg, err := Load(Options{Home: home, Config: write(t, body)})
	if err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string]string{"acme/*": "work", "acme/app": "work", "acme/unlisted": "work", "acme/oss": "other", "acme/mine": "", "o/r": "", "x/*": ""} {
		if got := cfg.IdentityOf(repo).Name; got != want {
			t.Errorf("%s is %q's, want %q", repo, got, want)
		}
	}
	if w := cfg.Identity["work"]; w.GHConfigDir != filepath.Join(home, "gh-work") || w.SigningKey != filepath.Join(home, ".ssh/work.pub") {
		t.Errorf("work = %+v", w)
	}
	if o := cfg.Identity["other"]; o.SigningKey != "ssh-ed25519 AAAA" || len(o.GitHubMinter) != 1 {
		t.Errorf("other = %+v", o)
	}
	// The directories need not be there to load; CheckIdentities names each key whose identity has none.
	if errs := cfg.CheckIdentities(); len(errs) != 3 {
		t.Errorf("identities: %v, want a login for each key that names one, and work's signing key", errs)
	}
	identitytest.Login(t, filepath.Join(home, "gh-work"), "octo")
	key := filepath.Join(home, ".ssh/work.pub")
	if errs := cfg.CheckIdentities(); len(errs) != 2 || errs[0].Error() != `projects."acme/*": identity work: its signing_key `+key+" does not exist" {
		t.Errorf("identities: %v, want the signing key of acme/*, and acme/oss's login", errs)
	}
	if err := os.MkdirAll(filepath.Dir(key), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if errs := cfg.CheckIdentities(); len(errs) != 1 || !strings.HasPrefix(errs[0].Error(), `projects."acme/oss": identity other: `) {
		t.Errorf("logins: %v, want acme/oss's alone", errs)
	}
}

func TestLoadIdentityErrors(t *testing.T) {
	t.Parallel()
	for want, body := range map[string]string{
		`projects."o/r".identity "x": no [identity.x]`: "[projects.\"o/r\"]\nidentity = \"x\"\n",
		"identity.work.signing_key is not set":         strings.Replace(identityWork, "~/.ssh/work.pub", "", 1),
		"identity.work.email is not set":               strings.Replace(identityWork, "o@w.example", " ", 1),
		"identity.work.name holds a control character": strings.Replace(identityWork, "Octo", `O\nx`, 1),
		"is not an absolute path":                      strings.Replace(identityWork, "~/gh-work", "gh-work", 1),
		"identity.work.github_minter: the first word":  identityWork + "github_minter = []\n",
		"unknown key identity.work.token":              identityWork + "token = \"x\"\n",
	} {
		if _, err := Load(Options{Home: t.TempDir(), Config: write(t, body)}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %q", err, want)
		}
	}
}
