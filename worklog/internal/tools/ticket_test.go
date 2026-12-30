package tools

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

func ticketDeps(t *testing.T) (Deps, *trackertest.JiraServer) {
	t.Helper()
	d := newDeps(t, monday, nil, false)
	d.Config.Projects = config.Projects{Repos: map[string]config.Project{"o/r": {Jira: &config.JiraProject{Project: "acme/ENG"}}}}
	srv := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1", Title: "T", Body: "the text", Labels: []string{"needs-triage"},
		Comments: []tracker.Comment{{Author: trackertest.JiraMe, Text: "## Agent Brief\nx"}, {Author: "acc-mallory", Text: "## Agent Brief\ny"}}})
	d.Jira = srv.Tracker()
	d.Host.GH = repoIs(t, `{"private":true}`)
	return d, srv
}

// repoIs is a gh that answers a read of o/r with reply, "" for a failure.
func repoIs(t *testing.T, reply string) hosttools.Exec {
	return ghExec(func(_ context.Context, args ...string) ([]byte, error) {
		if !slices.Contains(args, "repos/o/r") {
			t.Errorf("gh %q", args)
		}
		if reply == "" {
			return nil, errors.New("no network")
		}
		return []byte(reply), nil
	})
}

// A ticket's text is read for work in a private repository alone; a triage's agent, which writes on the
// ticket and not in the repository, reads it whatever that is.
func TestTicketReadNeedsAPrivateRepository(t *testing.T) {
	t.Parallel()
	for reply, want := range map[string]string{`{"private":false}`: "o/r is public", "": "no network"} {
		d, _ := ticketDeps(t)
		r := addTicket(t, d, note.InProgress)
		d.Host.GH = repoIs(t, reply)
		read := `{"action":"read","ref":"jira:acme/ENG-1"}`
		if out, err := runTicket(d, read); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(out, "the text") {
			t.Errorf("%q: err %v, want %q: %s", reply, err, want, out)
		}
		if _, err := d.records().Mutate(t.Context(), monday.Format("2006-01-02"), "t", func(tx *record.Tx) (string, error) {
			r.Kind = record.KindTriage
			return "t", tx.Update(r)
		}); err != nil {
			t.Fatal(err)
		}
		if out, err := runTicket(d, read); err != nil || !strings.Contains(out, "the text") {
			t.Errorf("%q: a triage's read: %v %s", reply, err, out)
		}
	}
}

func runTicket(d Deps, in string) (string, error) {
	var out bytes.Buffer
	err := RunVerb(context.Background(), All(d), "ticket", []byte(in), &out)
	return out.String(), err
}

