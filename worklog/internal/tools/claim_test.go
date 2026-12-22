package tools

import (
	"errors"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/claim"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/refresh"
)

func webIssue(t *testing.T, n int) *trackertest.Fake {
	t.Helper()
	trk := trackertest.New(t)
	trk.Add(tracker.Issue{Ref: tracker.Ref{Repo: "acme/web", N: n}, Title: "flaky login test"})
	return trk
}

// TestClaimCreatesTheRecord claims a ref with no record: it is created, titled from the tracker,
// and IN_PROGRESS with no pane and no workspace, in one commit.
func TestClaimCreatesTheRecord(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, nil)
	out, err := d.claimWith(t.Context(), ClaimInput{Ref: "acme/web#9"}, webIssue(t, 9))
	if err != nil {
		t.Fatal(err)
	}
	if !out.Created || out.Item != "web-9" || !out.Committed {
		t.Fatalf("out %+v", out)
	}
	r := d.rec(t, "web-9")
	if r.State != note.InProgress || r.Title != "flaky login test" || r.Repo != "acme/web" || r.Kind != record.KindIssue ||
		r.Summary != claimedByHand || r.Pane != "" || r.WS != "" || r.Created != fixtureDate {
		t.Errorf("record %+v", r)
	}
	if msg, files := d.lastCommit(t); !strings.HasPrefix(msg, "worklog(2026-10-16): claim: claim web-9\n") || len(files) != 1 || files[0] != "worklog/items/web-9.md" {
		t.Errorf("commit %q %v", msg, files)
	}
}

// TestClaimMovesATodoRecord claims a record by ref and by id, with a summary; one that is
// claimed or finished is refused with a dispatch's text, and nothing is written.
func TestClaimMovesATodoRecord(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, map[string]string{
		"web-20": issueRecord(t, "web-20", 20, "", "TODO"),
		"web-21": issueRecord(t, "web-21", 21, "", "TODO"),
		"web-23": issueRecord(t, "web-23", 23, "", "IN_PROGRESS"),
		"web-24": issueRecord(t, "web-24", 24, "", "DONE"),
		"web-25": issueRecord(t, "web-25", 25, "", "DROPPED"),
	})
	trk := trackertest.New(t) // a record needs no read of the tracker
	if out, err := d.claimWith(t.Context(), ClaimInput{Ref: "acme/web#20", Summary: "pairing"}, trk); err != nil || out.Created || out.Item != "web-20" {
		t.Fatalf("by ref: %+v, %v", out, err)
	}
	if r := d.rec(t, "web-20"); r.State != note.InProgress || r.Summary != "pairing" {
		t.Errorf("record %+v", r)
	}
	if _, err := d.claimWith(t.Context(), ClaimInput{Item: "web-21"}, trk); err != nil {
		t.Fatal(err)
	}
	if reads := trk.Reads(); len(reads) != 0 {
		t.Errorf("the tracker was read: %v", reads)
	}
	before := d.jj(t, "log", "--no-graph", "-r", "@-", "-T", "commit_id")
	for _, id := range []string{"web-20", "web-23", "web-24", "web-25"} {
		_, err := d.claimWith(t.Context(), ClaimInput{Item: id}, trk)
		if !errors.Is(err, record.ErrClaimed) || !strings.Contains(err.Error(), claim.Refused) {
			t.Errorf("%s: %v, want %q", id, err, claim.Refused)
		}
	}
	if after := d.jj(t, "log", "--no-graph", "-r", "@-", "-T", "commit_id"); after != before || d.rec(t, "web-23").Summary != "" {
		t.Errorf("a refused claim wrote")
	}
}

// TestClaimABatchMovesItsMembers claims a batch with its members, in one commit; a member
// that someone else claimed refuses it, and nothing is written.
func TestClaimABatchMovesItsMembers(t *testing.T) {
	t.Parallel()
	batch := func(id string) string {
		return recordSrc(t, id, "state: TODO\nkind: batch\ntitle: x\nrepo: acme/web\n", "", "")
	}
	member := func(id string, n int, state string) string {
		return strings.Replace(issueRecord(t, id, n, "", state), "repo: acme/web\n", "repo: acme/web\nbatch: wave-1\n", 1)
	}
	d := vaultDeps(t, map[string]string{
		"wave-1": batch("wave-1"), "web-20": member("web-20", 20, "TODO"), "web-21": member("web-21", 21, "TODO"),
	})
	out, err := d.claimWith(t.Context(), ClaimInput{Item: "wave-1"}, trackertest.New(t))
	if err != nil || out.Members != 2 {
		t.Fatalf("%+v, %v", out, err)
	}
	for _, id := range []string{"wave-1", "web-20", "web-21"} {
		if r := d.rec(t, id); r.State != note.InProgress || r.Pane != "" || r.WS != "" {
			t.Errorf("%s: %+v", id, r)
		}
	}

	d = vaultDeps(t, map[string]string{
		"wave-1": batch("wave-1"), "web-20": member("web-20", 20, "TODO"), "web-21": member("web-21", 21, "IN_PROGRESS"),
	})
	if _, err := d.claimWith(t.Context(), ClaimInput{Item: "wave-1"}, trackertest.New(t)); !errors.Is(err, record.ErrClaimed) {
		t.Fatalf("a member claimed by another: %v", err)
	}
	if d.rec(t, "wave-1").State != note.Todo || d.rec(t, "web-20").State != note.Todo {
		t.Error("a refused claim wrote")
	}
}

// TestClaimThenDispatchAndRefresh: a dispatch of a claimed record is refused as claimed, and a
// refresh leaves it IN_PROGRESS.
func TestClaimThenDispatchAndRefresh(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, nil)
	if _, err := d.claimWith(t.Context(), ClaimInput{Ref: "acme/web#14"}, webIssue(t, 14)); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"fresh", "session"} {
		_, err := d.taskDispatch(t.Context(), TaskDispatchInput{Ref: "acme/web#14", Mode: mode})
		if !errors.Is(err, record.ErrClaimed) || !strings.Contains(err.Error(), claim.Refused) {
			t.Errorf("%s dispatch: %v, want %q", mode, err, claim.Refused)
		}
	}
	rec := refresh.Reconciler{Tracker: tracker.NewGitHub(ghFake(t, map[string]string{"acme/web#14": openIssue})), Rex: rex.Client{Run: noRun(t)}}
	out, err := d.refreshWith(t.Context(), RefreshInput{}, rec)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Applied) != 0 || d.rec(t, "web-14").State != note.InProgress {
		t.Errorf("refresh applied %+v, state %v", out.Applied, d.rec(t, "web-14").State)
	}
}

func TestClaimRefuses(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, map[string]string{"ask": recordSrc(t, "ask", "state: TODO\nkind: decision\ntitle: x\nrepo: acme/web\n", "", "")})
	trk := trackertest.New(t)
	for _, c := range []struct {
		in   ClaimInput
		want string
	}{
		{ClaimInput{}, "ref or item"},
		{ClaimInput{Ref: "acme/web#1", Item: "x"}, "ref or item"},
		{ClaimInput{Ref: "#12"}, "owner/repo#N"},
		{ClaimInput{Item: "Not An Id"}, "not a record id"},
		{ClaimInput{Item: "nope"}, "no record nope"},
		{ClaimInput{Item: "ask"}, "not work to claim"},
		{ClaimInput{Ref: "acme/web#99"}, "no record, and its title cannot be read"},
		{ClaimInput{Ref: "acme/web#1", Date: "today"}, "not a date"},
	} {
		if _, err := d.claimWith(t.Context(), c.in, trk); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.in, err, c.want)
		}
	}
}
