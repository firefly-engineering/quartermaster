package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// TestPublishWithCommitsRefusal exercises Deps.Publish end-to-end against the engine (commit
// tool name, Store/Date wiring) when a gate refuses the run (project is not a jj checkout): on a
// report a refresh applied, and on one none has, which publish takes in as a refresh would.
func TestPublishWithCommitsRefusal(t *testing.T) {
	t.Parallel()
	for name, applied := range map[string]bool{"applied": true, "not applied yet": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testPublishRefusal(t, applied)
		})
	}
}

func testPublishRefusal(t *testing.T, applied bool) {
	ws := filepath.Join(t.TempDir(), "o", "r", "issue-7")
	reportBytes := []byte(`{"state":"IN_REVIEW","summary":"done","changes":[{"bookmark":"feat","title":"t","body":"b"}]}`)
	if err := os.MkdirAll(filepath.Join(ws, ".quartermaster"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), reportBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(reportBytes)
	hash := hex.EncodeToString(sum[:])

	keys := "state: IN_PROGRESS\nkind: issue\ntitle: t\nrepo: o/r\nref: o/r#7\nharness: box\nws: " + ws + "\n"
	if applied {
		keys += "report: " + hash + "\npublish: awaiting\n"
	}
	d := vaultDeps(t, map[string]string{"r-7": recordSrc(t, "r-7", keys, "", "")})
	project := t.TempDir() // not a jj checkout: gateProject refuses without touching git/jj/gh
	d.Config.Projects = config.Projects{Repos: map[string]config.Project{"o/r": {Path: project}}}
	d.Config.Harness = map[string]config.Harness{"box": {Kind: "claude", Sandbox: config.SandboxPlaypen}}
	d.Host.GH = ghExec(noRun(t))
	d.Host.JJ = recordingJJ(t, d.Config.Vault.Repo, ghExec(noRun(t)))
	d.Host.Git = ghExec(func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) >= 4 && args[2] == "ls-remote" {
			return []byte("abc\trefs/heads/feat\n"), nil
		}
		return noRun(t)(context.Background(), args...)
	})
	got, _, err := d.Publish(t.Context(), fixtureDate, "r-7", false)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if got.To != "WAITING" || got.Publish != run.PublishRefused || !strings.Contains(got.Summary, "project:") {
		t.Errorf("got %+v", got)
	}
	r := d.rec(t, "r-7")
	if v, err := recordView(r); err != nil || v.Phase != record.PhaseRefused {
		t.Errorf("view %+v, %v", v, err)
	}
	if r.State != note.Waiting || r.Phase != record.PhaseRefused {
		t.Errorf("record %+v", r)
	}
	if log := d.head(t); !strings.HasPrefix(log,
		"worklog(2026-10-16): publish: r-7 IN_PROGRESS to WAITING refused\n") {
		t.Errorf("commit %q", log)
	}
}

// TestPublishWaitsOnRunLock: publishing a run takes the run lock, so a running refresh and
// `worklog publish` never publish the same run at once.
func TestPublishWaitsOnRunLock(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, map[string]string{
		"r-7": recordSrc(t, "r-7",
			"state: IN_PROGRESS\nkind: issue\ntitle: t\nrepo: o/r\nref: o/r#7\n"+
				"ws: "+t.TempDir()+"\nphase: awaiting\n", "", ""),
	})
	unlock, err := d.engine().LockRun(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := d.Publish(ctx, fixtureDate, "r-7", false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Publish while the run lock is held: got %v, want context.DeadlineExceeded", err)
	}
}

// TestRefreshWithNoRunTakesNoLock: a refresh over records with no run does not wait on the run
// lock, so two of them never wait on each other.
func TestRefreshWithNoRunTakesNoLock(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, map[string]string{
		"r-7": recordSrc(t, "r-7", "state: TODO\nkind: action\ntitle: t\n", "", ""),
	})
	unlock, err := d.engine().LockRun(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := d.refresh(ctx, RefreshInput{Date: fixtureDate}); err != nil {
		t.Fatalf("refresh with the run lock held: %v", err)
	}
}

// The question before a forced publish shows no control character of the refusal, which may quote a
// file name the worker chose, names every gate it passes, and says when nobody reviewed the changes.
func TestPublishAnywayAsks(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, map[string]string{"r-7": recordSrc(t, "r-7",
		"state: WAITING\nkind: issue\ntitle: \"t\\e[2J\"\nrepo: o/r\nref: o/r#7\nws: /ws/x\nphase: refused\ngate: deny\n"+
			"summary: \"publish refused: deny: a\\e[2J\\e[H\\r\\x9b2J\\u202eb matches the deny glob a*\"\n", "", "")})
	ask := func() string {
		t.Helper()
		var out strings.Builder
		if _, _, ok, err := d.PublishAnyway(t.Context(), fixtureDate, "r-7", strings.NewReader("n\n"), &out); ok || err != nil {
			t.Fatalf("ok %v, %v", ok, err)
		}
		return out.String()
	}
	const unread = "no review of these changes is on record\n"
	want := "t\uFFFD[2J\npublish refused: deny: a\uFFFD[2J\uFFFD[H\uFFFD\uFFFD2J\uFFFDb matches the deny glob a*\n" + unread +
		"publish r-7 anyway, past every gate --force passes (deny, size, review)? [y/N] "
	if got := ask(); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}

	set := func(a publish.Answer) {
		t.Helper()
		if _, err := d.records().Mutate(t.Context(), fixtureDate, "test", func(tx *record.Tx) (string, error) {
			r := d.rec(t, "r-7")
			r.ReviewRound = 1
			r.Recommendations = []publish.ReviewItem{{Round: 1, Answer: a,
				Recommendation: publish.Recommendation{Class: publish.Blocking, File: "a.go", Line: 1, Text: "x"}}}
			return "test", tx.Update(r)
		}); err != nil {
			t.Fatal(err)
		}
	}
	set("")
	if got := ask(); strings.Contains(got, unread) {
		t.Errorf("a reviewed run: %q", got)
	}
	set(publish.AnswerDone) // the changes that answer it were not reviewed
	if got := ask(); !strings.Contains(got, unread) {
		t.Errorf("an answered review: %q", got)
	}
}
