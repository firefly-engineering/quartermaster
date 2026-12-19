package worklog

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/claim"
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
// the upsert returns the id the worklog made, which Dispatch and Transition name it by; an event
// or an item with no ref is sent with its id and kind.
func TestUpsertItem(t *testing.T) {
	t.Parallel()
	var got [][]string
	reply := `{"created":true,"record":{"id":"acme-eng-412","state":"TODO","kind":"issue","repo":"o/r","ref":"acme/ENG-412"}}`
	run := func(_ context.Context, args ...string) ([]byte, error) {
		got = append(got, args)
		return []byte(reply), nil
	}
	c := New(run, "")
	it, err := c.UpsertItem(t.Context(), NewItem{Repo: "o/r", Kind: KindIssue, Title: "T", Ref: "acme/ENG-412", Tier: "design"})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"repo":"o/r","ref":"acme/ENG-412","title":"T","tier":"design","kind":"issue"}`; got[0][1] != "item" || got[0][2] != want {
		t.Errorf("args = %q, want item %s", got[0], want)
	}
	if it.ID != "acme-eng-412" || it.Claimed() || it.Kind != KindIssue {
		t.Errorf("item = %+v", it)
	}
	if err := c.Dispatch(t.Context(), it.ID, Fresh); err != nil {
		t.Fatal(err)
	}
	if err := c.Transition(t.Context(), it.ID, "WAITING", "question: x"); err != nil {
		t.Fatal(err)
	}
	if want := `{"item":"acme-eng-412","mode":"fresh"}`; got[1][1] != "dispatch" || got[1][2] != want {
		t.Errorf("dispatch args = %q, want %s", got[1], want)
	}
	if !strings.Contains(got[2][2], `"item":"acme-eng-412"`) {
		t.Errorf("transition args = %q", got[2])
	}

	reply = `{"created":true,"record":{"id":"bosun-error-o-r","state":"TODO"}}`
	if _, err := c.UpsertItem(t.Context(), NewItem{ID: "bosun-error-o-r", Repo: "o/r", Kind: KindEvent, Title: "E"}); err != nil {
		t.Fatal(err)
	}
	if want := `{"id":"bosun-error-o-r","repo":"o/r","title":"E","kind":"event"}`; got[3][2] != want {
		t.Errorf("event args = %q, want %s", got[3], want)
	}
	if _, err := c.UpsertItem(t.Context(), NewItem{ID: "bosun-budget", Kind: KindEvent, Title: "B"}); err != nil {
		t.Fatal(err)
	}
	if want := `{"id":"bosun-budget","title":"B","kind":"event"}`; got[4][2] != want {
		t.Errorf("event of no project, args = %q, want %s", got[4], want)
	}
}

// TestRecord: a record is read by id or by ref, in any state; a null record is none.
func TestRecord(t *testing.T) {
	t.Parallel()
	var got []string
	reply := `{"record":{"id":"web-9","state":"DONE","kind":"issue","repo":"o/web","ref":"o/web#9","title":"T"}}`
	run := func(_ context.Context, args ...string) ([]byte, error) { got = args; return []byte(reply), nil }
	c := New(run, "")
	it, ok, err := c.Record(t.Context(), RecordBy{Ref: "o/web#9"})
	if err != nil || !ok || it.ID != "web-9" || it.State != "DONE" || !it.Claimed() {
		t.Fatalf("%+v %v %v", it, ok, err)
	}
	if got[1] != "record" || got[2] != `{"ref":"o/web#9"}` {
		t.Errorf("args = %q", got)
	}
	reply = `{"record":null}`
	if _, ok, err := c.Record(t.Context(), RecordBy{ID: "x"}); ok || err != nil || got[2] != `{"id":"x"}` {
		t.Errorf("none: %v %v %q", ok, err, got)
	}
}

// TestDispatchRefused: the worklog's refusal of a claimed record is ErrClaimed, whatever else its
// text says; any other failure is not.
func TestDispatchRefused(t *testing.T) {
	t.Parallel()
	c := New(func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("exit 1: not dispatched: web-9 is IN_PROGRESS: " + claim.Refused)
	}, "")
	if err := c.Dispatch(t.Context(), "web-9", Fresh); !errors.Is(err, ErrClaimed) || !strings.Contains(err.Error(), "web-9 is IN_PROGRESS") {
		t.Errorf("refused: %v", err)
	}
	c = New(func(context.Context, ...string) ([]byte, error) { return nil, errors.New("rex not found") }, "")
	if err := c.Dispatch(t.Context(), "web-9", Fresh); err == nil || errors.Is(err, ErrClaimed) {
		t.Errorf("failure: %v", err)
	}
}
