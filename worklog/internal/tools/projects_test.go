package tools

import (
	"bytes"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

func TestProjectsRead(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, nil, false)
	checkout := "Checkout"
	d.Config.Projects.Repos = map[string]config.Project{
		"acme/web": {Linear: &config.LinearTeam{Team: "acme/ENG", Project: &checkout}},
		"acme/api": {Linear: &config.LinearTeam{Team: "acme/ENG"}},
		"acme/cli": {Workspace: "cli"},
	}
	var out bytes.Buffer
	if err := RunVerb(t.Context(), All(d), "projects", nil, &out); err != nil {
		t.Fatal(err)
	}
	want := `{
  "projects": [
    {
      "repo": "acme/api",
      "linear": {
        "team": "acme/ENG"
      }
    },
    {
      "repo": "acme/cli"
    },
    {
      "repo": "acme/web",
      "linear": {
        "team": "acme/ENG",
        "project": "Checkout"
      }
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
	if err := RunVerb(t.Context(), All(newDeps(t, monday, nil, false)), "projects", nil, &out); err != nil {
		t.Fatal(err)
	}
	if want := "{\n  \"projects\": []\n}\n"; out.String() != want {
		t.Errorf("projects = %q, want %q", out.String(), want)
	}
}
