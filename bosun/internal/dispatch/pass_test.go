package dispatch

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// notes is a fake worklog: a day to read, and a log of every write.
type notes struct {
	day      worklog.Day
	dayErr   error
	failItem map[string]error // by item id: its upsert fails
	failDisp map[string]error // by item id: its dispatch fails
	log      []string
	prompts  map[string]string // by item id: the prompt it was created with
	// closed holds the records day_read does not list, DONE or DROPPED or claimed, by id.
	closed map[string]worklog.Item

	instructions []string       // the instruction of each dispatch that had one
	parts        []worklog.Part // every Part written
	failPart     error          // a Part write fails with it

	ids         map[string]string // by ref: the id the worklog gives it, when not recordID's
	noWorkspace map[string]bool   // by repo: it has none until OpenWorkspace opens it
	failOpen    map[string]error  // by repo: opening its workspace fails
	failRecord  error             // reading one record fails with it

	written map[string]worklog.Item // by id: the records as written since the day was read
}

// write keeps it as the record its id names now.
func (n *notes) write(it worklog.Item) worklog.Item {
	if n.written == nil {
		n.written = map[string]worklog.Item{}
	}
	n.written[it.ID] = it
	return it
}

func (n *notes) OpenWorkspace(_ context.Context, repo string) (bool, error) {
	if err := n.failOpen[repo]; err != nil {
		return false, err
	}
	if !n.noWorkspace[repo] {
		return false, nil
	}
	delete(n.noWorkspace, repo)
	n.log = append(n.log, "workspace "+repo)
	return true, nil
}

// Day starts a pass: what a test sets as the day stands for whatever was written before it.
func (n *notes) Day(context.Context) (worklog.Day, error) {
	n.written = nil
	return n.day, n.dayErr
}

// recordID is the id the worklog derives from a ref.
func recordID(ref string) string {
	r, err := tracker.ParseRef(ref, "")
	if err != nil {
		panic(err)
	}
	return vocab.RecordID(r)
}

func (n *notes) UpsertItem(_ context.Context, it worklog.NewItem) (worklog.Item, error) {
	if it.Ref != "" {
		it.ID = cmp.Or(n.ids[it.Ref], recordID(it.Ref))
	}
	if err := n.failItem[it.ID]; err != nil {
		return worklog.Item{}, err
	}
	var extra string
	if it.Prompt != nil {
		extra = " prompt-to=" + it.Prompt.To
		if n.prompts == nil {
			n.prompts = map[string]string{}
		}
		n.prompts[it.ID] = it.Prompt.Text
	}
	if it.Route != "" {
		extra = " route=" + it.Route + extra
	}
	if it.Reopen {
		extra = " reopen" + extra
	}
	n.log = append(n.log, fmt.Sprintf("item %s repo=%s kind=%q ref=%s tier=%s title=%q%s", it.ID, it.Repo, it.Kind, it.Ref, it.Tier, it.Title, extra))
	return n.write(worklog.Item{Repo: it.Repo, Kind: it.Kind, ID: it.ID, Title: it.Title, State: "TODO", Ref: it.Ref, Tier: it.Tier}), nil
}

func (n *notes) UpsertBatch(_ context.Context, b worklog.NewBatch) (worklog.Item, error) {
	if err := n.failItem[b.ID]; err != nil {
		return worklog.Item{}, err
	}
	n.log = append(n.log, fmt.Sprintf("batch %s repo=%s tier=%s members=%s", b.ID, b.Repo, b.Tier, strings.Join(b.Members, ",")))
	if n.prompts == nil {
		n.prompts = map[string]string{}
	}
	n.prompts[b.ID] = b.Prompt
	return n.write(worklog.Item{Repo: b.Repo, Kind: vocab.KindBatch, ID: b.ID, Title: b.Title, State: "TODO", Tier: b.Tier}), nil
}

// Record reads a record in any state: one written since the day was read, an open one of the day,
// or one of closed.
func (n *notes) Record(_ context.Context, by worklog.RecordBy) (worklog.Item, bool, error) {
	if n.failRecord != nil {
		return worklog.Item{}, false, n.failRecord
	}
	for _, it := range slices.Concat(slices.Collect(maps.Values(n.written)), n.day.Items, slices.Collect(maps.Values(n.closed))) {
		if by.ID != "" && it.ID == by.ID || by.Ref != "" && it.Ref == by.Ref {
			return it, true, nil
		}
	}
	return worklog.Item{}, false, nil
}

func (n *notes) Dispatch(_ context.Context, id, mode string) error {
	if err := n.failDisp[id]; err != nil {
		return err
	}
	n.log = append(n.log, "dispatch "+id+" "+mode)
	n.claim(id)
	return nil
}

func (n *notes) DispatchWith(ctx context.Context, id, mode, instruction string) error {
	if instruction == "" {
		return n.Dispatch(ctx, id, mode)
	}
	if err := n.failDisp[id]; err != nil {
		return err
	}
	n.log = append(n.log, "dispatch "+id+" "+mode+" instruction")
	n.instructions = append(n.instructions, instruction)
	n.claim(id)
	return nil
}

// claim moves the record id to IN_PROGRESS, as a dispatch does.
func (n *notes) claim(id string) {
	it, _, _ := n.Record(context.Background(), worklog.RecordBy{ID: id})
	it.ID, it.State, it.Phase = id, vocab.InProgress, vocab.PhaseWorking
	n.write(it)
}

func (n *notes) WritePart(_ context.Context, p worklog.Part) error {
	if n.failPart != nil {
		return n.failPart
	}
	n.log = append(n.log, fmt.Sprintf("part %s n=%d %s: %s", p.Repo, p.N, p.Kind, p.Title))
	n.parts = append(n.parts, p)
	return nil
}

func (n *notes) Transition(ctx context.Context, id, to, summary string) (worklog.Item, error) {
	n.log = append(n.log, fmt.Sprintf("transition %s %s %q", id, to, summary))
	it, _, _ := n.Record(ctx, worklog.RecordBy{ID: id})
	it.ID, it.State, it.Summary, it.Phase = id, to, summary, ""
	if to == vocab.Waiting { // the worklog reads the phase of a wait from its summary
		for prefix, phase := range map[string]vocab.Phase{vocab.QuestionPrefix: vocab.PhaseQuestion,
			vocab.StuckPrefix: vocab.PhaseStuck, vocab.StalledPrefix: vocab.PhaseStalled} {
			if strings.HasPrefix(summary, prefix) {
				it.Phase = phase
			}
		}
	}
	return n.write(it), nil
}

var _ Notes = (*notes)(nil)

const tier = "design"

// ghCfg is a config with the GitHub projects named in repos opted in, each with max 3.
func ghCfg(globalMax int, repos ...string) config.Config {
	cfg := config.Config{Projects: map[string]config.Project{}, Dispatch: &config.Limits{Max: globalMax}}
	for _, r := range repos {
		cfg.Projects[r] = config.Project{Dispatch: &config.Dispatch{Tier: tier, Max: 3}}
	}
	return cfg
}

func ready(repo string, n int, labels ...string) tracker.Issue {
	return tracker.Issue{Ref: tracker.Ref{Repo: repo, N: n}, Title: fmt.Sprintf("issue %d", n),
		URL: fmt.Sprintf("https://github.com/%s/issues/%d", repo, n), Labels: append([]string{tracker.Label}, labels...)}
}

func exec(t *testing.T, n *notes, gh, lin tracker.Tracker, cfg config.Config) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := Pass{Notes: n, GitHub: gh, Linear: lin, Out: &out}.Run(t.Context(), cfg)
	return out.String(), err
}

