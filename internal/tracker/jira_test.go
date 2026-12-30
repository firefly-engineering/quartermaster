package tracker_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
)

func jiraRef(n int) tracker.Ref {
	return tracker.Ref{Site: trackertest.JiraSite, Team: "ENG", N: n}
}

func refs(issues []tracker.Issue) []string {
	var out []string
	for _, is := range issues {
		out = append(out, is.Ref.Key())
	}
	return out
}

// A Jira ref and a Linear ref with the same key never parse as each other.
func TestJiraRef(t *testing.T) {
	t.Parallel()
	jira, linear := jiraRef(412), tracker.Ref{Workspace: "acme", Team: "ENG", N: 412}
	for _, c := range []struct {
		ref       tracker.Ref
		text, url string
	}{
		{jira, "jira:acme/ENG-412", "https://acme.atlassian.net/browse/ENG-412"},
		{linear, "acme/ENG-412", "https://linear.app/acme/issue/ENG-412"},
	} {
		if c.ref.String() != c.text || c.ref.URL() != c.url || !c.ref.Valid() || c.ref.Key() != "ENG-412" || c.ref.GitHub() {
			t.Errorf("%+v: String %q, URL %q", c.ref, c.ref.String(), c.ref.URL())
		}
		if got, err := tracker.ParseRef(c.text, "o/r"); err != nil || got != c.ref {
			t.Errorf("ParseRef(%q) = %+v, %v", c.text, got, err)
		}
		if got, ok := tracker.RefFromURL(c.url); !ok || got != c.ref {
			t.Errorf("RefFromURL(%q) = %+v, %v", c.url, got, ok)
		}
	}
	if jira.Linear() || linear.Jira() {
		t.Error("a ref is of two trackers")
	}
	for _, s := range []string{"jira:ENG-412", "jira:acme/eng-412", "jira:acme/ENG-0", "jira:acme/ENG", "jira:Acme/ENG-1", "jira:acme/ENG-1/x", "jira:", "jira:acme/web#1", "ENG-412"} {
		if got, err := tracker.ParseRef(s, "o/r"); err == nil {
			t.Errorf("ParseRef(%q) = %+v", s, got)
		} else if !strings.Contains(err.Error(), "jira:<site>/<KEY>-<N>") {
			t.Errorf("ParseRef(%q) does not name the form: %v", s, err)
		}
	}
	for _, u := range []string{"https://acme.atlassian.net/browse/ENG-412/x", "https://acme.atlassian.net/issues/ENG-412", "http://acme.atlassian.net/browse/ENG-412",
		"https://atlassian.net/browse/ENG-412", "https://a.b.atlassian.net/browse/ENG-412", "https://acme.atlassian.net.evil.com/browse/ENG-412"} {
		if got, ok := tracker.RefFromURL(u); ok {
			t.Errorf("RefFromURL(%q) = %+v", u, got)
		}
	}
	for _, r := range []tracker.Ref{{Site: "acme", Workspace: "acme", Team: "ENG", N: 1}, {Site: "acme", Repo: "o/r", Team: "ENG", N: 1}, {Site: "acme", Team: "ENG"}, {Site: "acme", Repo: "o/r", Task: "bw-a1"}} {
		if r.Valid() {
			t.Errorf("%+v is valid", r)
		}
	}
}

