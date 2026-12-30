package automerge

import (
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
)

func TestJiraRef(t *testing.T) {
	t.Parallel()
	src := &config.JiraSource{Project: "acme/ENG"}
	for _, b := range []string{"eng-412", "ENG-412"} {
		if got, err := JiraRef(b, src); err != nil || got != (tracker.Ref{Site: "acme", Team: "ENG", N: 412}) {
			t.Errorf("JiraRef(%s) = %+v, %v", b, got, err)
		}
	}
	for _, b := range []string{"web-3", "eng", "eng-", "eng-04", "eng-4-x", "issue-4"} {
		if got, err := JiraRef(b, src); err == nil {
			t.Errorf("JiraRef(%s) = %+v", b, got)
		}
	}
}

// The labels of a Jira-dispatched branch's ticket are read, and a ticket that cannot be read holds.
func TestReadIssueJira(t *testing.T) {
	t.Parallel()
	srv := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-4", Labels: []string{"no-automerge"}})
	p := Pass{Jira: srv.Tracker()}
	proj := config.Project{Jira: &config.JiraSource{Project: "acme/ENG"}}
	batches := map[string][]string{"batch": {"jira:acme/ENG-4"}, "other": {"jira:acme/OPS-1"}}
	for _, c := range []struct{ head, note, unread string }{
		{"eng-4", "", ""}, {"eng-4", "jira:acme/ENG-4", ""}, {"batch", "", ""}, {"batch-eng-4", "", ""},
		{"eng-5", "", "not found"}, {"other", "", "Jira project"}, {"web-1", "", "Jira project acme/ENG"},
	} {
		pr := PR{Head: c.head}
		p.readIssue(t.Context(), "o/r", proj, &pr, c.note, batches)
		if c.unread == "" && (pr.IssueUnread != "" || len(pr.IssueLabels) != 1) || !strings.Contains(pr.IssueUnread, c.unread) {
			t.Errorf("%s: labels %q, unread %q, want %q", c.head, pr.IssueLabels, pr.IssueUnread, c.unread)
		}
	}
	pr := PR{Head: "eng-4"}
	(Pass{}).readIssue(t.Context(), "o/r", proj, &pr, "", nil)
	if !strings.Contains(pr.IssueUnread, "no Jira access") {
		t.Errorf("unread %q", pr.IssueUnread)
	}
}