func TestDispatchesInOrder(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	for _, n := range []int{1, 2, 3} {
		f.Add(ready("o/r", n))
	}
	n := &notes{day: worklog.Day{Objectives: []worklog.Objective{
		{Text: "Ship it (o/r#3) done when merged", State: "IN_PROGRESS"},
		{Text: "Old goal o/r#1", State: "DONE"}, // settled: names nothing
	}}}
	out, err := exec(t, n, f, nil, ghCfg(2, "o/r"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`item r-3 repo=o/r kind="issue" ref=o/r#3 tier=design title="issue 3"`, "dispatch r-3 fresh",
		`item r-1 repo=o/r kind="issue" ref=o/r#1 tier=design title="issue 1"`, "dispatch r-1 fresh",
	}
	if !slices.Equal(n.log, want) {
		t.Errorf("log\n got %q\nwant %q", n.log, want)
	}
	if !strings.Contains(out, "o/r#3: dispatched ^r-3 in o/r") {
		t.Errorf("out = %q", out)
	}
}

func TestCapsHold(t *testing.T) {
	t.Parallel()
	live := func(repo, id string) worklog.Item {
		return worklog.Item{Repo: repo, ID: id, State: "IN_PROGRESS", Dispatch: &vocab.Marker{Ws: "/w/" + repo + "/" + id}, Ref: repo + "#" + strings.TrimPrefix(id, "i")}
	}
	tests := []struct {
		name  string
		items []worklog.Item
		cfg   config.Config
		want  []string
	}{
		{"global cap full", []worklog.Item{live("o/a", "i50"), live("o/b", "i51")}, ghCfg(2, "o/a", "o/b"), nil},
		{"global cap with a slot left", []worklog.Item{live("o/a", "i50")}, ghCfg(2, "o/a", "o/b"), []string{"dispatch a-1 fresh"}},
		{"project cap full", []worklog.Item{live("o/a", "i50"), live("o/a", "i51"), live("o/a", "i52")}, ghCfg(9, "o/a", "o/b"), []string{"dispatch b-1 fresh"}},
		{"a done dispatch is not live", []worklog.Item{{Repo: "o/a", ID: "i50", State: "DONE", Dispatch: &vocab.Marker{Ws: "/w/x"}, Ref: "o/a#50"}, {Repo: "o/b", ID: "i51", State: "DROPPED", Dispatch: &vocab.Marker{Ws: "/w/y"}}}, ghCfg(1, "o/a"), []string{"dispatch a-1 fresh"}},
		{"a session marker is not a fresh one", []worklog.Item{{Repo: "o/a", ID: "i50", State: "IN_PROGRESS", Dispatch: &vocab.Marker{Pane: "s/p"}, Ref: "o/a#50"}}, ghCfg(1, "o/a"), []string{"dispatch a-1 fresh"}},
		{"an IN_REVIEW dispatch does not hold a slot", []worklog.Item{{Repo: "o/a", ID: "i50", State: "IN_REVIEW", Dispatch: &vocab.Marker{Ws: "/w/x"}, Ref: "o/a#50"}}, ghCfg(1, "o/a"), []string{"dispatch a-1 fresh"}},
		{"a WAITING dispatch does not hold a slot", []worklog.Item{{Repo: "o/a", ID: "i50", State: "WAITING", Dispatch: &vocab.Marker{Ws: "/w/x"}, Ref: "o/a#50"}}, ghCfg(1, "o/a"), []string{"dispatch a-1 fresh"}},
		{"a TODO item with a checkout does not hold a slot", []worklog.Item{{Repo: "o/a", ID: "i50", State: "TODO", Dispatch: &vocab.Marker{Ws: "/w/x"}, Ref: "o/a#50"}}, ghCfg(1, "o/a"), []string{"dispatch a-1 fresh"}},
		{"live dispatches of other projects count globally", []worklog.Item{live("o/z", "i60")}, ghCfg(1, "o/a"), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(ready("o/a", 1))
			f.Add(ready("o/b", 1))
			n := &notes{day: worklog.Day{Items: tt.items}}
			if _, err := exec(t, n, f, nil, tt.cfg); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, l := range n.log {
				if strings.HasPrefix(l, "dispatch ") {
					got = append(got, l)
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("dispatches %q, want %q", got, tt.want)
			}
		})
	}
}

func TestProjectCapPassesOver(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/a", 1))
	f.Add(ready("o/a", 2))
	f.Add(ready("o/b", 1))
	cfg := ghCfg(5, "o/a", "o/b")
	cfg.Projects["o/a"] = config.Project{Dispatch: &config.Dispatch{Tier: tier, Max: 1, Weight: 9}}
	n := &notes{}
	if _, err := exec(t, n, f, nil, cfg); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(n.log, "\n")
	if !strings.Contains(got, "dispatch a-1 fresh") || strings.Contains(got, "a-2") || !strings.Contains(got, "dispatch b-1 fresh") {
		t.Errorf("log:\n%s", got)
	}
}

func TestNeverTwiceAndNeverHuman(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/r", 1))                    // has a live dispatch
	f.Add(ready("o/r", 2))                    // IN_REVIEW with a dispatch
	f.Add(ready("o/r", 3, "ready-for-human")) // supervised
	f.Add(ready("o/r", 4))                    // an item the human owns, in progress, no marker
	f.Add(ready("o/r", 5))                    // a finished item
	f.Add(ready("o/r", 6))                    // two items for it
	f.Add(ready("o/r", 7))                    // a TODO item with a session marker
	f.Add(ready("o/r", 8))                    // free
	item := func(n int, state string) worklog.Item {
		return worklog.Item{Repo: "o/r", ID: fmt.Sprintf("x%d", n), State: state, Ref: fmt.Sprintf("o/r#%d", n)}
	}
	live := item(1, "IN_PROGRESS")
	live.Dispatch = &vocab.Marker{Ws: "/w/o/r/issue-1"}
	review := item(2, "IN_REVIEW")
	review.Dispatch = &vocab.Marker{Ws: "/w/o/r/issue-2"}
	piloted := item(7, "TODO")
	piloted.Dispatch = &vocab.Marker{Pane: "s/p"}
	n := &notes{day: worklog.Day{Items: []worklog.Item{live, review, item(4, "IN_PROGRESS"), item(5, "DONE"),
		item(6, "TODO"), {Repo: "o/r", ID: "y6", State: "TODO", Ref: "o/r#6"}, piloted}}}
	if _, err := exec(t, n, f, nil, ghCfg(9, "o/r")); err != nil {
		t.Fatal(err)
	}
	want := []string{`item r-8 repo=o/r kind="issue" ref=o/r#8 tier=design title="issue 8"`, "dispatch r-8 fresh"}
	if !slices.Equal(n.log, want) {
		t.Errorf("log\n got %q\nwant %q", n.log, want)
	}
}

// An item for the issue that has no dispatch, still TODO, is dispatched as it is: no new item.
func TestRetriesATodoItem(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/r", 1))
	n := &notes{day: worklog.Day{Items: []worklog.Item{{Repo: "o/r", Kind: vocab.KindIssue, ID: "mine", State: "TODO", Ref: "o/r#1"}}}}
	if _, err := exec(t, n, f, nil, ghCfg(3, "o/r")); err != nil {
		t.Fatal(err)
	}
	if want := []string{"dispatch mine fresh"}; !slices.Equal(n.log, want) {
		t.Errorf("log %q, want %q", n.log, want)
	}
}

func TestFailedDispatchGoesOn(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/r", 1))
	f.Add(ready("o/r", 2))
	f.Add(ready("o/r", 3))
	n := &notes{failDisp: map[string]error{"r-1": errors.New("rex not found on PATH")}, failItem: map[string]error{"r-2": errors.New("no such bucket")}}
	out, err := exec(t, n, f, nil, ghCfg(9, "o/r"))
	if err == nil || !strings.Contains(err.Error(), "o/r#1: ^r-1 stays TODO: rex not found on PATH") || !strings.Contains(err.Error(), "o/r#2: no such bucket") {
		t.Fatalf("err = %v", err)
	}
	// The failed item is left TODO (never transitioned or dropped), and the third still went.
	got := strings.Join(n.log, "\n")
	if strings.Contains(got, "transition") || !strings.Contains(got, "dispatch r-3 fresh") || !strings.Contains(out, "o/r#3: dispatched") {
		t.Errorf("log:\n%s\nout: %s", got, out)
	}
}

// A project whose identity refuses it an unsandboxed run fails alone, with the reason, and is no wait.
func TestIdentityRefusalIsItsProjectsAlone(t *testing.T) {
	t.Parallel()
	const why = "not dispatched: the work of o/a is identity work's, and an unsandboxed agent would do it as the default GitHub login of its machine"
	f := trackertest.New(t)
	f.Add(ready("o/a", 1))
	f.Add(ready("o/b", 2))
	n := &notes{failDisp: map[string]error{"a-1": errors.New(why), "r-1": errors.New(why)}}
	out, err := exec(t, n, f, nil, ghCfg(9, "o/a", "o/b"))
	if err == nil || !strings.Contains(err.Error(), "stays TODO: "+why) {
		t.Errorf("err = %v, want the reason", err)
	}
	if !strings.Contains(out, "o/b#2: dispatched") || strings.Contains(out, "o/a#1: dispatched") {
		t.Errorf("out: %s\nlog: %q", out, n.log)
	}
}

// A dispatch that fails still takes its slot of the pass, so a broken setup tries at most max
// issues, not every ready one.
func TestFailedDispatchTakesItsSlot(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	fails := map[string]error{}
	for i := 1; i <= 5; i++ {
		f.Add(ready("o/r", i))
		fails[fmt.Sprintf("r-%d", i)] = errors.New("boom")
	}
	n := &notes{failDisp: fails}
	_, err := exec(t, n, f, nil, ghCfg(2, "o/r"))
	if err == nil || strings.Count(err.Error(), "boom") != 2 {
		t.Errorf("err = %v, want two failures", err)
	}
}

func TestOptIn(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/in", 1))
	f.Add(ready("o/out", 1))
	cfg := ghCfg(9, "o/in")
	cfg.Projects["o/out"] = config.Project{} // no dispatch table
	n := &notes{}
	if _, err := exec(t, n, f, nil, cfg); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(n.log, "\n"); !strings.Contains(got, "in-1") || strings.Contains(got, "out-1") {
		t.Errorf("log:\n%s", got)
	}
	// With no project opted in, nothing is read: not the note, not a tracker.
	n2 := &notes{dayErr: errors.New("must not be read")}
	if out, err := exec(t, n2, nil, nil, config.Config{Projects: map[string]config.Project{"o/out": {}}}); err != nil || out != "" {
		t.Errorf("out %q, err %v", out, err)
	}
}

func TestFilterAndNoNote(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/r", 1))
	cfg := ghCfg(9, "o/r")
	cfg.Filter = &config.Filter{Assignee: []string{"me"}}
	n := &notes{}
	if _, err := exec(t, n, f, nil, cfg); err != nil {
		t.Fatal(err)
	}
	if got := f.Filters(); len(got) != 1 || !slices.Equal(got[0].Assignees, []string{tracker.Me}) {
		t.Errorf("Ready filters %+v, want the config's assignee filter", got)
	}
	if len(n.log) != 0 {
		t.Errorf("an unassigned issue was picked: %q", n.log)
	}

	n = &notes{dayErr: errors.New("boom")}
	if _, err := exec(t, n, f, nil, ghCfg(9, "o/r")); err == nil {
		t.Error("a read that failed was not reported")
	}
}

func TestTrackerFailureGoesOn(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/b", 1))
	n := &notes{}
	// o/a has no GitHub tracker problem here, but a nil tracker is one for every project.
	_, err := exec(t, n, nil, nil, ghCfg(9, "o/a"))
	if err == nil || !strings.Contains(err.Error(), "o/a: gh is not available") {
		t.Errorf("err = %v", err)
	}
}

// linearCfg has two projects of one Linear team, and a third GitHub one.
func linearCfg(second bool) config.Config {
	cfg := ghCfg(9, "o/web")
	team := &config.LinearSource{Team: "acme/ENG"}
	cfg.Projects["o/web"] = config.Project{Linear: team, Dispatch: &config.Dispatch{Tier: tier, Max: 3, Weight: 2}}
	if second {
		cfg.Projects["o/api"] = config.Project{Linear: team, Dispatch: &config.Dispatch{Tier: tier, Max: 3}}
	}
	return cfg
}

func linReady(n int, labels ...string) tracker.Issue {
	return tracker.Issue{Ref: tracker.Ref{Workspace: "acme", Team: "ENG", N: n}, Title: fmt.Sprintf("lin %d", n),
		URL: fmt.Sprintf("https://linear.app/acme/issue/ENG-%d", n), Labels: append([]string{tracker.Label}, labels...)}
}

func TestLinearSoleCandidateAndProject(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(linReady(1))
	n := &notes{}
	if _, err := exec(t, n, nil, f, linearCfg(false)); err != nil {
		t.Fatal(err)
	}
	want := []string{`item acme-eng-1 repo=o/web kind="issue" ref=acme/ENG-1 tier=design title="lin 1"`, "dispatch acme-eng-1 fresh"}
	if !slices.Equal(n.log, want) {
		t.Errorf("log\n got %q\nwant %q", n.log, want)
	}

	// Two projects of the team narrowed by Linear project: the issue's own picks the repo.
	cfg := linearCfg(true)
	web, api := "Web", "Api"
	cfg.Projects["o/web"] = config.Project{Linear: &config.LinearSource{Team: "acme/ENG", Project: &web}, Dispatch: cfg.Projects["o/web"].Dispatch}
	cfg.Projects["o/api"] = config.Project{Linear: &config.LinearSource{Team: "acme/ENG", Project: &api}, Dispatch: cfg.Projects["o/api"].Dispatch}
	f = trackertest.New(t)
	is := linReady(2)
	is.Project = "Api"
	f.Add(is)
	n = &notes{}
	if _, err := exec(t, n, nil, f, cfg); err != nil {
		t.Fatal(err)
	}
	if len(n.log) != 2 || !strings.Contains(n.log[0], "repo=o/api") {
		t.Errorf("log %q, want one item in o/api", n.log)
	}
}

func TestLinearLabelResolves(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(linReady(1, "repo:api"))
	n := &notes{}
	if _, err := exec(t, n, nil, f, linearCfg(true)); err != nil {
		t.Fatal(err)
	}
	if len(n.log) != 2 || !strings.Contains(n.log[0], "repo=o/api") || n.log[1] != "dispatch acme-eng-1 fresh" {
		t.Errorf("log %q", n.log)
	}
}

func TestLinearUnresolvedDispatchesATriage(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(linReady(1))
	n := &notes{}
	out, err := exec(t, n, nil, f, linearCfg(true))
	if err != nil {
		t.Fatal(err)
	}
	// One triage item, in the first candidate's section, then its session dispatch. No
	// implementation dispatch: there is no repo yet.
	if len(n.log) != 2 || !strings.HasPrefix(n.log[0], `item which-repo-eng-1 repo=o/api kind="triage" ref= tier=design title="Triage ENG-1: which repo?" prompt-to=o/api`) ||
		n.log[1] != "dispatch which-repo-eng-1 session" {
		t.Fatalf("log %q", n.log)
	}
	if !strings.Contains(out, "dispatched a triage agent") {
		t.Errorf("out %q", out)
	}
	// The prompt names the issue, lists the candidates and gives both ways out.
	prompt := n.prompts["which-repo-eng-1"]
	for _, w := range []string{"ENG-1: lin 1", "- o/api\n- o/web\n", "`repo:<repo>`", "comment on the issue", "`" + LabelNeedsInfo + "`", "https://linear.app/acme/issue/ENG-1"} {
		if !strings.Contains(prompt, w) {
			t.Errorf("prompt lacks %q:\n%s", w, prompt)
		}
	}
}

// A failing preflight does not hold the triage of an unresolved Linear issue, whether the failure
// is on the harness's own entry or in a named environment, while a pick of the same project is
// still held.
func TestLinearUnresolvedTriageNotHeldByPreflight(t *testing.T) {
	t.Parallel()
	for name, env := range map[string]string{"harness entry": "", "named environment": "box"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := linearCfg(true)
			if env != "" {
				cfg = boxed(cfg, "o/api")
			}
			f := trackertest.New(t)
			f.Add(linReady(1))
			f.Add(linReady(2, "repo:api"))
			n := &notes{}
			var out strings.Builder
			p := Pass{Notes: n, Linear: f, Out: &out, Rituals: quotaRituals,
				Preflight: map[string][]string{worklog.PreflightKey(env, "agy"): {"harness agy: x"}}}
			if err := p.Run(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			if got := dispatched(n); !slices.Equal(got, []string{"dispatch which-repo-eng-1 session"}) {
				t.Errorf("dispatched %q, want unresolved triage only (pick held)\n%s", got, &out)
			}
		})
	}
}

