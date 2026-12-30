package tick

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// fakeRepos lists the repos of each owner it has, and fails for any other.
type fakeRepos map[string][]string

func (f fakeRepos) ListRepos(_ context.Context, owner string) ([]string, error) {
	repos, ok := f[owner]
	if !ok {
		return nil, errors.New("HTTP 404")
	}
	return repos, nil
}

// fakeWorklog answers for the worklog: the projects switched off, and what its config declares.
type fakeWorklog struct {
	inactive    []string
	activeErr   error
	projectsErr error
	repos       map[string]worklog.ProjectInfo
	profile     worklog.Profile
	profileErr  error
	known       []string // what Active was told
}

func (f *fakeWorklog) Active(_ context.Context, known []string) ([]string, error) {
	f.known = known
	return f.inactive, f.activeErr
}

func (f *fakeWorklog) Projects(context.Context) (worklog.ProjectConfigs, error) {
	return worklog.ProjectConfigs{FollowupLabel: "followup", Repos: f.repos}, f.projectsErr
}

func (f *fakeWorklog) Profile(context.Context) (worklog.Profile, error) {
	return f.profile, f.profileErr
}

// fakeGit is a checkout with remotes origin and priv, at the URLs given.
func fakeGit(origin, priv string) private.Git {
	return func(_ context.Context, args ...string) ([]byte, error) {
		switch strings.Join(args[2:], " ") {
		case "remote":
			return []byte("origin\npriv\n"), nil
		case "remote get-url origin":
			return []byte(origin), nil
		}
		return []byte(priv), nil
	}
}

// recorded keeps what was raised.
type recorded []events.Event

func (r *recorded) Raise(e events.Event)      { *r = append(*r, e) }
func (r *recorded) Clear(events.Kind, string) {}

