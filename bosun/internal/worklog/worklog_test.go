package worklog

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

const readJSON = `{"path":"/v/2026-12-18.md","errors":[],"note":{"projects":[
 {"repo":"o/other","parts":[]},
 {"repo":"o/r","parts":[{"n":1},{"n":3}]}]},
 "records":[
  {"id":"beadwork-bw-a1b2-1","repo":"o/r","ref":"beadwork:o/r/bw-a1b2.1","dispatch":{"pane":"s/b","ws":"/w/o/r/bw-a1b2-1"}},
  {"id":"b","repo":"o/r"},
  {"id":"c","repo":"o/r","ref":"o/r#1","dispatch":{"pane":"s/c"}},
  {"id":"acme-eng-4","repo":"o/r","ref":"acme/ENG-4","dispatch":{"ws":"/w/o/r/ENG-4"}},
  {"id":"e","repo":"o/other","ref":"o/other#2","dispatch":{"ws":"/w/o/other/issue-2"}}]}`

func TestProject(t *testing.T) {
	t.Parallel()
	var got [][]string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		got = append(got, args)
		return []byte(readJSON), nil
	}
	p, err := New(run, "/c/worklog.toml").Project(t.Context(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"note", "--config", "/c/worklog.toml", "read", "{}"}; !slices.Equal(got[0], want) {
		t.Errorf("args = %q, want %q", got[0], want)
	}
	if len(p.Branches) != 2 || !p.Branches["bw-a1b2-1"] || !p.Branches["ENG-4"] || p.NextPart != 4 {
		t.Errorf("project = %+v", p)
	}
	// The ref of a dispatched item, by branch; an item with no dispatch checkout or no ref has none.
	if want := map[string]string{"bw-a1b2-1": "beadwork:o/r/bw-a1b2.1", "ENG-4": "acme/ENG-4"}; !maps.Equal(p.Refs, want) {
		t.Errorf("refs = %v, want %v", p.Refs, want)
	}
	if _, err := New(run, "").Project(t.Context(), "o/none"); err == nil || !strings.Contains(err.Error(), "no section for o/none") {
		t.Errorf("missing section error = %v", err)
	}
	if got[1][1] != "read" {
		t.Errorf("without a config, args = %q", got[1])
	}
}

func TestProjectErrors(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	if _, err := New(func(context.Context, ...string) ([]byte, error) { return nil, boom }, "").Project(t.Context(), "o/r"); !errors.Is(err, boom) {
		t.Errorf("run error = %v", err)
	}
	if _, err := New(func(context.Context, ...string) ([]byte, error) { return []byte("{"), nil }, "").Project(t.Context(), "o/r"); err == nil {
		t.Error("bad JSON accepted")
	}
}

func TestWritePart(t *testing.T) {
	t.Parallel()
	var got []string
	run := func(_ context.Context, args ...string) ([]byte, error) { got = args; return []byte("{}"), nil }
	err := New(run, "").WritePart(t.Context(), Part{Repo: "o/r", N: 2, Kind: "Land", Title: "Auto-merged", Icon: "✅", Body: "- x"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"repo":"o/r","n":2,"kind":"Land","title":"Auto-merged","icon":"✅","body":"- x"}`
	if got[1] != "part" || got[2] != want {
		t.Errorf("args = %q, want part %s", got, want)
	}
}

// TestUpsertItem: a record with a ref takes the id its ref gives, so the id is not sent, and
// Dispatch and Transition name the record by the id the worklog made; an event or an item with no
// ref is sent with its id and kind; a record the worklog finds closed is ErrClosed.
func TestUpsertItem(t *testing.T) {
	t.Parallel()
	var got [][]string
	reply := `{"created":true,"record":{"id":"acme-eng-412","state":"TODO"}}`
	run := func(_ context.Context, args ...string) ([]byte, error) {
		got = append(got, args)
		return []byte(reply), nil
	}
	c := New(run, "")
	if err := c.UpsertItem(t.Context(), NewItem{ID: "eng-412", Repo: "o/r", Bucket: AgentQueue, Title: "T", Ref: "acme/ENG-412", Tier: "design"}); err != nil {
		t.Fatal(err)
	}
	if want := `{"repo":"o/r","ref":"acme/ENG-412","title":"T","tier":"design","kind":"issue"}`; got[0][1] != "item" || got[0][2] != want {
		t.Errorf("args = %q, want item %s", got[0], want)
	}
	if err := c.Dispatch(t.Context(), "eng-412", Fresh); err != nil {
		t.Fatal(err)
	}
	if err := c.Transition(t.Context(), "eng-412", "WAITING", "question: x"); err != nil {
		t.Fatal(err)
	}
	if want := `{"item":"acme-eng-412","mode":"fresh"}`; got[1][1] != "dispatch" || got[1][2] != want {
		t.Errorf("dispatch args = %q, want %s", got[1], want)
	}
	if !strings.Contains(got[2][2], `"item":"acme-eng-412"`) {
		t.Errorf("transition args = %q", got[2])
	}

	reply = `{"created":true,"record":{"id":"bosun-error-o-r","state":"TODO"}}`
	if err := c.UpsertItem(t.Context(), NewItem{ID: "bosun-error-o-r", Repo: "o/r", Bucket: Decisions, Title: "E"}); err != nil {
		t.Fatal(err)
	}
	if want := `{"id":"bosun-error-o-r","repo":"o/r","title":"E","kind":"event"}`; got[3][2] != want {
		t.Errorf("event args = %q, want %s", got[3], want)
	}
	if err := c.UpsertItem(t.Context(), NewItem{ID: "bosun-budget", Bucket: Bosun, Title: "B"}); err != nil {
		t.Fatal(err)
	}
	if want := `{"id":"bosun-budget","title":"B","kind":"event"}`; got[4][2] != want {
		t.Errorf("note-level event args = %q, want %s", got[4], want)
	}

	reply = `{"created":false,"record":{"id":"bosun-error-o-r","state":"DONE"}}`
	if err := c.UpsertItem(t.Context(), NewItem{ID: "bosun-error-o-r", Repo: "o/r", Bucket: Decisions, Title: "E"}); !errors.Is(err, ErrClosed) {
		t.Errorf("upsert of a closed record: %v, want ErrClosed", err)
	}
}