func TestLinearTriageStates(t *testing.T) {
	t.Parallel()
	triageItem := func(state string, marked bool) worklog.Item {
		it := worklog.Item{Repo: "o/api", ID: "which-repo-eng-1", State: state}
		if marked {
			it.Dispatch = &vocab.Marker{Pane: "s/p"}
		}
		return it
	}
	tests := []struct {
		name   string
		labels []string
		items  []worklog.Item
		want   []string
	}{
		{"agent working: nothing", nil, []worklog.Item{triageItem("TODO", true)}, nil},
		{"agent's dispatch failed: dispatched again", nil, []worklog.Item{triageItem("TODO", false)}, []string{"dispatch which-repo-eng-1 session"}},
		{"asked and waiting: nothing", []string{LabelNeedsInfo}, []worklog.Item{triageItem("WAITING", false)}, nil},
		{"agent gave up: the question is written", []string{LabelNeedsInfo}, []worklog.Item{triageItem("TODO", true)},
			[]string{`transition which-repo-eng-1 WAITING "question: which repo?"`}},
		{"label without an item: the item is made waiting", []string{LabelNeedsInfo}, nil,
			[]string{`item which-repo-eng-1 repo=o/api kind="triage" ref= tier= title="ENG-1: lin 1 (https://linear.app/acme/issue/ENG-1)"`,
				`transition which-repo-eng-1 WAITING "question: which repo?"`}},
		{"triage finished without a decision: nothing again", nil, []worklog.Item{triageItem("DONE", true)}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(linReady(1, tt.labels...))
			n := &notes{day: worklog.Day{Items: tt.items}}
			if _, err := exec(t, n, nil, f, linearCfg(true)); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(n.log, tt.want) {
				t.Errorf("log\n got %q\nwant %q", n.log, tt.want)
			}
		})
	}
}

