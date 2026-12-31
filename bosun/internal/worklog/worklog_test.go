package worklog

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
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
	if want := []string{"note", "--no-wake", "--config", "/c/worklog.toml", "read", "{}"}; !slices.Equal(got[0], want) {
		t.Errorf("args = %q, want %q", got[0], want)
	}
	if len(p.Branches) != 2 || !p.Branches["bw-a1b2-1"] || !p.Branches["ENG-4"] || p.NextPart != 4 {
		t.Errorf("project = %+v", p)
	}
	// The ref of a dispatched item, by branch; an item with no dispatch checkout or no ref has none.
	if want := map[string]string{"bw-a1b2-1": "beadwork:o/r/bw-a1b2.1", "ENG-4": "acme/ENG-4"}; !maps.Equal(p.Refs, want) {
		t.Errorf("refs = %v, want %v", p.Refs, want)
	}
	if !p.Section {
		t.Errorf("section of o/r not seen: %+v", p)
	}
	// A project with no section in the journal is no error: it has no Part to go in.
	if p, err := New(run, "").Project(t.Context(), "o/none"); err != nil || p.Section || len(p.Branches) != 0 {
		t.Errorf("project with no section = %+v, %v", p, err)
	}
	if got[1][2] != "read" {
		t.Errorf("without a config, args = %q", got[1])
	}
}

