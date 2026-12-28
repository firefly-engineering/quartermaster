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
		"pi":          {Kind: "omp"},
	}
	d.Config.Account = map[string]config.Account{"work": {Reserved: true}, "claude": {ModelMinter: []string{"mint"}, GitHubMinter: []string{"mint"}}}
	d.Config.Environment = map[string]config.Environment{"box": {Kind: config.KindPlaypen}, "open": {Kind: config.KindHost}}
	checkout := "Checkout"
	d.Config.Projects.Wildcards = map[string]config.Project{
		"work": {Accounts: []string{"work"}},
	}
	d.Config.Projects.Repos = map[string]config.Project{
		"acme/web": {Linear: &config.LinearTeam{Team: "acme/ENG", Project: &checkout}},
		"acme/api": {Linear: &config.LinearTeam{Team: "acme/ENG"}, Environment: "open"},
		"acme/cli": {Workspace: "cli", Environment: "box"},
		"acme/tui": {Environment: "box", Isolation: []string{config.KindHost}},
		"work/app": {Workspace: "app"},
		"work/oss": {Accounts: []string{"claude"}},
	}
	d.Config.Dispatch.NeedsLabelPrefix = "wants:"
	var out bytes.Buffer
	if err := RunVerb(t.Context(), All(d), "projects", nil, &out); err != nil {
		t.Fatal(err)
	}
	want := `{
  "default_accounts": [
    "claude",
    "omp"
  ],
  "account_kinds": {
    "claude": "claude",
    "omp": "omp",
    "work": "claude"
  },
  "projects": [
    {
      "repo": "acme/api",
      "linear": {
        "team": "acme/ENG"
      },
      "accounts": [
        "claude",
        "omp"
      ],
      "environment": "open"
    },
    {
      "repo": "acme/cli",
      "accounts": [
        "claude"
      ],
      "environment": "box"
    },
    {
      "repo": "acme/tui",
      "accounts": [
        "claude",
        "omp"
      ],
      "environment": "+none"
    },
    {
      "repo": "acme/web",
      "linear": {
        "team": "acme/ENG",
        "project": "Checkout"
      },
      "accounts": [
        "claude",
        "omp"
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
  ],
  "needs_label_prefix": "wants:"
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

// A project whose pool has another machine says so, and one that stays on this one does not.
func TestProjectsReadElsewhere(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, nil, false)
	d.Config.Harness = config.Defaults().Harness
	d.Config.Machine = map[string]config.Machine{"ash": {}, "shirka": {Rex: "shirka"}}
	d.Config.Projects.Repos = map[string]config.Project{"o/both": {Pool: []string{"ash", "shirka"}}, "o/here": {Pool: []string{"ash"}}}
	out, err := d.projectsRead(t.Context(), ProjectsReadInput{})
	if err != nil || len(out.Projects) != 2 || !out.Projects[0].Elsewhere || out.Projects[1].Elsewhere {
		t.Errorf("%+v, %v", out.Projects, err)
	}
}