// A "which repo?" triage whose agent went idle and left its record IN_PROGRESS moves to WAITING
// with a stalled summary; a working or blocked agent, or no rex, leaves it alone.
func TestLinearTriageStalledAgent(t *testing.T) {
	t.Parallel()
	stalledLog := []string{`transition which-repo-eng-1 WAITING "stalled: triage agent idle in pane s/p"`}
	const stalledOut = "acme/ENG-1: ^which-repo-eng-1 stalled: triage agent idle in pane s/p: moved to WAITING"
	for _, tt := range []struct {
		name    string
		pane    string
		labels  []string
		agents  Agents
		wantLog []string
		wantOut string
		wantErr string
	}{
		{"idle moves to WAITING", "s/p", nil, &agents{status: map[string]string{"s/p": "idle"}}, stalledLog, stalledOut, ""},
		{"done moves to WAITING", "s/p", nil, &agents{status: map[string]string{"s/p": "done"}}, stalledLog, stalledOut, ""},
		{"pane gone moves to WAITING", "s/p", nil, &agents{status: map[string]string{}}, stalledLog, stalledOut, ""},
		{"working leaves it alone", "s/p", nil, &agents{status: map[string]string{"s/p": "working"}}, nil, "", ""},
		{"blocked leaves it alone", "s/p", nil, &agents{status: map[string]string{"s/p": "blocked"}}, nil, "", ""},
		{"no rex leaves it alone", "s/p", nil, nil, nil, "", ""},
		{"no pane leaves it alone", "", nil, &agents{status: map[string]string{}}, nil, "", ""},
		{"needs-info asks question even when idle", "s/p", []string{LabelNeedsInfo}, &agents{status: map[string]string{"s/p": "idle"}},
			[]string{`transition which-repo-eng-1 WAITING "question: which repo?"`}, "asks which", ""},
		{"rex error fails without moving", "s/p", nil, &agents{err: errors.New("rex down")}, nil, "", "rex: rex down"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(linReady(1, tt.labels...))
			n := &notes{day: worklog.Day{Items: []worklog.Item{
				{Repo: "o/api", ID: "which-repo-eng-1", State: "IN_PROGRESS", Dispatch: &vocab.Marker{Pane: tt.pane}},
			}}}
			var out bytes.Buffer
			err := Pass{Notes: n, Linear: f, Agents: tt.agents, Out: &out}.Run(t.Context(), linearCfg(true))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if !slices.Equal(n.log, tt.wantLog) {
				t.Errorf("log\n got %q\nwant %q", n.log, tt.wantLog)
			}
			if tt.wantOut != "" && !strings.Contains(out.String(), tt.wantOut) {
				t.Errorf("out %q, want %q", out.String(), tt.wantOut)
			}
			if tt.wantOut == "" && out.Len() != 0 {
				t.Errorf("out %q, want empty", out.String())
			}
		})
	}
}

// The `question:` item is written even when the caps are full: it dispatches nothing.
func TestLinearQuestionIgnoresCaps(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(linReady(1, LabelNeedsInfo))
	cfg := linearCfg(true)
	cfg.Dispatch.Max = 1
	n := &notes{day: worklog.Day{Items: []worklog.Item{{Repo: "o/web", ID: "a", State: "IN_PROGRESS", Dispatch: &vocab.Marker{Ws: "/w"}}}}}
	if _, err := exec(t, n, nil, f, cfg); err != nil {
		t.Fatal(err)
	}
	if len(n.log) != 2 || !strings.HasPrefix(n.log[1], "transition which-repo-eng-1 WAITING") {
		t.Errorf("log %q", n.log)
	}
	// ... but a triage agent needs a slot, and the cap is reported.
	f = trackertest.New(t)
	f.Add(linReady(1))
	n = &notes{day: n.day}
	out, err := exec(t, n, nil, f, cfg)
	if err != nil || len(n.log) != 0 {
		t.Errorf("err %v, log %q", err, n.log)
	}
	if !strings.Contains(out, "dispatch: o/web: at global cap (1/1): ^a\n") {
		t.Errorf("out = %q, want global cap line naming ^a", out)
	}
}

// Once the developer has answered with a `repo:` label, the question is closed and the issue
// dispatched.
func TestLinearAnsweredQuestionCloses(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(linReady(1, LabelNeedsInfo, "repo:web"))
	n := &notes{day: worklog.Day{Items: []worklog.Item{{Repo: "o/api", ID: "which-repo-eng-1", State: "WAITING"}}}}
	if _, err := exec(t, n, nil, f, linearCfg(true)); err != nil {
		t.Fatal(err)
	}
	if len(n.log) != 3 || !strings.HasPrefix(n.log[0], `transition which-repo-eng-1 DONE "answered: acme/ENG-1 belongs to o/web"`) ||
		!strings.Contains(n.log[1], "repo=o/web") || n.log[2] != "dispatch acme-eng-1 fresh" {
		t.Errorf("log %q", n.log)
	}
}

// Once the issue resolves to a repo, an IN_PROGRESS triage record whose agent has stopped is
// closed too, and the issue is picked for that repo; a running agent or missing rex leaves the
// triage record open.
func TestLinearAnsweredInProgressClosesWhenStopped(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		pane      string
		agents    Agents
		wantClose bool
		wantErr   string
	}{
		{"idle closes it", "s/p", &agents{status: map[string]string{"s/p": "idle"}}, true, ""},
		{"done closes it", "s/p", &agents{status: map[string]string{"s/p": "done"}}, true, ""},
		{"pane gone closes it", "s/p", &agents{status: map[string]string{}}, true, ""},
		{"working leaves it open", "s/p", &agents{status: map[string]string{"s/p": "working"}}, false, ""},
		{"blocked leaves it open", "s/p", &agents{status: map[string]string{"s/p": "blocked"}}, false, ""},
		{"no rex leaves it open", "s/p", nil, false, ""},
		{"no pane leaves it open", "", &agents{status: map[string]string{}}, false, ""},
		{"rex error leaves it open and reports", "s/p", &agents{err: errors.New("rex down")}, false, "rex: rex down"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(linReady(1, "repo:web"))
			n := &notes{day: worklog.Day{Items: []worklog.Item{
				{Repo: "o/api", ID: "which-repo-eng-1", State: "IN_PROGRESS", Dispatch: &vocab.Marker{Pane: tt.pane}},
			}}}
			err := Pass{Notes: n, Linear: f, Agents: tt.agents}.Run(t.Context(), linearCfg(true))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			want := []string{
				`item acme-eng-1 repo=o/web kind="issue" ref=acme/ENG-1 tier=design title="lin 1"`,
				"dispatch acme-eng-1 fresh",
			}
			if tt.wantClose {
				want = append([]string{`transition which-repo-eng-1 DONE "answered: acme/ENG-1 belongs to o/web"`}, want...)
			}
			if !slices.Equal(n.log, want) {
				t.Errorf("log\n got %q\nwant %q", n.log, want)
			}
		})
	}
}

// The item's own section is the repo, ahead of every label (the resolver's first step).
func TestLinearItemSectionResolves(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(linReady(1, "repo:api"))
	n := &notes{day: worklog.Day{Items: []worklog.Item{{Repo: "o/web", Kind: vocab.KindIssue, ID: "mine", State: "TODO", Ref: "acme/ENG-1"}}}}
	if _, err := exec(t, n, nil, f, linearCfg(true)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"dispatch mine fresh"}; !slices.Equal(n.log, want) {
		t.Errorf("log %q, want %q", n.log, want)
	}
}

