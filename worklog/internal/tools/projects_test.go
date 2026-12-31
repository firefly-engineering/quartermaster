package tools

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/ghcache"
	"github.com/firefly-engineering/quartermaster/internal/identity"
	"github.com/firefly-engineering/quartermaster/internal/identity/identitytest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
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
		"acme/api": {Linear: &config.LinearTeam{Team: "acme/ENG"}, Environment: config.EnvironmentNames{"open"}},
		"acme/cli": {Workspace: "cli", Environment: config.EnvironmentNames{"box"}},
		"acme/tui": {Environment: config.EnvironmentNames{"box"}, Isolation: []string{config.KindHost}},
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

// A Jira project comes with its site's trusted accounts, which bosun has no list of its own of.
func TestProjectsReadJira(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, nil, false)
	d.Config.Jira = map[string]config.Jira{"acme": {TrustedAuthors: []string{"jira:acc-ann"}}, "other": {TrustedAuthors: []string{"jira:acc-bo"}}}
	d.Config.Projects.Repos = map[string]config.Project{"acme/web": {Jira: &config.JiraProject{Project: "acme/ENG"}}}
	out, err := d.projectsRead(t.Context(), ProjectsReadInput{})
	if err != nil || len(out.Projects) != 1 {
		t.Fatalf("%+v, %v", out, err)
	}
	if j := out.Projects[0].Jira; j == nil || j.Project != "acme/ENG" || !slices.Equal(j.TrustedAuthors, []string{"jira:acc-ann"}) {
		t.Errorf("jira %+v", j)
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

// The default environment is told, for bosun's projects that are not listed, with the accounts that can
// work in it, and is that of a listed one that names none.
func TestProjectsReadDefaultEnvironment(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, nil, false)
	d.Config.Harness = map[string]config.Harness{"claude": {Kind: "claude"}, "pi": {Kind: "omp"}}
	d.Config.Account = map[string]config.Account{"claude": {ModelMinter: []string{"mint"}, GitHubMinter: []string{"mint"}}}
	d.Config.Environment = map[string]config.Environment{"box": {Kind: config.KindPlaypen}}
	d.Config.Projects.Environment = config.EnvironmentNames{"box"}
	d.Config.Projects.Repos = map[string]config.Project{"o/r": {Workspace: "r"}}
	out, err := d.projectsRead(t.Context(), ProjectsReadInput{})
	if err != nil || out.DefaultEnvironment != "box" || !slices.Equal(out.DefaultAccounts, []string{"claude"}) ||
		len(out.Projects) != 1 || out.Projects[0].Environment != "box" {
		t.Errorf("%+v, %v", out, err)
	}
}

// A project whose runs may be claimed in several environments says so once a machine that offers them is configured, as
// labels are read only then, and is given the one of a run on this machine.
func TestProjectsReadSeveralEnvironments(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, nil, false)
	d.Config.Harness = map[string]config.Harness{"claude": {Kind: "claude"}}
	d.Config.Account = map[string]config.Account{"claude": {ModelMinter: []string{"mint"}, GitHubMinter: []string{"mint"}}}
	d.Config.Environment = map[string]config.Environment{"box": {Kind: config.KindPlaypen}, "open": {Kind: config.KindHost}}
	d.Config.Projects.Environment = config.EnvironmentNames{"open", "box"}
	d.Config.Projects.Repos = map[string]config.Project{"o/both": {}, "o/one": {Environment: config.EnvironmentNames{"box"}}}
	read := func() ProjectsReadOutput {
		t.Helper()
		out, err := d.projectsRead(t.Context(), ProjectsReadInput{})
		if err != nil || len(out.Projects) != 2 || out.DefaultEnvironment != out.Projects[0].Environment || out.DefaultEnvironmentPerRun != out.Projects[0].EnvironmentPerRun ||
			out.Projects[1].EnvironmentPerRun {
			t.Fatalf("%+v, %v", out, err)
		}
		return out
	}
	if p := read().Projects[0]; p.Environment != "open" || p.EnvironmentPerRun {
		t.Errorf("with no machine: %+v", p)
	}
	d.Config.Machine = map[string]config.Machine{"ash": {Capabilities: []string{config.KindHost}}}
	if p := read().Projects[0]; p.Environment != "open" || p.EnvironmentPerRun {
		t.Errorf("on a machine that offers the host alone: %+v", p)
	}
	d.Config.Machine = map[string]config.Machine{"ash": {Capabilities: []string{config.KindHost, config.KindPlaypen}}}
	if p := read().Projects[0]; p.Environment != "open" || !p.EnvironmentPerRun {
		t.Errorf("on a machine that offers both: %+v", p)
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

// A project under an identity says which, with the gh directory bosun reads it with, and no more of it.
func TestProjectsReadIdentity(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, nil, false)
	d.Config.Harness = config.Defaults().Harness
	d.Config.Identity = map[string]identity.Identity{"work": identitytest.LoggedIn(t, "work")}
	d.Config.Projects.Wildcards = map[string]config.Project{"acme": {Identity: new("work")}}
	d.Config.Projects.Repos = map[string]config.Project{"acme/app": {}, "acme/mine": {Identity: new("")}, "o/r": {}}
	out, err := d.projectsRead(t.Context(), ProjectsReadInput{})
	if err != nil || len(out.Projects) != 4 {
		t.Fatalf("%+v, %v", out.Projects, err)
	}
	want := &ProjectIdentity{Name: "work", GHConfigDir: d.Config.Identity["work"].GHConfigDir}
	for _, p := range out.Projects {
		if p.Repo == "o/r" || p.Repo == "acme/mine" {
			if p.Identity != nil {
				t.Errorf("%s has %+v", p.Repo, p.Identity)
			}
		} else if p.Identity == nil || *p.Identity != *want {
			t.Errorf("%s has %+v, want %+v", p.Repo, p.Identity, want)
		}
	}
}

// refresh's reads of two owners go through each one's own gh, and neither is served the other's.
func TestRouterReadsAsTheProject(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, nil, false)
	d.GHCache = ghcache.Open("", ghcache.DefaultMaxAge, nil)
	var ran []string
	as := func(name string) hosttools.Tools {
		return hosttools.Tools{Identity: identity.Identity{Name: name, GHConfigDir: "/gh/" + name}, GH: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			ran = append(ran, name+" "+args[len(args)-1])
			return []byte("HTTP/2.0 200 OK\r\nEtag: \"1\"\r\n\r\n{\"number\":1,\"title\":\"" + name + "\",\"state\":\"open\",\"html_url\":\"https://github.com/o/r/issues/1\"}"), nil
		}}
	}
	d.Host.ForProject = func(repo string) hosttools.Tools { owner, _, _ := strings.Cut(repo, "/"); return as(owner) }
	for _, repo := range []string{"a/r", "b/r"} {
		is, err := d.router().Issue(t.Context(), tracker.Ref{Repo: repo, N: 1})
		if owner, _, _ := strings.Cut(repo, "/"); err != nil || is.Title != owner {
			t.Errorf("%s: %+v, %v", repo, is, err)
		}
	}
	if want := []string{"a repos/a/r/issues/1", "b repos/b/r/issues/1"}; !slices.Equal(ran, want) {
		t.Errorf("ran %q, want %q", ran, want)
	}
}