func TestJiraIssue(t *testing.T) {
	t.Parallel()
	s := trackertest.NewJira(t,
		trackertest.JiraTicket{Key: "ENG-1", Title: "Pay", Body: "Charge the card.", Priority: "Highest", Labels: []string{"x"}, Reporter: "acc-bo", BlockedBy: []string{"ENG-2", "OPS-3"}},
		trackertest.JiraTicket{Key: "ENG-2", Status: "Done", Resolution: "Done"},
		trackertest.JiraTicket{Key: "OPS-3"},
		trackertest.JiraTicket{Key: "ENG-4", Status: "Done", Resolution: "Won’t Do"},
		trackertest.JiraTicket{Key: "ENG-5", Status: "Won't Do", Resolution: "Done"},
		trackertest.JiraTicket{Key: "ENG-6", Status: "Done", Resolution: "Duplicate"},
	)
	j := s.Tracker()
	is, err := j.Issue(t.Context(), jiraRef(1))
	if err != nil {
		t.Fatal(err)
	}
	want := tracker.Issue{Ref: jiraRef(1), Title: "Pay", Body: "Charge the card.", URL: "https://acme.atlassian.net/browse/ENG-1", State: tracker.Open,
		Status: "To Do", Labels: []string{"x"}, Priority: 1, Author: "acc-bo", Created: is.Created, Updated: is.Updated,
		BlockedBy: []tracker.Blocker{{Ref: jiraRef(2), State: tracker.Closed}, {Ref: tracker.Ref{Site: "acme", Team: "OPS", N: 3}, State: tracker.Open}}}
	if !reflect.DeepEqual(is, want) {
		t.Errorf("got  %+v\nwant %+v", is, want)
	}
	if is.Created != time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC) {
		t.Errorf("created %v", is.Created)
	}
	for n, reason := range map[int]tracker.Reason{2: tracker.Completed, 4: tracker.NotPlanned, 5: tracker.NotPlanned, 6: tracker.Duplicate} {
		if is, err := j.Issue(t.Context(), jiraRef(n)); err != nil || is.State != tracker.Closed || is.Reason != reason {
			t.Errorf("ENG-%d: %s %s, %v; want %s", n, is.State, is.Reason, err, reason)
		}
	}
	if _, err := j.Issue(t.Context(), jiraRef(9)); !errors.Is(err, tracker.ErrNotFound) {
		t.Errorf("a ticket Jira has not: %v", err)
	}
	if _, err := j.Issue(t.Context(), tracker.Ref{Workspace: "acme", Team: "ENG", N: 1}); err == nil {
		t.Error("a Linear ref was read")
	}
	if _, err := j.Issue(t.Context(), tracker.Ref{Site: "other", Team: "ENG", N: 1}); err == nil || !strings.Contains(err.Error(), "[jira.other]") {
		t.Errorf("a site with no credentials: %v", err)
	}
	for name, level := range map[string]int{"High": 2, "Medium": 3, "Low": 4, "Lowest": 4, "Blocker": 0} {
		s.Add(trackertest.JiraTicket{Key: "ENG-7", Priority: name})
		if is, err := j.Issue(t.Context(), jiraRef(7)); err != nil || is.Priority != level {
			t.Errorf("%s is %d, %v", name, is.Priority, err)
		}
	}
}

func TestJiraReady(t *testing.T) {
	t.Parallel()
	ready := []string{tracker.Label}
	s := trackertest.NewJira(t,
		trackertest.JiraTicket{Key: "ENG-1", Labels: ready},
		trackertest.JiraTicket{Key: "ENG-2", Labels: []string{"other"}},
		trackertest.JiraTicket{Key: "ENG-3", Labels: ready, Status: "Done"},
		trackertest.JiraTicket{Key: "OPS-4", Labels: ready},
		trackertest.JiraTicket{Key: "ENG-5", Labels: ready, BlockedBy: []string{"ENG-1"}},
		trackertest.JiraTicket{Key: "ENG-6", Labels: []string{tracker.Label, tracker.LabelHuman}},
	)
	got, err := s.Tracker().Ready(t.Context(), "acme/ENG", tracker.Filter{Assignees: []string{tracker.Me, `a"b`}, Jira: "component = Backend OR x = 1"})
	if err != nil || !slices.Equal(refs(got), []string{"ENG-1", "ENG-5"}) {
		t.Fatalf("ready: %v, %v", refs(got), err)
	}
	if got[0].Blocked() || !got[1].Blocked() {
		t.Errorf("blocked: %v %v", got[0].BlockedBy, got[1].BlockedBy)
	}
	want := `project = "ENG" AND statusCategory != Done AND labels = "ready-for-agent" AND assignee in (currentUser(), "a\"b") AND (component = Backend OR x = 1) ORDER BY created ASC`
	if q := s.JQL(); len(q) != 2 || q[0] != want {
		t.Errorf("jql %q\nwant %q", q, want)
	}
	if _, err := s.Tracker().Ready(t.Context(), "ENG", tracker.Filter{}); err == nil {
		t.Error("a project with no site was listed")
	}
}