// A Linear issue whose candidates did not opt in is nobody's to pick or triage.
func TestLinearCandidatesNotOptedIn(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(linReady(1))
	cfg := linearCfg(true)
	pr := cfg.Projects["o/api"]
	pr.Dispatch = nil
	cfg.Projects["o/api"] = pr
	n := &notes{}
	// Only o/web opted in, but the issue could be o/api's too: it is unresolved, and o/web, the
	// one enabled candidate, triages it.
	if _, err := exec(t, n, nil, f, cfg); err != nil {
		t.Fatal(err)
	}
	if len(n.log) != 2 || !strings.Contains(n.log[0], "repo=o/web") {
		t.Errorf("log %q", n.log)
	}
	// A label that names the repo that did not opt in resolves to it, and nobody picks it.
	f = trackertest.New(t)
	f.Add(linReady(1, "repo:api"))
	n = &notes{}
	if _, err := exec(t, n, nil, f, cfg); err != nil || len(n.log) != 0 {
		t.Errorf("err %v log %q", err, n.log)
	}
}

// With a cap full, a GitHub project's issues are not even listed, and the pass says why in one
// line per project, naming the cap, the count against it, and the records holding the slots.
func TestFullCapListsNothing(t *testing.T) {
	t.Parallel()
	live := func(repo, id string) worklog.Item {
		return worklog.Item{Repo: repo, ID: id, State: "IN_PROGRESS", Dispatch: &vocab.Marker{Ws: "/w/" + id}}
	}
	t.Run("project cap", func(t *testing.T) {
		t.Parallel()
		f := trackertest.New(t)
		f.Add(ready("o/a", 1))
		f.Add(ready("o/a", 2)) // still one line for the project, not one per issue
		n := &notes{day: worklog.Day{Items: []worklog.Item{live("o/a", "x")}}}
		cfg := ghCfg(3, "o/a")
		cfg.Projects["o/a"].Dispatch.Max = 1
		s := newSink()
		var out bytes.Buffer
		if err := (Pass{Notes: n, GitHub: f, Out: &out, Events: s}).Run(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		if len(f.Filters()) != 0 {
			t.Errorf("Ready called %d times, want 0", len(f.Filters()))
		}
		if len(s.raised) != 0 {
			t.Errorf("events raised = %v, want none", s.raised)
		}
		want := "dispatch: o/a: at project cap (1/1): ^x\n"
		if out.String() != want {
			t.Errorf("out = %q, want %q", out.String(), want)
		}
	})
	t.Run("project cap passes over one project while another with a free slot runs", func(t *testing.T) {
		t.Parallel()
		f := trackertest.New(t)
		f.Add(ready("o/a", 1))
		f.Add(ready("o/b", 1))
		// Unsorted in day.Items to check the line sorts record ids.
		n := &notes{day: worklog.Day{Items: []worklog.Item{live("o/a", "a-9"), live("o/a", "a-2")}}}
		cfg := ghCfg(5, "o/a", "o/b")
		cfg.Projects["o/a"].Dispatch.Max = 2
		out, err := exec(t, n, f, nil, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if len(f.Filters()) != 1 {
			t.Errorf("Ready called %d times, want 1 (o/b only)", len(f.Filters()))
		}
		want := "dispatch: o/a: at project cap (2/2): ^a-2, ^a-9\ndispatch: o/b#1: dispatched ^b-1 in o/b\n"
		if out != want {
			t.Errorf("out = %q, want %q", out, want)
		}
	})
	t.Run("free slot prints no cap line", func(t *testing.T) {
		t.Parallel()
		f := trackertest.New(t)
		f.Add(ready("o/a", 1))
		n := &notes{day: worklog.Day{Items: []worklog.Item{live("o/a", "x")}}}
		cfg := ghCfg(3, "o/a")
		cfg.Projects["o/a"].Dispatch.Max = 2
		out, err := exec(t, n, f, nil, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "cap") {
			t.Errorf("out = %q, want no cap line", out)
		}
		if len(f.Filters()) != 1 {
			t.Errorf("Ready called %d times, want 1", len(f.Filters()))
		}
	})
	t.Run("global cap names the global cap and all holding records", func(t *testing.T) {
		t.Parallel()
		f := trackertest.New(t)
		f.Add(ready("o/a", 1))
		f.Add(ready("o/a", 2))
		f.Add(ready("o/b", 1))
		// Includes an unconfigured project o/z that also holds a global slot.
		n := &notes{day: worklog.Day{Items: []worklog.Item{live("o/z", "z-1"), live("o/a", "a-5")}}}
		cfg := ghCfg(2, "o/a", "o/b")
		out, err := exec(t, n, f, nil, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if len(f.Filters()) != 0 {
			t.Errorf("Ready called %d times, want 0", len(f.Filters()))
		}
		want := "dispatch: o/a: at global cap (2/2): ^a-5, ^z-1\ndispatch: o/b: at global cap (2/2): ^a-5, ^z-1\n"
		if out != want {
			t.Errorf("out = %q, want %q", out, want)
		}
	})
	t.Run("slot taken by unblock earlier in the pass is named at cap", func(t *testing.T) {
		t.Parallel()
		f := trackertest.New(t)
		f.Add(ready("o/r", 1))
		rv := &reviews{
			prs:    map[string][]automerge.Open{"o/r": {pr(5, "sha1")}},
			checks: map[string][]automerge.Check{"sha1": {red("lint")}},
		}
		n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}}
		var out bytes.Buffer
		if err := (Pass{Notes: n, GitHub: f, Reviews: rv, Out: &out}).Run(t.Context(), ghCfg(1, "o/r")); err != nil {
			t.Fatal(err)
		}
		if len(f.Filters()) != 0 {
			t.Errorf("Ready called %d times, want 0", len(f.Filters()))
		}
		if !strings.Contains(out.String(), "dispatch: o/r: at global cap (1/1): ^r-5\n") {
			t.Errorf("out = %q, want global cap line naming ^r-5", out.String())
		}
	})
	t.Run("slot taken by triage earlier in the pass is named at cap", func(t *testing.T) {
		t.Parallel()
		f := triageGH(t, newIssue(2, "ann"), ready("o/r", 1))
		n := &notes{}
		out, err := exec(t, n, f, nil, triageCfg(1, "o/r"))
		if err != nil {
			t.Fatal(err)
		}
		if len(f.Filters()) != 0 {
			t.Errorf("Ready called %d times, want 0", len(f.Filters()))
		}
		if !strings.Contains(out, "dispatch: o/r: at global cap (1/1): ^r-2\n") {
			t.Errorf("out = %q, want global cap line naming ^r-2", out)
		}
	})
}

// A TODO record with no marker is retried when it is an issue; a TODO record of another kind
// (a triage, a decision) is not work bosun starts, and the pass says why it skipped the issue.
func TestTodoRecordKind(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		kind     vocab.Kind
		wantLog  []string
		wantSkip bool
	}{
		{vocab.KindIssue, []string{"dispatch mine fresh"}, false},
		{"triage", nil, true},
		{"decision", nil, true},
		{"", nil, true},
	} {
		t.Run(string(tt.kind), func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(ready("o/r", 1))
			n := &notes{day: worklog.Day{Items: []worklog.Item{{Repo: "o/r", Kind: tt.kind, ID: "mine", State: "TODO", Ref: "o/r#1"}}}}
			out, err := exec(t, n, f, nil, ghCfg(3, "o/r"))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(n.log, tt.wantLog) {
				t.Errorf("log %q, want %q", n.log, tt.wantLog)
			}
			if skipped := strings.Contains(out, "o/r#1: skipped: ^mine is a TODO"); skipped != tt.wantSkip {
				t.Errorf("out %q, skip reported = %v, want %v", out, skipped, tt.wantSkip)
			}
		})
	}
}