// TestProjectWithoutJournal: day_read's null note leaves the records, the PRs of the IN_REVIEW
// ones among them, and no section.
func TestProjectWithoutJournal(t *testing.T) {
	t.Parallel()
	run := func(context.Context, ...string) ([]byte, error) {
		return []byte(`{"path":"","errors":[],"note":null,"records":[
 {"id":"a","state":"IN_REVIEW","repo":"o/r","ref":"o/r#1","pr":"https://github.com/o/r/pull/7","dispatch":{"ws":"/w/o/r/odd-name"}},
 {"id":"b","state":"IN_REVIEW","repo":"o/r","pr":"o/r#8","dispatch":{"ws":"/w/o/r/b"}},
 {"id":"h","state":"IN_REVIEW","repo":"o/r","pr":"o/r#12"},
 {"id":"c","state":"IN_PROGRESS","repo":"o/r","pr":"o/r#9"},
 {"id":"d","state":"IN_REVIEW","repo":"o/r","pr":"o/other#10"},
 {"id":"e","state":"IN_REVIEW","repo":"o/other","pr":"o/other#11"},
 {"id":"f","state":"IN_PROGRESS","repo":"o/r","dispatch":{"ws":"/w/o/r/issue-2"}}]}`), nil
	}
	p, err := New(run, "").Project(t.Context(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if p.Section || !maps.Equal(p.PRs, map[int]string{7: "o/r#1", 8: ""}) || !maps.Equal(p.Branches, map[string]bool{"issue-2": true, "odd-name": true, "b": true}) {
		t.Errorf("project = %+v", p)
	}
	ids := []string{}
	for _, w := range p.Watched {
		ids = append(ids, w.ID)
	}
	if !slices.Equal(ids, []string{"a", "b", "f"}) { // h, a hand-opened PR with no ws, is not watched
		t.Errorf("watched = %v", ids)
	}
}

// The checkout a run is reworked in bears a suffix its branch does not (ADR 0029).
func TestProjectReworkedRun(t *testing.T) {
	t.Parallel()
	run := func(context.Context, ...string) ([]byte, error) {
		return []byte(`{"path":"","errors":[],"note":null,"records":[
 {"id":"r-7","state":"IN_REVIEW","repo":"o/r","ref":"o/r#7","pr":"o/r#8","dispatch":{"ws":"/w/o/r/issue-7+rework"}}]}`), nil
	}
	p, err := New(run, "").Project(t.Context(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(p.Branches, map[string]bool{"issue-7": true}) || p.Refs["issue-7"] != "o/r#7" {
		t.Errorf("project = %+v", p)
	}
}

// TestProjectBatch: a fresh-dispatched batch watches its checkout name (with its members' refs),
// its members' own issue branches, and its IN_REVIEW members' PRs; a batch with no ws watches none.
func TestProjectBatch(t *testing.T) {
	t.Parallel()
	run := func(context.Context, ...string) ([]byte, error) {
		return []byte(`{"path":"","errors":[],"note":null,"records":[
 {"id":"bosun-batch-r-1","kind":"batch","state":"IN_PROGRESS","repo":"o/r","dispatch":{"pane":"p1","ws":"/w/o/r/bosun-batch-r-1"}},
 {"id":"r-1","kind":"issue","state":"IN_PROGRESS","repo":"o/r","ref":"o/r#1","batch":"bosun-batch-r-1"},
 {"id":"r-2","kind":"issue","state":"IN_REVIEW","repo":"o/r","ref":"o/r#2","batch":"bosun-batch-r-1","pr":"https://github.com/o/r/pull/12"},
 {"id":"acme-eng-3","kind":"issue","state":"IN_PROGRESS","repo":"o/r","ref":"acme/ENG-3","batch":"bosun-batch-r-1"},
 {"id":"wave-todo","kind":"batch","state":"TODO","repo":"o/r"},
 {"id":"r-9","kind":"issue","state":"IN_REVIEW","repo":"o/r","ref":"o/r#9","batch":"wave-todo","pr":"o/r#19"}]}`), nil
	}
	p, err := New(run, "").Project(t.Context(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	wantBranches := map[string]bool{"bosun-batch-r-1": true, "issue-1": true, "issue-2": true, "eng-3": true}
	if !maps.Equal(p.Branches, wantBranches) {
		t.Errorf("branches = %v, want %v", p.Branches, wantBranches)
	}
	wantRefs := map[string]string{"issue-1": "o/r#1", "issue-2": "o/r#2", "eng-3": "acme/ENG-3"}
	if !maps.Equal(p.Refs, wantRefs) {
		t.Errorf("refs = %v, want %v", p.Refs, wantRefs)
	}
	if wantPRs := map[int]string{12: "o/r#2"}; !maps.Equal(p.PRs, wantPRs) {
		t.Errorf("prs = %v, want %v", p.PRs, wantPRs)
	}
	if len(p.Batches) != 1 || !slices.Equal(p.Batches["bosun-batch-r-1"], []string{"o/r#1", "o/r#2", "acme/ENG-3"}) {
		t.Errorf("batches = %v", p.Batches)
	}
	var ids []string
	for _, w := range p.Watched {
		ids = append(ids, w.ID)
	}
	if want := []string{"bosun-batch-r-1", "r-1", "r-2", "acme-eng-3"}; !slices.Equal(ids, want) {
		t.Errorf("watched = %v, want %v", ids, want)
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
	if got[2] != "part" || got[3] != want {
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
	it, err := c.UpsertItem(t.Context(), NewItem{Repo: "o/r", Kind: vocab.KindIssue, Title: "T", Ref: "acme/ENG-412", Tier: "design"})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"repo":"o/r","ref":"acme/ENG-412","title":"T","tier":"design","kind":"issue"}`; got[0][2] != "item" || got[0][3] != want {
		t.Errorf("args = %q, want item %s", got[0], want)
	}
	if it.ID != "acme-eng-412" || it.Claimed() || it.Kind != vocab.KindIssue {
		t.Errorf("item = %+v", it)
	}
	if err := c.Dispatch(t.Context(), it.ID, Fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Transition(t.Context(), it.ID, "WAITING", "question: x"); err != nil {
		t.Fatal(err)
	}
	if want := `{"item":"acme-eng-412","mode":"fresh","unattended":true}`; got[1][2] != "dispatch" || got[1][3] != want {
		t.Errorf("dispatch args = %q, want %s", got[1], want)
	}
	if !strings.Contains(got[2][3], `"item":"acme-eng-412"`) {
		t.Errorf("transition args = %q", got[2])
	}

	reply = `{"created":true,"record":{"id":"bosun-error-o-r","state":"TODO"}}`
	if _, err := c.UpsertItem(t.Context(), NewItem{ID: "bosun-error-o-r", Repo: "o/r", Kind: vocab.KindEvent, Title: "E"}); err != nil {
		t.Fatal(err)
	}
	if want := `{"id":"bosun-error-o-r","repo":"o/r","title":"E","kind":"event"}`; got[3][3] != want {
		t.Errorf("event args = %q, want %s", got[3], want)
	}
	if _, err := c.UpsertItem(t.Context(), NewItem{ID: "bosun-budget", Kind: vocab.KindEvent, Title: "B"}); err != nil {
		t.Fatal(err)
	}
	if want := `{"id":"bosun-budget","title":"B","kind":"event"}`; got[4][3] != want {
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
	if got[2] != "record" || got[3] != `{"ref":"o/web#9"}` {
		t.Errorf("args = %q", got)
	}
	reply = `{"record":null}`
	if _, ok, err := c.Record(t.Context(), RecordBy{ID: "x"}); ok || err != nil || got[3] != `{"id":"x"}` {
		t.Errorf("none: %v %v %q", ok, err, got)
	}
}

// TestDispatchRefused: the worklog's refusal of a claimed record is ErrClaimed, whatever else its
// text says; any other failure is not.
func TestDispatchRefused(t *testing.T) {
	t.Parallel()
	c := New(func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("exit 1: not dispatched: web-9 is IN_PROGRESS: " + vocab.Refused)
	}, "")
	if err := c.Dispatch(t.Context(), "web-9", Fresh); !errors.Is(err, ErrClaimed) || !strings.Contains(err.Error(), "web-9 is IN_PROGRESS") {
		t.Errorf("refused: %v", err)
	}
	c = New(func(context.Context, ...string) ([]byte, error) { return nil, errors.New("rex not found") }, "")
	if err := c.Dispatch(t.Context(), "web-9", Fresh); err == nil || errors.Is(err, ErrClaimed) {
		t.Errorf("failure: %v", err)
	}
}

// TestDispatchIntoAFullEnvironment: the worklog's refusal at an environment's cap is ErrFull, and
// not ErrClaimed.
func TestDispatchIntoAFullEnvironment(t *testing.T) {
	t.Parallel()
	c := New(func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("exit 1: web-9: not dispatched: " + vocab.EnvironmentFull + `: environment "box" is at its cap (2/2): ^a, ^b`)
	}, "")
	err := c.Dispatch(t.Context(), "web-9", Fresh)
	if !errors.Is(err, ErrFull) || errors.Is(err, ErrClaimed) || !strings.Contains(err.Error(), "(2/2)") {
		t.Errorf("full: %v", err)
	}
}

// TestDispatchWithNoMachineFree: the worklog's wait for a machine is ErrBusy alone, and ErrHomeBusy too
// for the one with the record's checkout.
func TestDispatchWithNoMachineFree(t *testing.T) {
	t.Parallel()
	c := New(func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("exit 1: web-9: not dispatched: " + vocab.MachinesBusy + ": ash is at its cap (2/2): ^a, ^b")
	}, "")
	err := c.Dispatch(t.Context(), "web-9", Fresh)
	if !errors.Is(err, ErrBusy) || errors.Is(err, ErrFull) || errors.Is(err, ErrClaimed) || errors.Is(err, ErrHomeBusy) || !strings.Contains(err.Error(), "(2/2)") {
		t.Errorf("busy: %v", err)
	}
	c = New(func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("exit 1: web-9: not dispatched: " + vocab.CheckoutMachineBusy + ": ash is at its cap (2/2): ^a, ^b")
	}, "")
	if err := c.Dispatch(t.Context(), "web-9", Fresh); !errors.Is(err, ErrBusy) || !errors.Is(err, ErrHomeBusy) {
		t.Errorf("its checkout's machine busy: %v", err)
	}
}

// TestDispatchOfARunningWorker: the worklog's refusal while the item's agent works is ErrRunning alone.
func TestDispatchOfARunningWorker(t *testing.T) {
	t.Parallel()
	c := New(func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("exit 1: web-9: " + vocab.WorkerRunning + ": web-9 in pane w1/p1 is working; dispatch it again once it is idle or done")
	}, "")
	if err := c.Dispatch(t.Context(), "web-9", Fresh); !errors.Is(err, ErrRunning) || errors.Is(err, ErrBusy) || errors.Is(err, ErrClaimed) || !strings.Contains(err.Error(), "w1/p1") {
		t.Errorf("running: %v", err)
	}
}

// TestEnvironments: a project's environment is its entry's, else its owner's, and names its
// harnesses' preflight.
func TestEnvironments(t *testing.T) {
	t.Parallel()
	c := New(func(_ context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "projects") {
			return []byte(`{"default_accounts":[],"projects":[{"repo":"o/*","accounts":[],"environment":"box"},{"repo":"o/open","accounts":[],"environment":"open","environment_per_run":true,"elsewhere":true},{"repo":"p/none","accounts":[]}]}`), nil
		}
		return []byte(`{"harnesses":[{"harness":"claude"},{"harness":"claude","environment":"box","failures":["harness claude: x"]}],"machines":[{"machine":"shirka","failures":["nix: x"]}]}`), nil
	}, "")
	p, err := c.Projects(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string]string{"o/r": "box", "o/open": "open", "p/none": "", "z/z": ""} {
		if got := p.EnvironmentFor(repo); got != want {
			t.Errorf("%s: environment %q, want %q", repo, got, want)
		}
	}
	if !p.ElsewhereFor("o/open") || p.ElsewhereFor("o/r") {
		t.Error("elsewhere is not the project's own")
	}
	if !p.EnvironmentPerRunFor("o/open") || p.EnvironmentPerRunFor("o/r") || p.EnvironmentPerRunFor("z/z") {
		t.Error("whether each run gets one of several environments is not the project's own")
	}
	pre, machines, err := c.Preflight(t.Context())
	if len(machines) != 1 || machines[0].Machine != "shirka" || len(machines[0].Failures) != 1 {
		t.Errorf("machines %+v", machines)
	}
	if err != nil || len(pre) != 2 || len(pre["claude"].Failures) != 0 || len(pre[PreflightKey("box", "claude")].Failures) != 1 {
		t.Errorf("preflight %+v, %v", pre, err)
	}
}

// TestUpsertBatch sends the batch whole and returns its record; a refusal for a claimed member
// is ErrClaimed.
func TestUpsertBatch(t *testing.T) {
	t.Parallel()
	var got []string
	c := New(func(_ context.Context, args ...string) ([]byte, error) {
		got = args
		return []byte(`{"created":true,"record":{"id":"wave-1","state":"TODO","kind":"batch","repo":"o/r"}}`), nil
	}, "")
	b := NewBatch{ID: "wave-1", Repo: "o/r", Title: "T", Tier: "design", Prompt: "/mass-implement o/r #1 #2", Members: []string{"r-1", "r-2"}}
	it, err := c.UpsertBatch(t.Context(), b)
	if err != nil || it.ID != "wave-1" || it.Kind != vocab.KindBatch || it.Claimed() {
		t.Fatalf("%+v, %v", it, err)
	}
	want := `{"id":"wave-1","repo":"o/r","title":"T","tier":"design","prompt":"/mass-implement o/r #1 #2","members":["r-1","r-2"]}`
	if got[2] != "batch" || got[3] != want {
		t.Errorf("args = %q, want batch %s", got, want)
	}
	c = New(func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("exit 1: r-2, a member of wave-1, is IN_PROGRESS: " + vocab.Refused)
	}, "")
	if _, err := c.UpsertBatch(t.Context(), b); !errors.Is(err, ErrClaimed) {
		t.Errorf("refused: %v", err)
	}
}

func TestRefresh(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	c := New(func(context.Context, ...string) ([]byte, error) {
		return []byte(`{"applied":[{"item":"a"}],"held":[{"item":"quartermaster-486","ref":"o/r#486","reason":"signing failed: agent refused operation"}],"waits":[{"item":"r-7","ref":"o/r#7","repo":"o/r","environment":"far"}],"started":[{"item":"r-8","ref":"o/r#8","repo":"o/r","environment":"near"}],"kept_tabs":[{"item":"quartermaster-638","ref":"o/r#638","reason":"its worker quartermaster-638 in pane w1/p1 is working: its tab closes once it is idle or done","since":"2026-12-26T12:00:00Z"}],"warnings":["w"]}`), nil
	}, "")
	r, err := c.Refresh(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	wantHeld := []Held{{Item: "quartermaster-486", Reason: "signing failed: agent refused operation"}}
	wantKept := []KeptTab{{Item: "quartermaster-638", Reason: "its worker quartermaster-638 in pane w1/p1 is working: its tab closes once it is idle or done", Since: since}}
	if r.Applied != 1 || !slices.Equal(r.Held, wantHeld) || !slices.Equal(r.Waits, []Wait{{Item: "r-7", Repo: "o/r", Environment: "far"}}) || !slices.Equal(r.Started, []Started{{Item: "r-8", Repo: "o/r", Environment: "near"}}) || !slices.Equal(r.KeptTabs, wantKept) || !slices.Equal(r.Warnings, []string{"w"}) {
		t.Errorf("refresh = %+v", r)
	}
}

// Tend is a verb of the worklog's own, not of `note`, and passes the config bosun was given.
func TestTend(t *testing.T) {
	t.Parallel()
	var got []string
	c := New(func(_ context.Context, args ...string) ([]byte, error) {
		got = args
		return []byte(`{"images":[{"machine":"shirka","repo":"o/r","state":"queued","behind":"machine shirka for o/s"}]}`), nil
	}, "/w.toml")
	u := vocab.Unprepared{Machine: "shirka", Repo: "o/r"}
	out, err := c.Tend(t.Context(), vocab.Tend{Demand: []vocab.Unprepared{u}, RetryBase: time.Second})
	if err != nil || len(out.Images) != 1 || out.Images[0].Unprepared != u || out.Images[0].State != vocab.ImageQueued {
		t.Errorf("%+v, %v", out, err)
	}
	if want := []string{"environment", "tend", "--config", "/w.toml", `{"demand":[{"machine":"shirka","repo":"o/r"}],"retry_base":1000000000}`}; !slices.Equal(got, want) {
		t.Errorf("args %q, want %q", got, want)
	}
}

// TestDispatchIntoAnEnvironmentNotReady: the worklog's refusal for want of a project's template is
// ErrNotReady, however it is wrapped, and no other refusal.
func TestDispatchIntoAnEnvironmentNotReady(t *testing.T) {
	t.Parallel()
	c := New(func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("exit 1: worklog: web-9: not dispatched: " + vocab.EnvironmentNotReady + ": run `worklog environment prepare box o/web`")
	}, "")
	for _, mode := range []string{Fresh, Session} {
		err := c.Dispatch(t.Context(), "web-9", mode)
		if !errors.Is(err, ErrNotReady) || errors.Is(err, ErrFull) || errors.Is(err, ErrClaimed) || !strings.Contains(err.Error(), "prepare box o/web") {
			t.Errorf("not ready: %v", err)
		}
	}
}

// A project the worklog does not list works in the default environment; one it lists has its own entry's.
func TestDefaultEnvironment(t *testing.T) {
	t.Parallel()
	c := New(func(context.Context, ...string) ([]byte, error) {
		return []byte(`{"default_accounts":["claude"],"default_environment":"vault","default_environment_per_run":true,"projects":[{"repo":"o/*","accounts":[],"environment":"box"},{"repo":"p/none","accounts":[]}]}`), nil
	}, "")
	p, err := c.Projects(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string]string{"z/z": "vault", "o/r": "box", "p/none": ""} {
		if got := p.EnvironmentFor(repo); got != want || p.EnvironmentPerRunFor(repo) != (repo == "z/z") {
			t.Errorf("%s: environment %q, want %q", repo, got, want)
		}
	}
}

// Each warning of a dispatch that started is told with its item; an answer that does not read tells none.
func TestDispatchWarns(t *testing.T) {
	t.Parallel()
	for reply, want := range map[string]string{
		`{"mode":"fresh","warnings":["o/r: its trunk is as last fetched: x","y"]}`: "web-9: o/r: its trunk is as last fetched: x\nweb-9: y\n",
		`{"mode":"fresh"}`: "",
		"no JSON":          "",
	} {
		said := ""
		c := New(func(context.Context, ...string) ([]byte, error) { return []byte(reply), nil }, "").
			WithWarnings(func(item, line string) { said += item + ": " + line + "\n" })
		if err := c.Dispatch(t.Context(), "web-9", Fresh); err != nil {
			t.Fatal(err)
		}
		if said != want {
			t.Errorf("%s: told %q, want %q", reply, said, want)
		}
	}
}
