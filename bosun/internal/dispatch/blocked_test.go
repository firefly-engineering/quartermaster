package dispatch

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/readystate"
	"github.com/firefly-engineering/quartermaster/internal/ghcache"
	"github.com/firefly-engineering/quartermaster/internal/ghcache/ghcachetest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
)

func blockedBy(is tracker.Issue, bs ...tracker.Blocker) tracker.Issue {
	is.BlockedBy = bs
	return is
}

func blocker(repo string, n int, st tracker.State) tracker.Blocker {
	return tracker.Blocker{Ref: tracker.Ref{Repo: repo, N: n}, State: st}
}

// TestBlockedIssueIsNotPicked: an issue with an open blocker is not upserted into the Agent
// queue nor dispatched, and the pass says what it waits on; one whose blockers are all closed is
// picked as any other.
func TestBlockedIssueIsNotPicked(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 268}, State: tracker.Open})
	f.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 12}, State: tracker.Closed})
	f.Add(blockedBy(ready("o/r", 307), blocker("o/r", 268, tracker.Open)))
	f.Add(blockedBy(ready("o/r", 308), blocker("o/r", 12, tracker.Closed)))
	f.Add(ready("o/r", 309))
	n := &notes{}
	out, err := exec(t, n, f, nil, ghCfg(9, "o/r"))
	if err != nil {
		t.Fatal(err)
	}
	log := strings.Join(n.log, "\n")
	if strings.Contains(log, "r-307") {
		t.Errorf("a blocked issue was upserted or dispatched:\n%s", log)
	}
	for _, want := range []string{"dispatch r-308 fresh", "dispatch r-309 fresh"} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
	if want := "dispatch: o/r#307 waits on o/r#268\n"; !strings.Contains(out, want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
	if strings.Contains(out, "o/r#308 waits") {
		t.Errorf("an issue with only a closed blocker waits:\n%s", out)
	}
}

// TestBlockerReadAtPickTime: a kept issue's recorded blocker is re-read at pick time, so one
// that closed since the listing no longer blocks, with no change to the listing.
func TestBlockerReadAtPickTime(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), readystate.File)
	t0 := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	f := trackertest.New(t)
	f.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 268}, State: tracker.Open})
	f.Add(blockedBy(ready("o/r", 307), blocker("o/r", 268, tracker.Open)))
	f.Touch(tracker.Ref{Repo: "o/r", N: 307}, t0.Add(-time.Hour))
	pass := func(now time.Time) (*notes, string) {
		n := &notes{}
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
	n, out := pass(t0)
	if len(n.log) != 0 || !strings.Contains(out, "o/r#307 waits on o/r#268") {
		t.Fatalf("first pass: log %v, out %q, want #307 held", n.log, out)
	}
	// Closing the blocker does not touch #307: the next listing is the changes since, and returns nothing.
	if err := f.SetState(t.Context(), tracker.Ref{Repo: "o/r", N: 268}, tracker.Closed, tracker.Completed); err != nil {
		t.Fatal(err)
	}
	n, out = pass(t0.Add(10 * time.Minute))
	if got := strings.Join(n.log, "\n"); !strings.Contains(got, "dispatch r-307 fresh") {
		t.Errorf("second pass: #307 not picked after its blocker closed:\n%s\n%s", got, out)
	}
}

// TestWaitsOnIsSaidOnce: with a ready state, a held issue is announced the first pass it is seen
// blocked, not on every pass after it.
func TestWaitsOnIsSaidOnce(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), readystate.File)
	t0 := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	f := trackertest.New(t)
	f.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 268}, State: tracker.Open})
	f.Add(blockedBy(ready("o/r", 307), blocker("o/r", 268, tracker.Open)))
	f.Touch(tracker.Ref{Repo: "o/r", N: 307}, t0.Add(-time.Hour))
	var said []int
	for i := range 3 {
		st := readystate.Open(path, t0.Add(time.Duration(i)*10*time.Minute))
		var out bytes.Buffer
		if err := (Pass{Notes: &notes{}, GitHub: f, Out: &out, Ready: st}).Run(t.Context(), ghCfg(9, "o/r")); err != nil {
			t.Fatal(err)
		}
		if err := st.Save(); err != nil {
			t.Fatal(err)
		}
		said = append(said, strings.Count(out.String(), "waits on"))
	}
	if said[0] != 1 || said[1] != 0 || said[2] != 0 {
		t.Errorf("waits-on lines per pass %v, want [1 0 0]", said)
	}
}

