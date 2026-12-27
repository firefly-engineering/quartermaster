package dispatch

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/readystate"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/skills"
)

func under(is tracker.Issue, repo string, n int) tracker.Issue {
	is.Parent = tracker.Ref{Repo: repo, N: n}
	return is
}

func todo(n int, batch string) worklog.Item {
	return worklog.Item{Repo: "o/r", Kind: vocab.KindIssue, ID: fmt.Sprintf("r-%d", n), State: "TODO", Ref: fmt.Sprintf("o/r#%d", n), Batch: batch}
}

func batchRec(id, state string) worklog.Item {
	return worklog.Item{Repo: "o/r", Kind: vocab.KindBatch, ID: id, State: state}
}

// writes is the log without the creation of issue records.
func writes(n *notes) []string {
	var out []string
	for _, l := range n.log {
		if !strings.HasPrefix(l, "item ") {
			out = append(out, l)
		}
	}
	return out
}

// TestGroupDispatchesOneBatch: a chain and an epic sibling go as one batch, each with its own
// record, in dependency order; an unrelated issue goes alone. The batch takes one slot.
func TestGroupDispatchesOneBatch(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(under(ready("o/r", 1), "o/r", 90))
	f.Add(under(blockedBy(ready("o/r", 2), blocker("O/r", 5, tracker.Open)), "o/r", 90))
	f.Add(under(ready("o/r", 5), "o/x", 91))
	f.Add(ready("o/r", 7))
	f.Add(ready("o/r", 8))
	n := &notes{}
	out, err := exec(t, n, f, nil, ghCfg(2, "o/r"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`item r-1 repo=o/r kind="issue" ref=o/r#1 tier=design title="issue 1"`,
		`item r-5 repo=o/r kind="issue" ref=o/r#5 tier=design title="issue 5"`,
		`item r-2 repo=o/r kind="issue" ref=o/r#2 tier=design title="issue 2"`,
		"batch bosun-batch-r-1 repo=o/r tier=design members=r-1,r-5,r-2", "dispatch bosun-batch-r-1 fresh",
		`item r-7 repo=o/r kind="issue" ref=o/r#7 tier=design title="issue 7"`, "dispatch r-7 fresh",
	}
	if !slices.Equal(n.log, want) {
		t.Errorf("log\n got %q\nwant %q", n.log, want)
	}
	prompt := "/mass-implement o/r #1 #5 #2\n\nGlobal context: https://github.com/o/r/issues/90 https://github.com/o/x/issues/91"
	if got := n.prompts["bosun-batch-r-1"]; got != prompt {
		t.Errorf("prompt %q, want %q", got, prompt)
	}
	if !strings.Contains(out, "dispatch: o/r #1 #5 #2: dispatched ^bosun-batch-r-1 in o/r") || strings.Contains(out, "waits on") {
		t.Errorf("out:\n%s", out)
	}
}

// TestCrossRepoEpic: an epic that spans repos gives one batch per repo.
func TestCrossRepoEpic(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	for _, repo := range []string{"o/a", "o/b"} {
		f.Add(under(ready(repo, 1), "o/a", 90))
		f.Add(under(ready(repo, 2), "o/a", 90))
	}
	n := &notes{}
	if _, err := exec(t, n, f, nil, ghCfg(9, "o/a", "o/b")); err != nil {
		t.Fatal(err)
	}
	want := []string{"batch bosun-batch-a-1 repo=o/a tier=design members=a-1,a-2", "dispatch bosun-batch-a-1 fresh",
		"batch bosun-batch-b-1 repo=o/b tier=design members=b-1,b-2", "dispatch bosun-batch-b-1 fresh"}
	if got := writes(n); !slices.Equal(got, want) {
		t.Errorf("log\n got %q\nwant %q", got, want)
	}
}

func TestLinearBatchPrompt(t *testing.T) {
	t.Parallel()
	is := func(n int) member {
		return member{candidate: candidate{issue: tracker.Issue{Ref: tracker.Ref{Workspace: "acme", Team: "ENG", N: n}, Parent: tracker.Ref{Workspace: "acme", Team: "ENG", N: 1}}}}
	}
	r := &run{cfg: ghCfg(1, "o/r")}
	n := &notes{}
	r.Notes = n
	ms := []member{is(7), is(8)}
	ms[0].id, ms[1].id = "acme-eng-7", "acme-eng-8"
	c, ok := r.batch(candidate{repo: "o/r"}, ms)
	if !ok {
		t.Fatal("held")
	}
	if err := c.run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := n.prompts["bosun-batch-acme-eng-7"], "/mass-implement o/r acme/ENG-7 acme/ENG-8\n\nGlobal context: https://linear.app/acme/issue/ENG-1"; got != want {
		t.Errorf("prompt %q, want %q", got, want)
	}
}

// TestBatchPasses: what a pass writes for a pair of related issues, by what the records say.
func TestBatchPasses(t *testing.T) {
	t.Parallel()
	alone := todo(1, "")
	alone.State, alone.Dispatch = "IN_PROGRESS", &vocab.Marker{Ws: "/w/issue-1"}
	inBatch := todo(1, "bosun-batch-r-1")
	inBatch.State = "IN_PROGRESS"
	review := todo(1, "")
	review.State = "IN_REVIEW"
	basic := todo(2, "")
	basic.Tier = "basic-implementation"
	const fresh = "batch bosun-batch-r-2 repo=o/r tier=design members=r-2,r-3"
	tests := []struct {
		name   string
		items  []worklog.Item
		closed map[string]worklog.Item
		want   []string
	}{
		{"1 runs alone: no batch around it", []worklog.Item{alone}, nil, []string{"dispatch r-2 fresh", "dispatch r-3 fresh"}},
		{"1 runs in a batch: the rest form another", []worklog.Item{inBatch, batchRec("bosun-batch-r-1", "IN_PROGRESS")}, nil, []string{fresh, "dispatch bosun-batch-r-2 fresh"}},
		{"1 is in review: the rest group", []worklog.Item{review}, nil, []string{fresh, "dispatch bosun-batch-r-2 fresh"}},
		{"a record's own tier differs", []worklog.Item{basic}, nil,
			[]string{"batch bosun-batch-r-1 repo=o/r tier=complex-implementation members=r-1,r-2,r-3", "dispatch bosun-batch-r-1 fresh"}},
		{"a batch that failed to start is rewritten", []worklog.Item{todo(1, "bosun-batch-r-1"), todo(2, "bosun-batch-r-1"), batchRec("bosun-batch-r-1", "TODO")}, nil,
			[]string{"batch bosun-batch-r-1 repo=o/r tier=design members=r-1,r-2,r-3", "dispatch bosun-batch-r-1 fresh"}},
		{"one grouped otherwise is dropped", []worklog.Item{review, todo(2, "bosun-batch-r-1"), batchRec("bosun-batch-r-1", "TODO")}, nil,
			[]string{`transition bosun-batch-r-1 DROPPED "never started: its issues were grouped anew"`, fresh, "dispatch bosun-batch-r-2 fresh"}},
		{"a used id is not taken again", []worklog.Item{review}, map[string]worklog.Item{"bosun-batch-r-2": batchRec("bosun-batch-r-2", "DROPPED")},
			[]string{"batch bosun-batch-r-2-again-2 repo=o/r tier=design members=r-2,r-3", "dispatch bosun-batch-r-2-again-2 fresh"}},
		{"the developer's own batch is left alone", []worklog.Item{todo(1, "wave-1"), batchRec("wave-1", "TODO")}, nil, []string{fresh, "dispatch bosun-batch-r-2 fresh"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			for i := 1; i <= 3; i++ {
				f.Add(under(ready("o/r", i), "o/r", 90))
			}
			n := &notes{day: worklog.Day{Items: tt.items}, closed: tt.closed}
			if _, err := exec(t, n, f, nil, ghCfg(9, "o/r")); err != nil {
				t.Fatal(err)
			}
			if got := writes(n); !slices.Equal(got, tt.want) {
				t.Errorf("log\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

// TestDependentOfRunningWaits: the dependent of an issue an agent works alone waits, and says so.
func TestDependentOfRunningWaits(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/r", 1))
	f.Add(blockedBy(ready("o/r", 2), blocker("o/r", 1, tracker.Open)))
	f.Add(blockedBy(ready("o/r", 3), blocker("o/r", 2, tracker.Open)))
	it := todo(1, "")
	it.State = "IN_PROGRESS"
	n := &notes{day: worklog.Day{Items: []worklog.Item{it}}}
	out, err := exec(t, n, f, nil, ghCfg(9, "o/r"))
	if err != nil || len(n.log) != 0 {
		t.Fatalf("log %q, err %v", n.log, err)
	}
	for _, want := range []string{"o/r#2 waits on o/r#1", "o/r#3 waits on o/r#2"} {
		if !strings.Contains(out, want) {
			t.Errorf("out lacks %q:\n%s", want, out)
		}
	}
}

// TestBatchMaxCuts: the first batch_max of a chain go, and the rest are left without a word.
func TestBatchMaxCuts(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/r", 3))
	f.Add(blockedBy(ready("o/r", 2), blocker("o/r", 3, tracker.Open)))
	f.Add(blockedBy(ready("o/r", 1), blocker("o/r", 2, tracker.Open)))
	cfg := ghCfg(9, "o/r")
	two := 2
	cfg.Dispatch.BatchMax = &two
	n := &notes{}
	if _, err := exec(t, n, f, nil, cfg); err != nil {
		t.Fatal(err)
	}
	if got, want := writes(n), []string{"batch bosun-batch-r-3 repo=o/r tier=design members=r-3,r-2", "dispatch bosun-batch-r-3 fresh"}; !slices.Equal(got, want) {
		t.Errorf("log %q, want %q", got, want)
	}
}

// TestBatchFailures: a claim meanwhile is a skip, any other failure the project's.
func TestBatchFailures(t *testing.T) {
	t.Parallel()
	const id = "bosun-batch-r-1"
	for name, tt := range map[string]struct {
		item, disp error
		fails      bool
	}{
		"batch claimed":    {item: worklog.ErrClaimed},
		"dispatch claimed": {disp: worklog.ErrClaimed},
		"batch fails":      {item: errors.New("boom"), fails: true},
		"dispatch fails":   {disp: errors.New("boom"), fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(under(ready("o/r", 1), "o/r", 90))
			f.Add(under(ready("o/r", 2), "o/r", 90))
			n := &notes{failItem: map[string]error{id: tt.item}, failDisp: map[string]error{id: tt.disp}}
			out, err := exec(t, n, f, nil, ghCfg(9, "o/r"))
			if (err != nil) != tt.fails || strings.Contains(out, "claimed meanwhile") == tt.fails || slices.Contains(n.log, "dispatch "+id+" fresh") {
				t.Errorf("err %v, out %q, log %q", err, out, n.log)
			}
		})
	}
}

// TestBatchHeldByItsTier: a batch of mixed tiers is held by the harness of its own tier's
// channels, not of its members'.
func TestBatchHeldByItsTier(t *testing.T) {
	t.Parallel()
	for harness, held := range map[string]bool{"big": true, "small": false} {
		f := trackertest.New(t)
		f.Add(under(ready("o/r", 1, "tier:basic-implementation"), "o/r", 90))
		f.Add(under(ready("o/r", 2), "o/r", 90))
		n := &notes{}
		rs := worklog.Rituals{Models: []worklog.Model{oneChannel("small"), oneChannel("big")},
			TierMinimum: map[string]string{mixedTier: "big", "basic-implementation": "small", "default": "small"},
			States:      []worklog.Ritual{{Name: "login", Scope: "harness:" + harness, Due: true}}}
		var out strings.Builder
		if err := (Pass{Notes: n, GitHub: f, Out: &out, Rituals: rs}).Run(t.Context(), ghCfg(9, "o/r")); err != nil {
			t.Fatal(err)
		}
		if (len(n.log) == 0) != held || strings.Contains(out.String(), "o/r #1 #2: held back: ritual login") != held {
			t.Errorf("%s: log %q, out %q", harness, n.log, out.String())
		}
	}
}

func TestMixedTierIsATier(t *testing.T) {
	t.Parallel()
	if tiers, err := skills.Tiers(); err != nil || !slices.Contains(tiers, mixedTier) {
		t.Errorf("%s is not in %v (%v)", mixedTier, tiers, err)
	}
}

// TestBatchInReviewCountsOnce: a batch and its members are one review against max_in_review,
// whether the batch record itself is IN_REVIEW or still IN_PROGRESS while its members are IN_REVIEW.
func TestBatchInReviewCountsOnce(t *testing.T) {
	t.Parallel()
	m1, m2 := todo(1, "b"), todo(2, "b")
	m1.State, m2.State = "IN_REVIEW", "IN_REVIEW"
	other := worklog.Item{Repo: "o/s", ID: "s-1", State: "IN_REVIEW"}
	for _, batchState := range []string{"IN_REVIEW", "IN_PROGRESS"} {
		r := &run{cfg: ghCfg(9, "o/r", "o/s"), day: worklog.Day{Items: []worklog.Item{batchRec("b", batchState), m1, m2, other}}}
		if got := r.humanGated([]string{"o/r", "o/s"}); got != 2 {
			t.Errorf("batch %s: counted %d, want 2", batchState, got)
		}
	}
}

// TestSoloChainMovesOneByOne: three chained ready issues all labelled solo (matched without case)
// are picked alone one by one as each blocker closes; each wait is announced once.
func TestSoloChainMovesOneByOne(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), readystate.File)
	t0 := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
	f := trackertest.New(t)
	f.Add(ready("o/r", 1, "no-batch"))
	f.Add(blockedBy(ready("o/r", 2, "No-Batch"), blocker("o/r", 1, tracker.Open)))
	f.Add(blockedBy(ready("o/r", 3, "NO-BATCH"), blocker("o/r", 2, tracker.Open)))
	for _, id := range []int{1, 2, 3} {
		f.Touch(tracker.Ref{Repo: "o/r", N: id}, t0.Add(-time.Hour))
	}
	tick := func(now time.Time, items ...worklog.Item) (*notes, string) {
		n := &notes{day: worklog.Day{Items: items}}
		st := readystate.Open(path, now)
		var out bytes.Buffer
		if err := (Pass{Notes: n, GitHub: f, Out: &out, Ready: st}).Run(t.Context(), ghCfg(9, "o/r")); err != nil {
			t.Fatal(err)
		}
		if err := st.Save(); err != nil {
			t.Fatal(err)
		}
		return n, out.String()
	}

	// Tick 1: #1 is picked alone; #2 and #3 wait, each announced once.
	n, out := tick(t0)
	if got, want := writes(n), []string{"dispatch r-1 fresh"}; !slices.Equal(got, want) {
		t.Fatalf("tick 1: log %q, want %q", got, want)
	}
	for _, want := range []string{"o/r#2 waits on o/r#1", "o/r#3 waits on o/r#2"} {
		if !strings.Contains(out, want) {
			t.Errorf("tick 1: out lacks %q:\n%s", want, out)
		}
	}

	// Tick 2: #1 is running alone; nothing dispatched, waits are not repeated.
	running1 := todo(1, "")
	running1.State, running1.Dispatch = "IN_PROGRESS", &vocab.Marker{Ws: "/w/issue-1"}
	n, out = tick(t0.Add(10*time.Minute), running1)
	if len(n.log) != 0 || strings.Contains(out, "waits on") {
		t.Fatalf("tick 2: log %q, out %q", n.log, out)
	}

	// Tick 3: #1 closes (bumping #1's updated_at, not #2's or #3's); #2 is picked alone, #3 still waits (not repeated).
	if err := f.SetState(t.Context(), tracker.Ref{Repo: "o/r", N: 1}, tracker.Closed, tracker.Completed); err != nil {
		t.Fatal(err)
	}
	f.Touch(tracker.Ref{Repo: "o/r", N: 1}, t0.Add(15*time.Minute))
	n, out = tick(t0.Add(20 * time.Minute))
	if got, want := writes(n), []string{"dispatch r-2 fresh"}; !slices.Equal(got, want) {
		t.Fatalf("tick 3: log %q, want %q\nout:\n%s", got, want, out)
	}
	if strings.Contains(out, "waits on") {
		t.Errorf("tick 3: wait repeated:\n%s", out)
	}

	// Tick 4: #2 closes; #3 is picked alone.
	if err := f.SetState(t.Context(), tracker.Ref{Repo: "o/r", N: 2}, tracker.Closed, tracker.Completed); err != nil {
		t.Fatal(err)
	}
	f.Touch(tracker.Ref{Repo: "o/r", N: 2}, t0.Add(25*time.Minute))
	n, out = tick(t0.Add(30 * time.Minute))
	if got, want := writes(n), []string{"dispatch r-3 fresh"}; !slices.Equal(got, want) {
		t.Fatalf("tick 4: log %q, want %q\nout:\n%s", got, want, out)
	}
}

// TestSoloSiblingLeavesNoBatch: two siblings of one parent, one labelled solo, are each picked
// alone and no batch record is made.
func TestSoloSiblingLeavesNoBatch(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(under(ready("o/r", 1, "no-batch"), "o/r", 90))
	f.Add(under(ready("o/r", 2), "o/r", 90))
	n := &notes{}
	if _, err := exec(t, n, f, nil, ghCfg(9, "o/r")); err != nil {
		t.Fatal(err)
	}
	want := []string{"dispatch r-1 fresh", "dispatch r-2 fresh"}
	if got := writes(n); !slices.Equal(got, want) {
		t.Errorf("log %q, want %q", got, want)
	}
}

// TestSoloInMiddleOfGroup: four issues of one group with one solo in the middle — the non-solo
// issues group without it, and its dependents wait for it to close and name it.
func TestSoloInMiddleOfGroup(t *testing.T) {
	t.Parallel()
	t.Run("chain", func(t *testing.T) {
		t.Parallel()
		f := trackertest.New(t)
		f.Add(ready("o/r", 1))
		f.Add(blockedBy(ready("o/r", 2), blocker("o/r", 1, tracker.Open)))
		f.Add(blockedBy(ready("o/r", 3, "no-batch"), blocker("o/r", 2, tracker.Open)))
		f.Add(blockedBy(ready("o/r", 4), blocker("o/r", 3, tracker.Open)))
		n := &notes{}
		out, err := exec(t, n, f, nil, ghCfg(9, "o/r"))
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"batch bosun-batch-r-1 repo=o/r tier=design members=r-1,r-2", "dispatch bosun-batch-r-1 fresh"}
		if got := writes(n); !slices.Equal(got, want) {
			t.Errorf("log %q, want %q", got, want)
		}
		for _, line := range []string{"o/r#3 waits on o/r#2", "o/r#4 waits on o/r#3"} {
			if !strings.Contains(out, line) {
				t.Errorf("out lacks %q:\n%s", line, out)
			}
		}
	})
	t.Run("diamond names solo blocker", func(t *testing.T) {
		t.Parallel()
		f := trackertest.New(t)
		f.Add(ready("o/r", 1))
		f.Add(blockedBy(ready("o/r", 2), blocker("o/r", 1, tracker.Open)))
		f.Add(ready("o/r", 3, "no-batch"))
		f.Add(blockedBy(ready("o/r", 4), blocker("o/r", 2, tracker.Open), blocker("o/r", 3, tracker.Open)))
		n := &notes{}
		out, err := exec(t, n, f, nil, ghCfg(9, "o/r"))
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"batch bosun-batch-r-1 repo=o/r tier=design members=r-1,r-2", "dispatch bosun-batch-r-1 fresh", "dispatch r-3 fresh"}
		if got := writes(n); !slices.Equal(got, want) {
			t.Errorf("log %q, want %q", got, want)
		}
		if !strings.Contains(out, "o/r#4 waits on o/r#3") {
			t.Errorf("out should name solo blocker o/r#3:\n%s", out)
		}
	})
}

// TestProjectBatchFalse: a project with batch = false makes no batch for a group of three.
func TestProjectBatchFalse(t *testing.T) {
	t.Parallel()
	no := false
	t.Run("siblings", func(t *testing.T) {
		t.Parallel()
		f := trackertest.New(t)
		for i := 1; i <= 3; i++ {
			f.Add(under(ready("o/r", i), "o/r", 90))
		}
		cfg := ghCfg(9, "o/r")
		cfg.Projects["o/r"].Dispatch.Batch = &no
		n := &notes{}
		if _, err := exec(t, n, f, nil, cfg); err != nil {
			t.Fatal(err)
		}
		want := []string{"dispatch r-1 fresh", "dispatch r-2 fresh", "dispatch r-3 fresh"}
		if got := writes(n); !slices.Equal(got, want) {
			t.Errorf("log %q, want %q", got, want)
		}
	})
	t.Run("chain", func(t *testing.T) {
		t.Parallel()
		f := trackertest.New(t)
		f.Add(ready("o/r", 1))
		f.Add(blockedBy(ready("o/r", 2), blocker("o/r", 1, tracker.Open)))
		f.Add(blockedBy(ready("o/r", 3), blocker("o/r", 2, tracker.Open)))
		cfg := ghCfg(9, "o/r")
		cfg.Projects["o/r"].Dispatch.Batch = &no
		n := &notes{}
		out, err := exec(t, n, f, nil, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := writes(n), []string{"dispatch r-1 fresh"}; !slices.Equal(got, want) {
			t.Errorf("log %q, want %q", got, want)
		}
		for _, line := range []string{"o/r#2 waits on o/r#1", "o/r#3 waits on o/r#2"} {
			if !strings.Contains(out, line) {
				t.Errorf("out lacks %q:\n%s", line, out)
			}
		}
	})
}

// TestSoloLabelConfig: [dispatch] solo_label selects which label opts out, and "" turns it off.
func TestSoloLabelConfig(t *testing.T) {
	t.Parallel()
	custom, off := "single", ""
	tests := []struct {
		name   string
		label  *string
		labels []string
		want   []string
	}{
		{"custom label opts out", &custom, []string{"single"}, []string{"dispatch r-1 fresh", "dispatch r-2 fresh"}},
		{"custom label ignores default no-batch", &custom, []string{"no-batch"}, []string{"batch bosun-batch-r-1 repo=o/r tier=design members=r-1,r-2", "dispatch bosun-batch-r-1 fresh"}},
		{"empty label turns opt-out off", &off, []string{"no-batch"}, []string{"batch bosun-batch-r-1 repo=o/r tier=design members=r-1,r-2", "dispatch bosun-batch-r-1 fresh"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(under(ready("o/r", 1, tt.labels...), "o/r", 90))
			f.Add(under(ready("o/r", 2), "o/r", 90))
			cfg := ghCfg(9, "o/r")
			cfg.Dispatch.SoloLabel = tt.label
			n := &notes{}
			if _, err := exec(t, n, f, nil, cfg); err != nil {
				t.Fatal(err)
			}
			if got := writes(n); !slices.Equal(got, tt.want) {
				t.Errorf("log %q, want %q", got, tt.want)
			}
		})
	}
}

// TestLinearSoloLabel: a Linear issue's solo label opts it out of grouping the same way.
func TestLinearSoloLabel(t *testing.T) {
	t.Parallel()
	lin := trackertest.New(t)
	parent := tracker.Ref{Workspace: "acme", Team: "ENG", N: 1}
	r1 := tracker.Ref{Workspace: "acme", Team: "ENG", N: 10}
	r2 := tracker.Ref{Workspace: "acme", Team: "ENG", N: 11}
	lin.Add(tracker.Issue{Ref: r1, Title: "one", URL: r1.URL(), Parent: parent, Labels: []string{tracker.Label, "no-batch"}})
	lin.Add(tracker.Issue{Ref: r2, Title: "two", URL: r2.URL(), Parent: parent, Labels: []string{tracker.Label},
		BlockedBy: []tracker.Blocker{{Ref: r1, State: tracker.Open}}})
	cfg := config.Config{
		Dispatch: &config.Limits{Max: 9},
		Projects: map[string]config.Project{
			"o/r": {Linear: &config.LinearSource{Team: "acme/ENG"}, Dispatch: &config.Dispatch{Tier: tier, Max: 3}},
		},
	}
	n := &notes{}
	out, err := exec(t, n, nil, lin, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := writes(n), []string{"dispatch acme-eng-10 fresh"}; !slices.Equal(got, want) {
		t.Errorf("log %q, want %q", got, want)
	}
	if !strings.Contains(out, "acme/ENG-11 waits on acme/ENG-10") {
		t.Errorf("out lacks wait line:\n%s", out)
	}
}