// Only a labelled ticket is in triage: the rest of a Jira project is other people's. A needs-info ticket comes back when its reporter comments after the triage comment.
func TestJiraTriage(t *testing.T) {
	t.Parallel()
	asked := tracker.Comment{Author: trackertest.JiraMe, Text: tracker.TriageDisclaimer + "\nWhich card?", At: time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)}
	info := []string{tracker.LabelNeedsInfo}
	s := trackertest.NewJira(t,
		trackertest.JiraTicket{Key: "ENG-1"},
		trackertest.JiraTicket{Key: "ENG-2", Labels: []string{tracker.LabelTriage}, Creator: "acc-bo", Reporter: "acc-cy"},
		trackertest.JiraTicket{Key: "ENG-3", Labels: []string{tracker.Label}},
		trackertest.JiraTicket{Key: "ENG-4", Labels: []string{tracker.LabelTriage}, Epic: true},
		trackertest.JiraTicket{Key: "ENG-5", Labels: info, Reporter: "acc-bo", Comments: []tracker.Comment{asked}},
		trackertest.JiraTicket{Key: "ENG-6", Labels: info, Reporter: "acc-bo", Comments: []tracker.Comment{asked, {Author: "acc-cy", Text: "me too"}}},
		trackertest.JiraTicket{Key: "ENG-7", Labels: info, Reporter: "acc-bo", Comments: []tracker.Comment{{Author: "acc-bo", Text: "x"}, asked, {Author: "acc-bo", Name: "Bo", Text: "Any."}}},
	)
	j := s.Tracker()
	got, err := j.Triage(t.Context(), "acme/ENG")
	if err != nil || !slices.Equal(refs(got), []string{"ENG-2", "ENG-7"}) {
		t.Errorf("triage: %v, %v", refs(got), err)
	}
	got, err = j.TriageCandidates(t.Context(), "acme/ENG")
	if err != nil || !slices.Equal(refs(got), []string{"ENG-2", "ENG-5", "ENG-6", "ENG-7"}) {
		t.Fatalf("candidates: %v, %v", refs(got), err)
	}
	if got[0].Author != "acc-bo" {
		t.Errorf("the author is %q, not who created it", got[0].Author)
	}
	want := `project = "ENG" AND statusCategory != Done AND labels in ("needs-triage", "needs-info") AND labels not in ("ready-for-agent", "ready-for-human", "wontfix") ORDER BY created ASC`
	if q := s.JQL(); q[0] != want {
		t.Errorf("jql %q\nwant %q", q[0], want)
	}
	cs, err := j.Comments(t.Context(), jiraRef(7))
	if err != nil || len(cs) != 3 || cs[2].Text != "Any." || cs[2].Name != "Bo" || cs[1].Text != asked.Text || !cs[1].At.Equal(asked.At) ||
		cs[2].URL != "https://acme.atlassian.net/browse/ENG-7?focusedCommentId=10002" {
		t.Errorf("comments: %+v, %v", cs, err)
	}
	if me, err := j.Login(t.Context(), "acme/ENG"); err != nil || me != trackertest.JiraMe {
		t.Errorf("login %q, %v", me, err)
	}
}

