package config

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoadRituals(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, Config: write(t, `
[[rituals]]
name    = "gcloud"
scope   = "project:acme/infra"
check   = ["gcloud", "auth", "print-access-token", "--quiet"]
action  = ["gcloud", "auth", "login"]
timeout = "10s"

[[rituals]]
name   = "claude-login"
scope  = "harness:claude"
check  = ["true"]
action = "Sign in to claude in a browser."

[[rituals]]
name   = "vpn"
scope  = "global"
check  = ["true"]
action = ["vpn", "up"]
`)})
	if err != nil {
		t.Fatal(err)
	}
	want := []Ritual{
		{Name: "gcloud", Scope: "project:acme/infra", Check: []string{"gcloud", "auth", "print-access-token", "--quiet"},
			Action: RitualAction{Argv: []string{"gcloud", "auth", "login"}}, Timeout: Duration(10 * time.Second)},
		{Name: "claude-login", Scope: "harness:claude", Check: []string{"true"},
			Action: RitualAction{Text: "Sign in to claude in a browser."}, Timeout: Duration(DefaultRitualTimeout)},
		{Name: "vpn", Scope: "global", Check: []string{"true"},
			Action: RitualAction{Argv: []string{"vpn", "up"}}, Timeout: Duration(DefaultRitualTimeout)},
	}
	if !reflect.DeepEqual(cfg.Rituals, want) {
		t.Errorf("rituals = %+v, want %+v", cfg.Rituals, want)
	}
	if kind, target := cfg.Rituals[0].ScopeParts(); kind != ScopeProject || target != "acme/infra" {
		t.Errorf("ScopeParts = %q, %q", kind, target)
	}
}

func TestNoRitualByDefault(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, Config: write(t, "[vault]\nrepo = \"/v\"\n")})
	if err != nil || len(cfg.Rituals) != 0 {
		t.Errorf("rituals = %v, %v; want none", cfg.Rituals, err)
	}
}

func TestLoadRitualErrors(t *testing.T) {
	t.Parallel()
	ok := func(extra string) string {
		return "[[rituals]]\nname = \"a\"\nscope = \"global\"\ncheck = [\"true\"]\naction = \"x\"\n" + extra
	}
	tests := []struct{ name, body, want string }{
		{"duplicate name", ok("") + "[[rituals]]\nname = \"a\"\nscope = \"global\"\ncheck = [\"true\"]\naction = \"x\"\n", "used twice"},
		{"bad name", strings.Replace(ok(""), `"a"`, `"Not A Slug"`, 1), "must be a slug"},
		{"no name", strings.Replace(ok(""), "name = \"a\"\n", "", 1), "must be a slug"},
		{"bad scope", strings.Replace(ok(""), `"global"`, `"everywhere"`, 1), "want global, harness"},
		{"bare harness scope", strings.Replace(ok(""), `"global"`, `"harness"`, 1), "want global, harness"},
		{"unknown harness", strings.Replace(ok(""), `"global"`, `"harness:nope"`, 1), "no configured harness"},
		{"bad project", strings.Replace(ok(""), `"global"`, `"project:acme"`, 1), "owner/repo"},
		{"empty check", strings.Replace(ok(""), `["true"]`, `[]`, 1), "check is empty"},
		{"blank check program", strings.Replace(ok(""), `["true"]`, `[""]`, 1), "check is empty"},
		{"no action", strings.Replace(ok(""), "action = \"x\"\n", "", 1), "action is empty"},
		{"blank action", strings.Replace(ok(""), `"x"`, `"  "`, 1), "action is empty"},
		{"action of numbers", strings.Replace(ok(""), `"x"`, `[1]`, 1), "array of strings"},
		{"bad timeout", ok("timeout = \"soon\"\n"), "timeout"},
		{"zero timeout", ok("timeout = \"0s\"\n"), "positive"},
		{"unknown key", ok("cadence = \"daily\"\n"), "unknown key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Load(Options{Home: home, Config: write(t, tt.body)})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want one with %q", err, tt.want)
			}
		})
	}
}