// The claim check (ADR 0021): a record of the issue's ref that is past TODO claims it, whatever
// the day it was made, and whether day_read lists it (open) or not (DONE, DROPPED). Nothing is
// written or dispatched.
func TestClaimedRecordIsNotPicked(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		n    *notes
		want string
	}{
		{"in progress, made on an earlier day",
			&notes{day: worklog.Day{Items: []worklog.Item{{Repo: "o/r", Kind: "issue", ID: "r-1", State: "IN_PROGRESS", Ref: "o/r#1", Dispatch: &vocab.Marker{Ws: "/w/r/issue-1"}}}}},
			"o/r#1: skipped: ^r-1 is IN_PROGRESS"},
		{"in review",
			&notes{day: worklog.Day{Items: []worklog.Item{{Repo: "o/r", Kind: "issue", ID: "r-1", State: "IN_REVIEW", Ref: "o/r#1"}}}},
			"o/r#1: skipped: ^r-1 is IN_REVIEW"},
		{"done, closed",
			&notes{closed: map[string]worklog.Item{"r-1": {Repo: "o/r", Kind: "issue", ID: "r-1", State: "DONE", Ref: "o/r#1"}}},
			"o/r#1: skipped: ^r-1 is DONE"},
		{"dropped, closed",
			&notes{closed: map[string]worklog.Item{"r-1": {Repo: "o/r", Kind: "issue", ID: "r-1", State: "DROPPED", Ref: "o/r#1"}}},
			"o/r#1: skipped: ^r-1 is DROPPED"},
		{"TODO with pane from a send",
			&notes{day: worklog.Day{Items: []worklog.Item{{Repo: "o/r", Kind: "issue", ID: "r-1", State: "TODO", Ref: "o/r#1", Dispatch: &vocab.Marker{Pane: "w1/p2"}}}}},
			"o/r#1: skipped: ^r-1 is TODO with pane w1/p2 from a send"},
		{"TODO with ws",
			&notes{day: worklog.Day{Items: []worklog.Item{{Repo: "o/r", Kind: "issue", ID: "r-1", State: "TODO", Ref: "o/r#1", Dispatch: &vocab.Marker{Ws: "/w/r/issue-1"}}}}},
			"o/r#1: skipped: ^r-1 is TODO with ws /w/r/issue-1"},
		{"TODO with ws and pane",
			&notes{day: worklog.Day{Items: []worklog.Item{{Repo: "o/r", Kind: "issue", ID: "r-1", State: "TODO", Ref: "o/r#1", Dispatch: &vocab.Marker{Pane: "w1/p2", Ws: "/w/r/issue-1"}}}}},
			"o/r#1: skipped: ^r-1 is TODO with ws /w/r/issue-1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(ready("o/r", 1))
			out, err := exec(t, tt.n, f, nil, ghCfg(3, "o/r"))
			if err != nil {
				t.Fatal(err)
			}
			if len(tt.n.log) != 0 || !strings.Contains(out, tt.want) {
				t.Errorf("log %q, out %q, want no writes and %q", tt.n.log, out, tt.want)
			}
		})
	}
}

// A DONE issue record is reopened and dispatched when its issue was reopened on its tracker since
// it finished, once, and skipped otherwise.
func TestDoneRecordOfAReopenedIssue(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		reopened   time.Time
		answered   string
		noKind     bool
		dispatched bool
	}{
		"never reopened":            {},
		"reopened since":            {reopened: at, dispatched: true},
		"reopened, of no kind":      {reopened: at, noKind: true, dispatched: true}, // the table's: an issue's
		"reopened again":            {reopened: at, answered: "2026-10-04T09:00:00Z", dispatched: true},
		"reopened before it closed": {reopened: at.AddDate(0, 0, -10)},
		"reopening answered":        {reopened: at, answered: at.Format(time.RFC3339)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(ready("o/r", 1))
			if !c.reopened.IsZero() {
				f.SetReopened(tracker.Ref{Repo: "o/r", N: 1}, c.reopened)
			}
			rec := worklog.Item{Repo: "o/r", Kind: vocab.KindIssue, ID: "r-1", State: "DONE", Ref: "o/r#1", Closed: "2026-10-01", Reopened: c.answered}
			if c.noKind {
				rec.Kind = ""
			}
			n := &notes{closed: map[string]worklog.Item{"r-1": rec}}
			out, err := exec(t, n, f, nil, ghCfg(3, "o/r"))
			if err != nil {
				t.Fatal(err)
			}
			if !c.dispatched {
				if len(n.log) != 0 || !strings.Contains(out, `worklog note item '{"id":"r-1","reopen":true,"kind":"issue"}'`) {
					t.Errorf("log %q, out %q", n.log, out)
				}
				return
			}
			if len(n.log) != 2 || !strings.Contains(n.log[0], "reopen") || n.log[1] != "dispatch r-1 fresh" {
				t.Errorf("log %q", n.log)
			}
		})
	}
}

// A DONE record of a beadwork: ref whose task was reopened after it closed, and is ready, is
// reopened and dispatched through SyncedBeadwork's ReopenReader.
func TestDoneRecordOfAReopenedBeadworkTask(t *testing.T) {
	t.Parallel()
	const (
		readyJSON    = `[{"id":"bw-a1b2","title":"Private task","status":"open","labels":["ready-for-agent"],"priority":1}]`
		reopenedJSON = `[{"hash":"a","timestamp":"2026-09-28 08:00","author":"ann","intent":"create bw-a1b2"},{"hash":"b","timestamp":"2026-10-01 12:00","author":"ann","intent":"close bw-a1b2"},{"hash":"c","timestamp":"2026-10-05 09:00","author":"ann","intent":"reopen bw-a1b2"}]`
	)
	for name, c := range map[string]struct {
		history    string
		answered   string
		dispatched bool
	}{
		"reopened since":            {history: reopenedJSON, dispatched: true},
		"never reopened":            {history: `[{"hash":"a","timestamp":"2026-09-28 08:00","author":"ann","intent":"create bw-a1b2"}]`},
		"reopened before it closed": {history: `[{"hash":"c","timestamp":"2026-09-30 09:00","author":"ann","intent":"reopen bw-a1b2"}]`},
		"reopening answered":        {history: reopenedJSON, answered: "2026-10-05T09:00:00Z"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bw := tracker.NewSyncedBeadwork(tracker.NewBeadwork(func(_ context.Context, _ string, args ...string) ([]byte, error) {
				switch args[0] {
				case "sync":
					return nil, nil
				case "ready":
					return []byte(readyJSON), nil
				case "history":
					return []byte(c.history), nil
				default:
					return nil, fmt.Errorf("unexpected bw %v", args)
				}
			}, func(p string) (string, error) { return "/co/" + p, nil }))
			n := &notes{closed: map[string]worklog.Item{"beadwork-bw-a1b2": {
				Repo: "o/r", Kind: "issue", ID: "beadwork-bw-a1b2", State: "DONE",
				Ref: "beadwork:o/r/bw-a1b2", Closed: "2026-10-01", Reopened: c.answered,
			}}}
			out, err := execPrivate(t, n, trackertest.New(t), bw, nil, privateCfg(3, nil))
			if err != nil {
				t.Fatal(err)
			}
			if !c.dispatched {
				if len(n.log) != 0 || !strings.Contains(out, `worklog note item '{"id":"beadwork-bw-a1b2","reopen":true,"kind":"issue"}'`) {
					t.Errorf("log %q, out %q", n.log, out)
				}
				return
			}
			if len(n.log) != 2 || !strings.Contains(n.log[0], "reopen") || n.log[1] != "dispatch beadwork-bw-a1b2 fresh" {
				t.Errorf("log %q", n.log)
			}
		})
	}
}

// A dispatch the worklog refuses because the record was claimed since the read is a skip: no
// error, no event.
func TestRefusedDispatchIsASkip(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/r", 1))
	n := &notes{failDisp: map[string]error{"r-1": fmt.Errorf("worklog note dispatch: not dispatched: r-1 is IN_PROGRESS: %w", worklog.ErrClaimed)}}
	ev := events.New(nil)
	var out bytes.Buffer
	err := Pass{Notes: n, GitHub: f, Out: &out, Events: ev}.Run(t.Context(), ghCfg(3, "o/r"))
	if err != nil {
		t.Fatalf("err %v", err)
	}
	if !strings.Contains(out.String(), "o/r#1: skipped: ^r-1 was claimed meanwhile") {
		t.Errorf("out %q", out.String())
	}
	var raised bytes.Buffer
	_ = ev.Flush(t.Context(), &flushNotes{raised: &raised})
	if raised.Len() != 0 {
		t.Errorf("events raised: %s", raised.String())
	}
}

// flushNotes records every item an event flush writes.
type flushNotes struct{ raised *bytes.Buffer }

func (f *flushNotes) Day(context.Context) (worklog.Day, error) { return worklog.Day{}, nil }
func (f *flushNotes) UpsertItem(_ context.Context, it worklog.NewItem) (worklog.Item, error) {
	f.raised.WriteString(it.ID + "\n")
	return worklog.Item{ID: it.ID}, nil
}
func (f *flushNotes) Record(context.Context, worklog.RecordBy) (worklog.Item, bool, error) {
	return worklog.Item{}, false, nil
}
func (f *flushNotes) OpenWorkspace(context.Context, string) (bool, error) { return false, nil }
func (f *flushNotes) Transition(context.Context, string, string, string) (worklog.Item, error) {
	return worklog.Item{}, nil
}

