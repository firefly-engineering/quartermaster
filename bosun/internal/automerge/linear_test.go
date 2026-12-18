package automerge

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
)

func TestLinearRef(t *testing.T) {
	t.Parallel()
	eng := &config.LinearSource{Team: "acme/ENG"}
	tests := []struct {
		name, branch string
		src          *config.LinearSource
		want         tracker.Ref
		wantErr      string
	}{
		{"lowercased identifier", "eng-412", eng, tracker.Ref{Workspace: "acme", Team: "ENG", N: 412}, ""},
		{"uppercase branch", "ENG-7", eng, tracker.Ref{Workspace: "acme", Team: "ENG", N: 7}, ""},
		{"no linear team", "eng-412", nil, tracker.Ref{}, "the project has no Linear team"},
		{"another team", "web-3", eng, tracker.Ref{}, "nor one of"},
		{"batch item id", "batch-x", eng, tracker.Ref{}, "names no GitHub issue"},
		{"no number", "eng-", eng, tracker.Ref{}, "names no GitHub issue"},
		{"suffix after number", "eng-4-x", eng, tracker.Ref{}, "names no GitHub issue"},
		{"leading zero", "eng-04", eng, tracker.Ref{}, "names no GitHub issue"},
		{"no dash", "eng", eng, tracker.Ref{}, "names no GitHub issue"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := LinearRef(tt.branch, tt.src)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("LinearRef = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

// linearResp is a repo o/r with one open PR #1 on main whose head is branch, green and small.
func linearResp(branch string) map[string]string {
	resp := stackResp()
	delete(resp, "repos/o/r/stacks?per_page=100")
	resp["repos/o/r/pulls?state=open&per_page=100"] = `[{"number":1,"html_url":"https://github.com/o/r/pull/1","draft":false,"labels":[],"head":{"ref":"` + branch + `","sha":"sha1","repo":{"full_name":"o/r"}},"base":{"ref":"main"}}]`
	return resp
}

func linearProjects() map[string]config.Project {
	p := projects()["o/r"]
	p.Linear = &config.LinearSource{Team: "acme/ENG"}
	return map[string]config.Project{"o/r": p}
}

var eng412 = tracker.Ref{Workspace: "acme", Team: "ENG", N: 412}

func TestPassReadsLinearIssueLabels(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		labels   []string
		fail     error
		noLinear bool
		branch   string
		want     string // "" merges
	}{
		{name: "no labels merges", branch: "eng-412"},
		{name: "ready-for-agent merges", labels: []string{"ready-for-agent"}, branch: "eng-412"},
		{name: "no-automerge holds", labels: []string{"no-automerge"}, branch: "eng-412", want: "#1 no-automerge: its issue has the label"},
		{name: "ready-for-human holds", labels: []string{"ready-for-human"}, branch: "eng-412", want: "#1 ready-for-human: its issue is ready-for-human"},
		{name: "API error holds", fail: errors.New("linear: 500"), branch: "eng-412", want: "its issue could not be checked: reading acme/ENG-412: linear: 500"},
		{name: "issue not found holds", fail: tracker.ErrNotFound, branch: "eng-412", want: "its issue could not be checked: reading acme/ENG-412"},
		{name: "no key or tracker holds", noLinear: true, branch: "eng-412", want: "its issue could not be checked: no Linear access for acme/ENG-412"},
		{name: "another team holds", branch: "web-9", want: "#1 no-automerge: its issue could not be checked: branch web-9 names no GitHub issue nor one of"},
		{name: "batch branch holds", branch: "batch-1", want: "#1 ready-for-human: its issue could not be checked: branch batch-1 names no GitHub issue"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeGH{resp: linearResp(tt.branch), polls: []string{"merged"}}
			n := note(tt.branch)
			fake := trackertest.New(t)
			fake.Add(tracker.Issue{Ref: eng412, Labels: tt.labels})
			if tt.fail != nil {
				fake.Fail(eng412, tt.fail)
			}
			var out bytes.Buffer
			ps := newPass(f, n, &out)
			if !tt.noLinear {
				ps.Linear = fake
			}
			if err := ps.Run(t.Context(), linearProjects()); err != nil {
				t.Fatal(err)
			}
			if tt.want == "" {
				if !f.merged() || len(n.parts) != 1 {
					t.Fatalf("not merged: out %q calls %q", out.String(), f.calls)
				}
				if reads := fake.Reads(); len(reads) != 1 || reads[0] != eng412 {
					t.Errorf("reads = %v, want %v once", reads, eng412)
				}
				return
			}
			if f.merged() || len(n.parts) != 0 {
				t.Fatalf("a held stack was merged: out %q", out.String())
			}
			if !strings.Contains(out.String(), tt.want) {
				t.Errorf("out = %q, want %q", out.String(), tt.want)
			}
		})
	}
}

// TestPassBatchBranchReadsNoIssue spends no tracker call on a branch that names no issue.
func TestPassBatchBranchReadsNoIssue(t *testing.T) {
	t.Parallel()
	f := &fakeGH{resp: linearResp("batch-1")}
	fake := trackertest.New(t)
	ps := newPass(f, note("batch-1"), &bytes.Buffer{})
	ps.Linear = fake
	if err := ps.Run(t.Context(), linearProjects()); err != nil {
		t.Fatal(err)
	}
	if reads := fake.Reads(); len(reads) != 0 {
		t.Errorf("reads = %v", reads)
	}
}

// TestPassGitHubBranchIgnoresLinear reads a GitHub issue through gh even when Linear is set.
func TestPassGitHubBranchIgnoresLinear(t *testing.T) {
	t.Parallel()
	fake := trackertest.New(t)
	f := &fakeGH{resp: linearResp("issue-1"), polls: []string{"merged"}}
	ps := newPass(f, note("issue-1"), &bytes.Buffer{})
	ps.Linear = fake
	if err := ps.Run(t.Context(), linearProjects()); err != nil {
		t.Fatal(err)
	}
	if !f.merged() || len(fake.Reads()) != 0 {
		t.Fatalf("merged %v, linear reads %v", f.merged(), fake.Reads())
	}
}