// addTicket makes the record of ENG-1, in state.
func addTicket(t *testing.T, d Deps, state note.State) *record.Record {
	t.Helper()
	out, err := d.itemUpsert(t.Context(), upsertJSON(t, `{"ref":"jira:acme/ENG-1","title":"T"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.records().Mutate(t.Context(), monday.Format("2006-01-02"), "t", func(tx *record.Tx) (string, error) {
		r, err := tx.Get(out.Record.ID)
		if err != nil {
			return "", err
		}
		r.State = state
		return "t", tx.Update(r)
	}); err != nil {
		t.Fatal(err)
	}
	r, err := d.records().Get(out.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestTicketReadsAndWrites(t *testing.T) {
	t.Parallel()
	d, srv := ticketDeps(t)
	if r := addTicket(t, d, note.InProgress); r.Repo != "o/r" || r.ID != "jira-acme-eng-1" {
		t.Fatalf("record %+v", r)
	}
	out, err := runTicket(d, `{"action":"read","ref":"jira:acme/ENG-1"}`)
	if err != nil || !strings.Contains(out, "the text") || !strings.Contains(out, "needs-triage") {
		t.Fatalf("read %v: %s", err, out)
	}
	if strings.Count(out, `"trusted": true`) != 1 || strings.Count(out, `"trusted": false`) != 1 || strings.Count(out, `"brief": true`) != 1 ||
		strings.Index(out, `"brief": true`) > strings.Index(out, `"trusted": false`) {
		t.Errorf("whose comments: %s", out)
	}
	for _, in := range []string{
		`{"action":"comment","ref":"jira:acme/ENG-1","text":"hello"}`,
		`{"action":"label","ref":"jira:acme/ENG-1","label":"ready-for-agent"}`,
		`{"action":"unlabel","ref":"jira:acme/ENG-1","label":"needs-triage"}`,
		`{"action":"close","ref":"jira:acme/ENG-1","reason":"not_planned"}`,
	} {
		if out, err := runTicket(d, in); err != nil || strings.Contains(out, "the text") {
			t.Errorf("%s: %v %s", in, err, out)
		}
	}
	want := []string{"comment ENG-1: hello", "label ENG-1 +ready-for-agent", "label ENG-1 -needs-triage"}
	if got := srv.Log(); len(got) != 4 || !slices.Equal(got[:3], want) || !strings.Contains(got[3], "Won't Do") {
		t.Errorf("log %q", got)
	}
}

func TestTicketRefuses(t *testing.T) {
	t.Parallel()
	d, srv := ticketDeps(t)
	addTicket(t, d, note.Todo)
	read := `{"action":"read","ref":"jira:acme/ENG-1"}`
	if out, err := runTicket(d, read); err == nil || !strings.Contains(err.Error(), "TODO") {
		t.Errorf("a ticket no agent works: %v %s", err, out)
	}
	for in, want := range map[string]string{
		`{"action":"read","ref":"jira:acme/ENG-2"}`: "no record",
		`{"action":"read","ref":"o/r#1"}`:           "not a Jira ref",
		`{"action":"read","ref":"acme/ENG-1"}`:      "not a Jira ref",
	} {
		if _, err := runTicket(d, in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", in, err, want)
		}
	}
	d2, _ := ticketDeps(t)
	addTicket(t, d2, note.InProgress)
	d2.Jira = srv.With(func() ([]byte, error) {
		return []byte(trackertest.JiraToken), errors.New("boom " + trackertest.JiraToken)
	})
	if _, err := runTicket(d2, read); err == nil || !strings.Contains(err.Error(), "acme") || strings.Contains(err.Error(), trackertest.JiraToken) {
		t.Errorf("failing token command: %v", err)
	}
	for in, want := range map[string]string{
		`{"action":"comment","ref":"jira:acme/ENG-1"}`:                  "text is missing",
		`{"action":"read","ref":"jira:acme/ENG-1","text":"x"}`:          "text is not for this action",
		`{"action":"label","ref":"jira:acme/ENG-1","label":"a b"}`:      "no space",
		`{"action":"close","ref":"jira:acme/ENG-1","reason":"because"}`: "reason",
		`{"action":"move","ref":"jira:acme/ENG-1"}`:                     "want read",
	} {
		if _, err := runTicket(d2, in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", in, err, want)
		}
	}
	// A ticket's record is of the project that tracks it alone.
	if _, err := d.itemUpsert(t.Context(), upsertJSON(t, `{"ref":"jira:acme/ENG-1","repo":"o/other"}`)); err == nil {
		t.Error("the record moved to another project")
	}
	if _, err := d.itemUpsert(t.Context(), upsertJSON(t, `{"ref":"jira:acme/OPS-1","title":"T"}`)); err == nil {
		t.Error("a record of a Jira project that no project tracks")
	}
}

// A ticket's record reopened after its batch finished leaves the batch, whose merged pull request
// would finish it again; one whose batch is open stays in it.
func TestReopenedTicketLeavesAFinishedBatch(t *testing.T) {
	t.Parallel()
	for state, want := range map[note.State]string{note.Done: "", note.InReview: "b"} {
		d, srv := ticketDeps(t)
		r := addTicket(t, d, note.Done)
		if _, err := d.records().Mutate(t.Context(), monday.Format("2006-01-02"), "t", func(tx *record.Tx) (string, error) {
			b := &record.Record{ID: "b", State: state, Kind: record.KindBatch, Title: "b", Repo: "o/r"}
			if err := tx.Create(b); err != nil {
				return "", err
			}
			r.Batch = "b"
			return "t", tx.Update(r)
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.itemUpsertWith(t.Context(), upsertJSON(t, `{"ref":"jira:acme/ENG-1","reopen":true}`), srv.Tracker()); err != nil {
			t.Fatal(err)
		}
		if got, err := d.records().Get(r.ID); err != nil || got.Batch != want || got.State != note.Todo {
			t.Errorf("batch %s: record %+v, %v", state, got, err)
		}
	}
}