// The caps count the agents that run (ADR 0028): a run that waits on the publisher has none, so
// it holds no slot, and one that waits on the reviewer holds the reviewer's. So a run between two
// stages (ADR 0029), which is awaiting, holds none, and one whose responder works holds one.
func TestCapsCountRunningAgentsByPhase(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		phase    vocab.Phase
		dispatch bool
	}{
		{"", false}, // a record with a checkout and no phase is taken to run
		{vocab.PhaseWorking, false},
		{vocab.PhaseReview, false},
		{vocab.PhaseAwaiting, true},
		{vocab.PhaseRefused, true},
	} {
		t.Run(string(c.phase), func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(ready("o/r", 1))
			n := &notes{day: worklog.Day{Items: []worklog.Item{{Repo: "o/r", ID: "x", State: "IN_PROGRESS", Dispatch: &vocab.Marker{Ws: "/w"}, Phase: c.phase}}}}
			if _, err := exec(t, n, f, nil, ghCfg(1, "o/r")); err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(n.log, "dispatch r-1 fresh"); got != c.dispatch {
				t.Errorf("dispatched = %v, want %v; log %q", got, c.dispatch, n.log)
			}
		})
	}
}

// A quiet pass prints nothing.
func TestQuietPass(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	n := &notes{day: worklog.Day{Items: []worklog.Item{{Repo: "o/r", ID: "x", State: "IN_PROGRESS", Dispatch: &vocab.Marker{Ws: "/w"}}}}}
	if out, err := exec(t, n, f, nil, ghCfg(2, "o/r")); err != nil || out != "" {
		t.Errorf("out %q, err %v", out, err)
	}
}

func TestHumanGatedCount(t *testing.T) {
	t.Parallel()
	review := func(repo, id string, ws bool) worklog.Item {
		it := worklog.Item{Repo: repo, ID: id, State: "IN_REVIEW"}
		if ws {
			it.Dispatch = &vocab.Marker{Ws: "/w/" + id}
		}
		return it
	}
	cfg := ghCfg(9, "o/r", "o/merged", "o/other")
	cfg.Projects["o/merged"] = config.Project{Dispatch: cfg.Projects["o/merged"].Dispatch, AutoMerge: &config.AutoMerge{}}
	items := []worklog.Item{
		review("o/r", "a", true), review("o/r", "b", false), // both count: a marker is not needed
		review("o/merged", "c", true),  // a policy covers it
		review("o/unknown", "d", true), // no dispatch table
		{Repo: "o/r", ID: "e", State: "IN_PROGRESS", Dispatch: &vocab.Marker{Ws: "/w/e"}},
		{Repo: "o/r", ID: "f", State: "DONE"},
		review("o/other", "g", true),
	}
	r := &run{cfg: cfg, day: worklog.Day{Items: items}}
	if got := r.humanGated([]string{"o/merged", "o/other", "o/r"}); got != 3 {
		t.Errorf("humanGated = %d, want 3", got)
	}
}

func TestMaxInReviewHoldsPicksNotUnblock(t *testing.T) {
	t.Parallel()
	ptr := func(n int) *int { return &n }
	tests := []struct {
		name     string
		limit    *int
		wantHold bool
	}{
		{"unset", nil, false},
		{"below", ptr(3), false},
		{"at", ptr(2), true},
		{"above", ptr(1), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(ready("o/r", 1))
			rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
			n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5),
				{Repo: "o/r", ID: "r-6", State: "IN_REVIEW"}}}}
			cfg := ghCfg(9, "o/r")
			cfg.Dispatch.MaxInReview = tt.limit
			var out strings.Builder
			if err := (Pass{Notes: n, GitHub: f, Reviews: rv, Out: &out}).Run(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			picked := slices.Contains(n.log, "dispatch r-1 fresh")
			if picked == tt.wantHold {
				t.Errorf("picked = %v, want %v; log %q", picked, !tt.wantHold, n.log)
			}
			if !slices.Contains(n.log, "dispatch r-5 fresh instruction") {
				t.Errorf("unblock did not run: %q", n.log)
			}
			held := strings.Contains(out.String(), "held back new picks: 2 IN_REVIEW item(s) wait on you, max_in_review is")
			if held != tt.wantHold || strings.Count(out.String(), "held back") > 1 {
				t.Errorf("out %q", out.String())
			}
		})
	}
}

// bwTask is a private task of o/r, ready for an agent, with beadwork's priority p (P0 to P4)
// already mapped by its tracker, as Priority.
func bwTask(task string, prio int, labels ...string) tracker.Issue {
	ref := tracker.Ref{Repo: "o/r", Task: task}
	return tracker.Issue{Ref: ref, Title: "task " + task, URL: ref.URL(), Priority: prio,
		Labels: append([]string{tracker.Label}, labels...)}
}

// privateCfg is o/r opted in with a private tracker checked out at /co/o/r.
func privateCfg(globalMax int, flt *config.Filter) config.Config {
	cfg := ghCfg(globalMax, "o/r")
	pr := cfg.Projects["o/r"]
	pr.Private, pr.Filter = &private.Config{Remote: "priv"}, flt
	cfg.ProjectsRoot = "/co" // its checkout is /co/o/r
	cfg.Projects["o/r"] = pr
	return cfg
}

func execPrivate(t *testing.T, n *notes, gh, bw tracker.Tracker, git private.Git, cfg config.Config) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := Pass{Notes: n, GitHub: gh, Beadwork: bw, Git: git, Out: &out}.Run(t.Context(), cfg)
	return out.String(), err
}

// TestPrivateTasksJoinTheQueue ranks a project's private tasks with its shared issues, under its
// caps: priorities map onto one scale, an objective naming a task by its id comes first.
func TestPrivateTasksJoinTheQueue(t *testing.T) {
	t.Parallel()
	g, b := trackertest.New(t), trackertest.New(t)
	g.Add(func() tracker.Issue { is := ready("o/r", 1); is.Priority = 3; return is }())
	b.Add(bwTask("bw-low1", 4))
	b.Add(bwTask("bw-urg1", 1))
	b.Add(bwTask("bw-none", 0))
	b.Add(bwTask("bw-human", 1, tracker.LabelHuman))
	b.Add(bwTask("bw-objv", 4))
	n := &notes{day: worklog.Day{Objectives: []worklog.Objective{{Text: "Land bw-objv first", State: "IN_PROGRESS"}}}}
	cfg := privateCfg(4, nil) // four slots of five candidates: bw-none, with no priority, misses out
	cfg.Projects["o/r"].Dispatch.Max = 4
	out, err := execPrivate(t, n, g, b, nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`item beadwork-bw-objv repo=o/r kind="issue" ref=beadwork:o/r/bw-objv tier=design title="task bw-objv"`, "dispatch beadwork-bw-objv fresh",
		`item beadwork-bw-urg1 repo=o/r kind="issue" ref=beadwork:o/r/bw-urg1 tier=design title="task bw-urg1"`, "dispatch beadwork-bw-urg1 fresh",
		`item r-1 repo=o/r kind="issue" ref=o/r#1 tier=design title="issue 1"`, "dispatch r-1 fresh",
		`item beadwork-bw-low1 repo=o/r kind="issue" ref=beadwork:o/r/bw-low1 tier=design title="task bw-low1"`, "dispatch beadwork-bw-low1 fresh",
	}
	if !slices.Equal(n.log, want) {
		t.Errorf("log\n got %q\nwant %q", n.log, want)
	}
	if !strings.Contains(out, "beadwork:o/r/bw-urg1: dispatched ^beadwork-bw-urg1 in o/r") {
		t.Errorf("out = %q", out)
	}
}

func TestPrivateTasksHoldTheProjectCap(t *testing.T) {
	t.Parallel()
	g, b := trackertest.New(t), trackertest.New(t)
	g.Add(ready("o/r", 1))
	b.Add(bwTask("bw-aaaa", 2))
	cfg := privateCfg(9, nil)
	cfg.Projects["o/r"].Dispatch.Max = 1
	n := &notes{}
	if _, err := execPrivate(t, n, g, b, nil, cfg); err != nil {
		t.Fatal(err)
	}
	if len(n.log) != 2 || n.log[1] != "dispatch beadwork-bw-aaaa fresh" { // the task is the more urgent of the two
		t.Errorf("log %q", n.log)
	}
}

func TestPrivateOnlyForProjectsWithOne(t *testing.T) {
	t.Parallel()
	g, b := trackertest.New(t), trackertest.New(t)
	b.Add(bwTask("bw-aaaa", 2))
	n := &notes{}
	if _, err := execPrivate(t, n, g, b, nil, ghCfg(9, "o/r")); err != nil {
		t.Fatal(err)
	}
	if len(n.log) != 0 || len(b.Filters()) != 0 {
		t.Errorf("a project with no private tracker had one read: %q", n.log)
	}
}