// TestUnreadableBlockerHoldsIssue: a blocker the tracker cannot read leaves its issue held, and
// fails the project's pass, rather than dispatching work that may be blocked.
func TestUnreadableBlockerHoldsIssue(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t) // #268 is not added: its read fails with ErrNotFound
	f.Add(blockedBy(ready("o/r", 307), blocker("o/r", 268, tracker.Open)))
	n := &notes{}
	_, err := exec(t, n, f, nil, ghCfg(9, "o/r"))
	if err == nil || len(n.log) != 0 {
		t.Errorf("err %v, log %v, want an error and nothing dispatched", err, n.log)
	}
}

// TestKeptBlockedIssueIsPickedAfterItsBlockerCloses is the whole path over a fake gh: the tracker
// is the real GitHub one, the blocker is read through a ghcache that gets 304s from ghcachetest,
// and the listing never changes (closing a blocker does not bump the blocked issue). The issue is
// held while the blocker is open, at the cost of 304s, and picked on the first pass after it closes.
func TestKeptBlockedIssueIsPickedAfterItsBlockerCloses(t *testing.T) {
	t.Parallel()
	const (
		listOut = `[{"number":307,"title":"t","body":"","url":"https://github.com/o/r/issues/307","labels":[{"name":"ready-for-agent"}],` +
			`"assignees":[],"blockedBy":{"totalCount":1,"nodes":[{"number":268,"state":"OPEN","url":"https://github.com/o/r/issues/268"}]}}]`
		openBlocker   = `{"title":"b","body":"","state":"open","state_reason":null,"html_url":"https://github.com/o/r/issues/268","labels":[]}`
		closedBlocker = `{"title":"b","body":"","state":"closed","state_reason":"completed","html_url":"https://github.com/o/r/issues/268","labels":[]}`
		noCloser      = `{"data":{"repository":{"issue":{"timelineItems":{"nodes":[]}}}}}`
	)
	api := ghcachetest.New()
	api.Set("repos/o/r/issues/268", `"v1"`, openBlocker)
	cache := ghcache.Open("", time.Hour, nil)
	cached := cache.Wrap(api.Run)
	var lists []string
	run := func(ctx context.Context, args ...string) ([]byte, error) {
		switch {
		case args[0] == "issue" && args[1] == "list":
			lists = append(lists, strings.Join(args, " "))
			if slices.Contains(args, "--state") && slices.Contains(args, "all") {
				return []byte("[]"), nil // the changes: closing the blocker touched nothing
			}
			return []byte(listOut), nil
		case slices.Contains(args, "graphql"):
			return []byte(noCloser), nil
		}
		return cached(ctx, args...)
	}
	gh := tracker.NewGitHub(run)
	path := filepath.Join(t.TempDir(), readystate.File)
	t0 := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	pass := func(now time.Time) (*notes, string) {
		n := &notes{}
		st := readystate.Open(path, now)
		var out bytes.Buffer
		if err := (Pass{Notes: n, GitHub: gh, Out: &out, Ready: st}).Run(t.Context(), ghCfg(9, "o/r")); err != nil {
			t.Fatal(err)
		}
		if err := st.Save(); err != nil {
			t.Fatal(err)
		}
		return n, out.String()
	}

	for i := range 3 {
		n, out := pass(t0.Add(time.Duration(i) * 10 * time.Minute))
		if len(n.log) != 0 {
			t.Fatalf("pass %d dispatched while its blocker is open: %v", i, n.log)
		}
		if said := strings.Count(out, "o/r#307 waits on o/r#268"); (i == 0) != (said == 1) {
			t.Errorf("pass %d said it %d times", i, said)
		}
	}
	if full, notMod := api.Answers(); full != 1 || notMod != 2 {
		t.Errorf("blocker reads: %d full, %d 304, want 1 and 2", full, notMod)
	}

	api.Set("repos/o/r/issues/268", `"v2"`, closedBlocker)
	n, out := pass(t0.Add(30 * time.Minute))
	if got := strings.Join(n.log, "\n"); !strings.Contains(got, "dispatch r-307 fresh") {
		t.Errorf("not picked on the pass after its blocker closed:\n%s\n%s", got, out)
	}
	if len(lists) != 4 || strings.Contains(lists[3], "--label") {
		t.Errorf("listings %q, want one full list then the changes", lists)
	}
}
