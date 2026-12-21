package tools

import (
	"bytes"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

func TestProjectsRead(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, nil, false)
	d.Config.Harness = map[string]config.Harness{
		"claude":      {Kind: "claude"},
		"claude-work": {Kind: "claude", Account: "work"},
	}
	d.Config.Account = map[string]config.Account{"work": {Reserved: true}}
	checkout := "Checkout"
	d.Config.Projects.Wildcards = map[string]config.Project{
		"work": {Accounts: []string{"work"}},
	}
	d.Config.Projects.Repos = map[string]config.Project{
		"acme/web": {Linear: &config.LinearTeam{Team: "acme/ENG", Project: &checkout}},
		"acme/api": {Linear: &config.LinearTeam{Team: "acme/ENG"}},
		"acme/cli": {Workspace: "cli"},
		"work/app": {Workspace: "app"},
		"work/oss": {Accounts: []string{"claude"}},
	}
	var out bytes.Buffer
	if err := RunVerb(t.Context(), All(d), "projects", nil, &out); err != nil {
		t.Fatal(err)
	}
	want := `{
  "default_accounts": [
    "claude"
  ],
  "account_kinds": {
    "claude": "claude",
    "work": "claude"
  },
  "projects": [
    {
      "repo": "acme/api",
      "linear": {
        "team": "acme/ENG"
      },
      "accounts": [
        "claude"
      ]
    },
    {
      "repo": "acme/cli",
      "accounts": [
        "claude"
      ]
    },
    {
      "repo": "acme/web",
      "linear": {
        "team": "acme/ENG",
        "project": "Checkout"
      },
      "accounts": [
        "claude"
      ]
    },
    {
      "repo": "work/*",
      "accounts": [
        "work"
      ]
    },
    {
      "repo": "work/app",
      "accounts": [
        "work"
      ]
    },
    {
      "repo": "work/oss",
      "accounts": [
        "claude"
      ]
    }
  ]
}
`
	if out.String() != want {
		t.Errorf("projects =\n%s\nwant\n%s", out.String(), want)
	}
}

func TestProjectsReadNone(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	d := newDeps(t, monday, nil, false)
	d.Config.Harness = config.Defaults().Harness
	if err := RunVerb(t.Context(), All(d), "projects", nil, &out); err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"default_accounts\": [\n    \"claude\"\n  ],\n  \"account_kinds\": {\n    \"claude\": \"claude\"\n  },\n  \"projects\": []\n}\n"
	if out.String() != want {
		t.Errorf("projects = %q, want %q", out.String(), want)
	}
}