func TestProjects(t *testing.T) {
	t.Parallel()
	dispatch := func(limit int) config.Project { return config.Project{Dispatch: &config.Dispatch{Max: limit}} }
	merge := config.Project{AutoMerge: &config.AutoMerge{}}
	withPrivate := dispatch(1)
	withPrivate.Private = &private.Config{Remote: "priv"}

	for _, tt := range []struct {
		name     string
		explicit map[string]config.Project
		wildcard map[string]config.Project
		repos    fakeRepos
		worklog  fakeWorklog
		git      private.Git

		want       map[string]int // each effective project's dispatch max, 0 without a table
		off        []string
		out        []string // lines said
		raised     int
		unlisted   string
		err        string
		privateOff []string
	}{
		{
			name:     "a wildcard adds the repos that have a checkout",
			wildcard: map[string]config.Project{"o": dispatch(2)},
			repos:    fakeRepos{"o": {"o/web", "o/nocheckout"}},
			want:     map[string]int{"o/web": 2},
			out:      []string{"bosun: o/nocheckout: no checkout"},
		},
		{
			name:     "an explicit table wins over the wildcard, whole",
			explicit: map[string]config.Project{"o/web": merge},
			wildcard: map[string]config.Project{"o": dispatch(2)},
			repos:    fakeRepos{"o": {"o/web", "o/api"}},
			want:     map[string]int{"o/web": 0, "o/api": 2},
		},
		{
			name:     "a failed listing leaves the other projects",
			explicit: map[string]config.Project{"p/web": dispatch(1)},
			wildcard: map[string]config.Project{"bad": dispatch(2)},
			want:     map[string]int{"p/web": 1},
			raised:   1,
			unlisted: `projects."bad/*"`,
		},
		{
			name:     "an inactive project, expanded or not, is left out",
			explicit: map[string]config.Project{"p/web": merge, "p/api": dispatch(1)},
			wildcard: map[string]config.Project{"o": dispatch(2)},
			repos:    fakeRepos{"o": {"o/web"}},
			worklog:  fakeWorklog{inactive: []string{"o/web", "p/web", "x/undeclared"}},
			want:     map[string]int{"p/api": 1},
			off:      []string{"o/web", "p/web"},
			out:      []string{"bosun: o/web is inactive in Projects.md: skipped", "bosun: p/web is inactive in Projects.md: skipped"},
		},
		{
			name:     "the only project, inactive and with no dispatch table",
			explicit: map[string]config.Project{"p/web": merge},
			worklog:  fakeWorklog{inactive: []string{"p/web"}},
			off:      []string{"p/web"},
			out:      []string{"bosun: p/web is inactive in Projects.md: skipped"},
		},
		{
			name:       "a private remote the checkout lacks turns the private tracker off",
			explicit:   map[string]config.Project{"o/r": {Private: &private.Config{Remote: "gone"}}},
			git:        fakeGit("a", "b"),
			want:       map[string]int{"o/r": 0},
			out:        []string{`bosun: o/r: private remote "gone" does not exist`},
			privateOff: []string{"o/r"},
		},
		{
			name:     "a private remote with origin's URL stops the tick",
			explicit: map[string]config.Project{"o/r": withPrivate},
			wildcard: map[string]config.Project{"bad": dispatch(2)},
			git:      fakeGit("a", "a"),
			raised:   1,
			err:      "origin's URL",
		},
		{
			name:     "a worklog that cannot say what is off stops the tick, for every project",
			explicit: map[string]config.Project{"o/r": dispatch(1), "o/m": merge},
			worklog:  fakeWorklog{activeErr: errors.New("no Projects.md")},
			raised:   2,
			err:      "projects: no Projects.md",
		},
		{
			name:     "a worklog that cannot read its projects stops the tick, for the active ones",
			explicit: map[string]config.Project{"o/r": dispatch(1), "o/off": dispatch(1)},
			worklog:  fakeWorklog{inactive: []string{"o/off"}, projectsErr: errors.New("bad worklog.toml")},
			out:      []string{"o/off is inactive"},
			raised:   1,
			err:      "projects: bad worklog.toml",
		},
		{
			name:     "a worklog that cannot say which profile is in force stops the tick",
			explicit: map[string]config.Project{"o/r": dispatch(1)},
			worklog:  fakeWorklog{profileErr: errors.New("no profile verb")},
			raised:   1,
			err:      "projects: no profile verb",
		},
		{
			name:     "the profile in force is said",
			explicit: map[string]config.Project{"o/r": dispatch(1)},
			worklog:  fakeWorklog{profile: worklog.Profile{Name: "work"}},
			want:     map[string]int{"o/r": 1},
			out:      []string{"bosun: profile work is in force"},
		},
		{
			name:     "a profile the config lacks is a warning",
			explicit: map[string]config.Project{"o/r": dispatch(1)},
			worklog:  fakeWorklog{profile: worklog.Profile{Name: "none", Unknown: "old"}},
			want:     map[string]int{"o/r": 1},
			out:      []string{`bosun: warning: the profile chosen, "old", is not in the worklog's config: read as none`},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Config{ProjectsRoot: "/r", Projects: tt.explicit, Wildcards: tt.wildcard}
			before := maps.Clone(tt.explicit)
			wl := tt.worklog
			var out bytes.Buffer
			var raised recorded
			set, err := Projects(t.Context(), cfg, Sources{
				Repos:       func(identityOf) tracker.RepoLister { return tt.repos },
				HasCheckout: func(dir string) bool { return !strings.HasSuffix(dir, "nocheckout") },
				Git:         tt.git,
				Worklog:     func() (ProjectReader, error) { return &wl, nil },
			}, &out, &raised)

			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Errorf("error = %v, want %q", err, tt.err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			got := map[string]int{}
			var privateOff []string
			for repo, p := range set.Config.Projects {
				got[repo] = 0
				if p.Dispatch != nil {
					got[repo] = p.Dispatch.Max
				}
				if set.Config.PrivateOff[repo] != "" && p.Private == nil {
					privateOff = append(privateOff, repo)
				}
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("projects = %v, want %v", got, tt.want)
			}
			if off := slices.Sorted(maps.Keys(set.Off)); !slices.Equal(off, tt.off) {
				t.Errorf("off = %v, want %v", off, tt.off)
			}
			if len(tt.privateOff) > 0 && beadwork(set.Config, nil) != nil {
				t.Error("a beadwork tracker for a project whose private tracker is off")
			}
			if !slices.Equal(privateOff, tt.privateOff) {
				t.Errorf("private off = %v, want %v", privateOff, tt.privateOff)
			}
			for _, line := range tt.out {
				if strings.Count(out.String(), line) != 1 {
					t.Errorf("output lacks one %q:\n%s", line, &out)
				}
			}
			if len(raised) != tt.raised {
				t.Errorf("raised %+v, want %d", raised, tt.raised)
			}
			switch {
			case tt.unlisted == "":
				if set.Unlisted != nil {
					t.Errorf("unlisted = %v", set.Unlisted)
				}
			case set.Unlisted == nil || !strings.Contains(set.Unlisted.Error(), tt.unlisted):
				t.Errorf("unlisted = %v, want %q", set.Unlisted, tt.unlisted)
			}
			if !maps.EqualFunc(tt.explicit, before, func(a, b config.Project) bool { return a.Private == b.Private }) {
				t.Errorf("the config given was changed: %v", tt.explicit)
			}
		})
	}
}

// A Jira project's trusted accounts are the worklog's, with its mapping.
func TestProjectsTakesJiraFromTheWorklog(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Jira: map[string]config.JiraSite{"acme": {}}, Projects: map[string]config.Project{"o/r": {Dispatch: &config.Dispatch{Max: 1}}}}
	wl := fakeWorklog{repos: map[string]worklog.ProjectInfo{"o/r": {Jira: &worklog.Jira{Project: "acme/ENG", TrustedAuthors: []string{"jira:acc-ann"}}}}}
	set, err := Projects(t.Context(), cfg, Sources{Worklog: func() (ProjectReader, error) { return &wl, nil }}, &bytes.Buffer{}, events.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if j := set.Config.Projects["o/r"].Jira; j == nil || j.Project != "acme/ENG" || !slices.Equal(j.TrustedAuthors, []string{"jira:acc-ann"}) {
		t.Errorf("jira %+v", j)
	}
}

// TestProjectsAsksNothingWithoutAPass leaves the worklog alone when no project has a pass.
func TestProjectsAsksNothingWithoutAPass(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Projects: map[string]config.Project{"o/r": {}}}
	_, err := Projects(t.Context(), cfg, Sources{Worklog: func() (ProjectReader, error) {
		t.Error("the worklog was looked up")
		return nil, errors.New("none")
	}}, &bytes.Buffer{}, events.Discard)
	if err != nil {
		t.Fatal(err)
	}
}
