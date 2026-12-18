package automerge

import (
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

func ptr[T any](v T) *T { return &v }

var policy = config.AutoMerge{
	Deny:     []string{".github/workflows/**", "**/*.pem"},
	MaxFiles: 3, MaxLines: 100,
}

// good is a PR that passes every gate under policy.
func good() PR {
	return PR{
		Number: 7, Head: "issue-7", Base: "main",
		Mergeable: ptr(true), Files: []File{{Path: "a.go"}, {Path: "b/c.go"}}, ChangedFiles: 2, Lines: 40,
		Checks: []Check{{Name: "ci", Green: true}},
	}
}

var dispatched = map[string]bool{"issue-7": true}

func TestEvaluate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		pol  func(*config.AutoMerge)
		pr   func(*PR)
		gate Gate // the one gate that fails; "" for none
		why  string
	}{
		{name: "all pass"},
		{name: "not dispatched", pr: func(p *PR) { p.Head = "feature" }, gate: GateDispatched, why: "not one of today's dispatches"},
		{name: "fork", pr: func(p *PR) { p.Fork = true }, gate: GateDispatched, why: "fork"},
		{name: "not a native stack", pr: func(p *PR) { p.NotNative = "not an open GitHub native stack" }, gate: GateNativeStack, why: "native stack"},
		{name: "check failing", pr: func(p *PR) { p.Checks = append(p.Checks, Check{Name: "lint", Why: "failure"}) }, gate: GateChecks, why: "lint (failure)"},
		{name: "no checks", pr: func(p *PR) { p.Checks = nil }, gate: GateChecks, why: "no checks"},
		{name: "conflicts", pr: func(p *PR) { p.Mergeable = ptr(false) }, gate: GateMergeable, why: "conflicts"},
		{name: "mergeable unknown", pr: func(p *PR) { p.Mergeable = nil }, gate: GateMergeable, why: "not computed"},
		{name: "draft", pr: func(p *PR) { p.Draft = true }, gate: GateMergeable, why: "draft"},
		{name: "deny", pr: func(p *PR) { p.Files = append(p.Files, File{Path: ".github/workflows/ci.yml"}); p.ChangedFiles = 3 }, gate: GateDeny, why: ".github/workflows/ci.yml"},
		{name: "deny on a rename's old path", pr: func(p *PR) { p.Files[0] = File{Path: "a.go", Previous: "keys/x.pem"} }, gate: GateDeny, why: "keys/x.pem"},
		{name: "file list truncated", pr: func(p *PR) { p.ChangedFiles = 3 }, gate: GateDeny, why: "2 of 3"},
		{name: "allow unset allows all", pol: func(a *config.AutoMerge) { a.Allow = nil }},
		{name: "allow met", pol: func(a *config.AutoMerge) { a.Allow = []string{"*.go", "b/**"} }},
		{name: "allow missed", pol: func(a *config.AutoMerge) { a.Allow = []string{"*.go"} }, gate: GateAllow, why: "b/c.go is not allowed"},
		{name: "too many files", pr: func(p *PR) { p.ChangedFiles = 4; p.Files = append(p.Files, File{Path: "x"}, File{Path: "y"}) }, gate: GateSize, why: "max_files"},
		{name: "too many lines", pr: func(p *PR) { p.Lines = 101 }, gate: GateSize, why: "max_lines"},
		{name: "cap is inclusive", pr: func(p *PR) { p.Lines = 100 }},
		{name: "PR label", pr: func(p *PR) { p.Labels = []string{"x", LabelNoAutomerge} }, gate: GateNoAutomerge, why: "the PR"},
		{name: "issue label", pr: func(p *PR) { p.IssueLabels = []string{LabelNoAutomerge} }, gate: GateNoAutomerge, why: "its issue"},
		{name: "ready-for-human issue", pr: func(p *PR) { p.IssueLabels = []string{tracker.LabelHuman} }, gate: GateHumanIssue, why: "ready-for-human"},
		{name: "other issue labels", pr: func(p *PR) { p.IssueLabels = []string{"bug"} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pol, pr := policy, good()
			if tt.pol != nil {
				tt.pol(&pol)
			}
			if tt.pr != nil {
				tt.pr(&pr)
			}
			v := Evaluate(pol, dispatched, pr)
			if tt.gate == "" {
				if len(v.Failed) != 0 || !slices.Equal(v.Passed, Gates) {
					t.Fatalf("verdict = %+v, want all gates passed", v)
				}
				return
			}
			if len(v.Failed) != 1 || v.Failed[0].Gate != tt.gate || !strings.Contains(v.Failed[0].Reason, tt.why) {
				t.Fatalf("failed = %+v, want only %s with %q", v.Failed, tt.gate, tt.why)
			}
			if len(v.Passed) != len(Gates)-1 {
				t.Errorf("passed = %v", v.Passed)
			}
		})
	}
}

func TestStackHeldByOnePR(t *testing.T) {
	t.Parallel()
	a, b := good(), good()
	b.Number, b.Head, b.Labels = 8, "issue-8", []string{LabelNoAutomerge}
	br := map[string]bool{"issue-7": true, "issue-8": true}
	vs := []Verdict{Evaluate(policy, br, a), Evaluate(policy, br, b)}
	if Qualifies(vs) {
		t.Fatal("a stack with a failing PR qualifies")
	}
	if got := Held(vs); len(got) != 1 || !strings.HasPrefix(got[0], "#8 no-automerge") {
		t.Fatalf("held = %q", got)
	}
	if !Qualifies(vs[:1]) || Qualifies(nil) {
		t.Fatal("Qualifies wrong for a passing or empty stack")
	}
}

func TestIssueOf(t *testing.T) {
	t.Parallel()
	for branch, want := range map[string]int{"issue-12": 12, "issue-0": 0, "issue-x": 0, "ENG-4": 0, "issue-": 0} {
		if n, ok := IssueOf(branch); n != want || ok != (want > 0) {
			t.Errorf("IssueOf(%q) = %d, %v", branch, n, ok)
		}
	}
}

// TestIssueUnreadFailsClosed fails both issue-label gates when the issue cannot be read.
func TestIssueUnreadFailsClosed(t *testing.T) {
	t.Parallel()
	pr := good()
	pr.Head, pr.IssueUnread = "ENG-4", "branch ENG-4 names no GitHub issue"
	v := Evaluate(policy, map[string]bool{"ENG-4": true}, pr)
	if len(v.Failed) != 2 || v.Failed[0].Gate != GateNoAutomerge || v.Failed[1].Gate != GateHumanIssue {
		t.Fatalf("failed = %+v", v.Failed)
	}
	for _, f := range v.Failed {
		if !strings.Contains(f.Reason, "could not be checked") {
			t.Errorf("reason = %q", f.Reason)
		}
	}
}
