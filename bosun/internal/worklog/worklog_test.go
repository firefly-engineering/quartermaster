package worklog

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

const readJSON = `{"path":"/v/2026-12-18.md","errors":[],"note":{"projects":[
 {"repo":"o/other","parts":[],"remains":null},
 {"repo":"o/r","parts":[{"n":1},{"n":3}],"remains":{"buckets":[
   {"items":[{"id":"a","dispatch":{"pane":"s/b","ws":"/w/o/r/issue-12"}},{"id":"b"},{"id":"c","dispatch":{"pane":"s/c"}}]},
   {"items":[{"id":"d","dispatch":{"ws":"/w/o/r/ENG-4"}}]}]}}]}}`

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
	if len(p.Branches) != 2 || !p.Branches["issue-12"] || !p.Branches["ENG-4"] || p.NextPart != 4 {
		t.Errorf("project = %+v", p)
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