// TestPrivateFilters resolves `me` to the checkout's git user.name for the private tracker only,
// passes an explicit name through, and hands filter.beadwork on.
func TestPrivateFilters(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		filter   *config.Filter
		git      private.Git
		wantAsgn []string
		wantBW   []string
		wantErr  string
	}{
		{"me is the user.name", &config.Filter{Assignee: []string{"me", "ann"}}, gitName("Yann H\n", nil),
			[]string{"Yann H", "ann"}, nil, ""},
		{"an explicit name passes through, with no git", &config.Filter{Assignee: []string{"ann"}}, nil,
			[]string{"ann"}, nil, ""},
		{"filter.beadwork reaches the tracker", &config.Filter{Beadwork: []string{"--label", "backend"}}, nil,
			nil, []string{"--label", "backend"}, ""},
		{"me with no git", &config.Filter{Assignee: []string{"me"}}, nil, nil, nil, "git is not available"},
		{"me with git failing", &config.Filter{Assignee: []string{"me"}}, gitName("", errors.New("exit 1")), nil, nil, "user.name"},
		{"me with an empty user.name", &config.Filter{Assignee: []string{"me"}}, gitName("\n", nil), nil, nil, "user.name is empty"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			g, b := trackertest.New(t), trackertest.New(t)
			n := &notes{}
			_, err := execPrivate(t, n, g, b, c.git, privateCfg(9, c.filter))
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) || len(b.Filters()) != 0 {
					t.Fatalf("err %v, reads %+v", err, b.Filters())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := b.Filters()
			if len(got) != 1 || !slices.Equal(got[0].Assignees, c.wantAsgn) || !slices.Equal(got[0].Beadwork, c.wantBW) {
				t.Errorf("private filter %+v, want assignees %v beadwork %v", got, c.wantAsgn, c.wantBW)
			}
			// The shared tracker keeps `me` as written.
			if sh := g.Filters(); len(sh) != 1 || !slices.Equal(sh[0].Assignees, c.filter.Assignee) {
				t.Errorf("shared filter %+v", sh)
			}
		})
	}
}

// gitName is a git whose `config user.name` prints out, or fails with err, and which asserts the
// checkout it is asked in.
func gitName(out string, err error) private.Git {
	return func(_ context.Context, args ...string) ([]byte, error) {
		if !slices.Equal(args, []string{"-C", "/co/o/r", "config", "user.name"}) {
			return nil, fmt.Errorf("unexpected git %q", args)
		}
		return []byte(out), err
	}
}

func TestPrivateFailureLeavesSharedWork(t *testing.T) {
	t.Parallel()
	g := trackertest.New(t)
	g.Add(ready("o/r", 1))
	n := &notes{}
	_, err := execPrivate(t, n, g, nil, nil, privateCfg(9, nil)) // no beadwork tracker
	if err == nil || !strings.Contains(err.Error(), "o/r: beadwork is not available") {
		t.Errorf("err = %v", err)
	}
	if len(n.log) != 2 || n.log[1] != "dispatch r-1 fresh" {
		t.Errorf("shared work not dispatched: %q", n.log)
	}
}

func TestTierlessProjectUpsertsNoTier(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/r", 1))
	cfg := ghCfg(2, "o/r")
	cfg.Projects["o/r"] = config.Project{Dispatch: &config.Dispatch{Max: 3}}
	n := &notes{}
	if _, err := exec(t, n, f, nil, cfg); err != nil {
		t.Fatal(err)
	}
	want := []string{`item r-1 repo=o/r kind="issue" ref=o/r#1 tier= title="issue 1"`, "dispatch r-1 fresh"}
	if !slices.Equal(n.log, want) {
		t.Errorf("log\n got %q\nwant %q", n.log, want)
	}
}

// The issue's tier:<name> label becomes the item's tier (ADR 0020); a missing label, or one
// naming no tier, leaves the project's fallback, and the unknown one is said once.
func TestTierLabelSetsItemTier(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		labels   []string
		project  string // the project's fallback tier
		wantTier string
		wantSaid bool
	}{
		{"a tier label", []string{"tier:complex-implementation"}, "", "complex-implementation", false},
		{"it beats the project's tier", []string{"tier:refactoring"}, "design", "refactoring", false},
		{"no label", nil, "", "", false},
		{"no label keeps the project's", nil, "design", "design", false},
		{"another label", []string{"bug"}, "", "", false},
		{"an unknown tier", []string{"tier:nonsense"}, "", "", true},
		{"an empty tier", []string{"tier:"}, "", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(ready("o/r", 1, tt.labels...))
			cfg := ghCfg(2, "o/r")
			cfg.Projects["o/r"] = config.Project{Dispatch: &config.Dispatch{Tier: tt.project, Max: 3}}
			n := &notes{}
			out, err := exec(t, n, f, nil, cfg)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{fmt.Sprintf(`item r-1 repo=o/r kind="issue" ref=o/r#1 tier=%s title="issue 1"`, tt.wantTier), "dispatch r-1 fresh"}
			if !slices.Equal(n.log, want) {
				t.Errorf("log\n got %q\nwant %q", n.log, want)
			}
			if said := strings.Count(out, "names no tier"); (said == 1) != tt.wantSaid || said > 1 {
				t.Errorf("said %d times, want said=%v:\n%s", said, tt.wantSaid, out)
			}
		})
	}
}

// A running which-repo triage (kind triage, IN_PROGRESS, working agent) holds one slot of the
// global cap and one of its project's; an idle agent holds none.
func TestLinearWhichRepoHoldsCap(t *testing.T) {
	t.Parallel()
	t.Run("global cap max=1 dispatches nothing else while working", func(t *testing.T) {
		t.Parallel()
		gh := trackertest.New(t)
		gh.Add(ready("o/gh", 1))
		lin := trackertest.New(t)
		lin.Add(linReady(2, "repo:web"))
		cfg := linearCfg(true)
		cfg.Projects["o/gh"] = config.Project{Dispatch: &config.Dispatch{Tier: tier, Max: 1}}
		cfg.Dispatch.Max = 1
		n := &notes{day: worklog.Day{Items: []worklog.Item{
			{Repo: "o/api", Kind: vocab.KindTriage, ID: "which-repo-eng-1", State: vocab.InProgress, Dispatch: &vocab.Marker{Pane: "s/p"}},
		}}}
		ag := &agents{status: map[string]string{"s/p": "working"}}
		if err := (Pass{Notes: n, GitHub: gh, Linear: lin, Agents: ag}).Run(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		if len(n.log) != 0 {
			t.Errorf("log = %q, want nothing dispatched at global cap", n.log)
		}
	})
	t.Run("project cap holds its project and leaves another with room", func(t *testing.T) {
		t.Parallel()
		lin := trackertest.New(t)
		lin.Add(linReady(2, "repo:api"))
		lin.Add(linReady(3, "repo:web"))
		cfg := linearCfg(true)
		cfg.Dispatch.Max = 2
		cfg.Projects["o/api"].Dispatch.Max = 1
		cfg.Projects["o/web"].Dispatch.Max = 1
		n := &notes{day: worklog.Day{Items: []worklog.Item{
			{Repo: "o/api", Kind: vocab.KindTriage, ID: "which-repo-eng-1", State: vocab.InProgress, Dispatch: &vocab.Marker{Pane: "s/p"}},
		}}}
		ag := &agents{status: map[string]string{"s/p": "working"}}
		if err := (Pass{Notes: n, Linear: lin, Agents: ag}).Run(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		want := []string{
			`item acme-eng-3 repo=o/web kind="issue" ref=acme/ENG-3 tier=design title="lin 3"`,
			"dispatch acme-eng-3 fresh",
		}
		if !slices.Equal(n.log, want) {
			t.Errorf("log\n got %q\nwant %q", n.log, want)
		}
	})
	t.Run("idle agent holds no slot", func(t *testing.T) {
		t.Parallel()
		lin := trackertest.New(t)
		lin.Add(linReady(2, "repo:web"))
		cfg := linearCfg(true)
		cfg.Dispatch.Max = 1
		n := &notes{day: worklog.Day{Items: []worklog.Item{
			{Repo: "o/api", Kind: vocab.KindTriage, ID: "which-repo-eng-1", State: vocab.InProgress, Dispatch: &vocab.Marker{Pane: "s/p"}},
		}}}
		ag := &agents{status: map[string]string{"s/p": "idle"}}
		if err := (Pass{Notes: n, Linear: lin, Agents: ag}).Run(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		want := []string{
			`item acme-eng-2 repo=o/web kind="issue" ref=acme/ENG-2 tier=design title="lin 2"`,
			"dispatch acme-eng-2 fresh",
		}
		if !slices.Equal(n.log, want) {
			t.Errorf("log\n got %q\nwant %q", n.log, want)
		}
	})
}