func TestJiraWrites(t *testing.T) {
	t.Parallel()
	s := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1", Labels: []string{"a"}}, trackertest.JiraTicket{Key: "ENG-2", Moves: []string{"In Progress"}})
	j, ctx := s.Tracker(), t.Context()
	body := tracker.TriageDisclaimer + "\n\n## Findings\n- **one**\n- two"
	for _, err := range []error{
		j.Comment(ctx, jiraRef(1), body),
		j.SetLabel(ctx, jiraRef(1), "b", true),
		j.SetLabel(ctx, jiraRef(1), "a", false),
		j.MoveTo(ctx, jiraRef(1), "in review"),
		j.SetState(ctx, jiraRef(1), tracker.Closed, tracker.NotPlanned),
		j.SetState(ctx, jiraRef(1), tracker.Open, ""),
		j.SetState(ctx, jiraRef(1), tracker.Closed, ""),
		j.MoveTo(ctx, jiraRef(2), "In Progress"),
	} {
		if err != nil {
			t.Error(err)
		}
	}
	want := []string{"comment ENG-1: " + body, "label ENG-1 +b", "label ENG-1 -a", "move ENG-1 In Review", "move ENG-1 Won't Do (Won't Do)", "move ENG-1 To Do", "move ENG-1 Done (Done)", "move ENG-2 In Progress"}
	if got := s.Log(); !slices.Equal(got, want) {
		t.Errorf("wrote %q\nwant  %q", got, want)
	}
	// What is written reads back as it was.
	if cs, err := j.Comments(ctx, jiraRef(1)); err != nil || cs[0].Text != body {
		t.Errorf("read back %+v, %v", cs, err)
	}
	for name, err := range map[string]error{
		"a status it may not go to": j.MoveTo(ctx, jiraRef(2), "Done"),
		"no closing move":           j.SetState(ctx, jiraRef(2), tracker.Closed, tracker.Completed),
	} {
		if !errors.Is(err, tracker.ErrTransition) || !strings.Contains(err.Error(), "jira:acme/ENG-2") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := j.SetState(ctx, jiraRef(1), tracker.Merged, ""); err == nil {
		t.Error("a ticket was merged")
	}
	if err := j.SetState(ctx, jiraRef(1), tracker.Closed, "tired"); err == nil {
		t.Error("closed for a reason Jira has no word for")
	}
}

func TestJiraReopenedAt(t *testing.T) {
	t.Parallel()
	done := [2]string{"To Do", "Done"}
	reopened := [2]string{"Done", "To Do"}
	s := trackertest.NewJira(t,
		trackertest.JiraTicket{Key: "ENG-1", Changes: [][2]string{done, reopened, done, reopened, {"To Do", "In Progress"}}},
		trackertest.JiraTicket{Key: "ENG-2", Status: "Done", Changes: [][2]string{done, reopened, done}},
		trackertest.JiraTicket{Key: "ENG-3", Changes: [][2]string{{"To Do", "In Progress"}}},
	)
	for n, want := range map[int]time.Time{1: time.Date(2026, 10, 4, 9, 0, 0, 0, time.UTC), 2: {}, 3: {}} {
		if got, err := s.Tracker().ReopenedAt(t.Context(), jiraRef(n)); err != nil || !got.Equal(want) {
			t.Errorf("ENG-%d reopened at %v, %v; want %v", n, got, err, want)
		}
	}
}

// No error holds the token or what its command printed, and each names the site.
func TestJiraTokenIsKept(t *testing.T) {
	t.Parallel()
	const secret = "s3cret"
	s := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1"})
	for name, c := range map[string]struct {
		read func() ([]byte, error)
		says string
	}{
		"a failing command": {func() ([]byte, error) {
			return nil, fmt.Errorf("x: %w", &command.ExitError{Code: 3, Stderr: []byte(secret), Stdout: []byte(secret)})
		}, "exited 3"},
		"a command with an error of its own": {func() ([]byte, error) { return nil, errors.New(secret) }, "failed"},
		"no command":                         {func() ([]byte, error) { return nil, &exec.Error{Name: "op", Err: exec.ErrNotFound} }, `"op"`},
		"a silent command":                   {func() ([]byte, error) { return []byte(" \n"), nil }, "printed nothing"},
		"a wrong token":                      {func() ([]byte, error) { return []byte(secret), nil }, "refused"},
	} {
		j := s.With(c.read)
		_, issue := j.Issue(t.Context(), jiraRef(1))
		_, ready := j.Ready(t.Context(), "acme/ENG", tracker.Filter{})
		for _, err := range []error{issue, ready, j.Comment(t.Context(), jiraRef(1), "x")} {
			if err == nil || errors.Is(err, tracker.ErrNotFound) || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "[jira.acme]") || !strings.Contains(err.Error(), c.says) {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
	s.Down(true)
	if _, err := s.Tracker().Issue(t.Context(), jiraRef(1)); err == nil || errors.Is(err, tracker.ErrNotFound) || !strings.Contains(err.Error(), "HTTP 503: down for maintenance") {
		t.Errorf("a site that is down: %v", err)
	}
}

// A ticket that left the project keeps its old key as another's address: its text is not read.
func TestJiraMovedTicket(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(map[string]any{"key": "SEC-9", "fields": map[string]any{"summary": "hush"}})
	if err != nil {
		t.Fatal(err)
	}
	j := jiraAnswering(t, string(b))
	if is, err := j.Issue(t.Context(), jiraRef(1)); err == nil || is.Title != "" || !strings.Contains(err.Error(), "SEC-9") {
		t.Errorf("read %+v, %v", is, err)
	}
}

// Whose word a comment is, is told by the account ids that wrote and last edited it, and never by a name.
func TestJiraDiscussion(t *testing.T) {
	t.Parallel()
	s := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1", Comments: []tracker.Comment{
		{Author: trackertest.JiraMe, Name: "Ann", Text: "a"},
		{Author: "acc-mallory", Name: "Ann", Text: "b"},
		{Author: "acc-bot", Text: "c"},
		{Author: trackertest.JiraMe, Editor: "acc-mallory", Text: "d"},
		{Author: "acc-mallory", Editor: trackertest.JiraMe, Text: "e"},
		{Author: "acc-bot", Editor: trackertest.JiraMe, Text: "f"},
		{Text: "g"},
	}}, trackertest.JiraTicket{Key: "ENG-2"})
	site := s.Site(func() ([]byte, error) { return []byte(trackertest.JiraToken), nil })
	site.Trusted = []string{"acc-bot"}
	router := tracker.Router{Jira: tracker.NewJira(http.DefaultClient, map[string]tracker.JiraSite{trackertest.JiraSite: site})}
	got, err := router.Discussion(t.Context(), jiraRef(1))
	if err != nil {
		t.Fatal(err)
	}
	trusted := ""
	for _, c := range got {
		if c.Trusted {
			trusted += c.Text
		}
	}
	if len(got) != 7 || trusted != "acf" {
		t.Errorf("trusted %q of %d", trusted, len(got))
	}
	if got, err := router.Discussion(t.Context(), jiraRef(2)); err != nil || len(got) != 0 {
		t.Errorf("no comments: %+v, %v", got, err)
	}
}
