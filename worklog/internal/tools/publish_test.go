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

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// TestPublishWithCommitsRefusal exercises Deps.Publish end-to-end against the engine (commit
// tool name, Store/Date wiring) when a gate refuses the run (project is not a jj checkout): on a
// report a refresh applied, and on one none has, which publish takes in as a refresh would. The run
// is sandboxed by its harness's key or by its project's environment.
func TestPublishWithCommitsRefusal(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ applied, named bool }{
		"applied": {applied: true}, "not applied yet": {}, "not applied yet, by the environment": {named: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testPublishRefusal(t, c.applied, c.named)
		})
	}
}

func testPublishRefusal(t *testing.T, applied, named bool) {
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
	if named {
		d.Config.Harness = map[string]config.Harness{"box": {Kind: "claude"}}
		inBox(&d, "o")
	}
	d.Host.GH = ghExec(noRun(t))
	d.Host.JJ = recordingJJ(t, d.Config.Vault.Repo, ghExec(noRun(t)))
	d.Host.Git = ghExec(func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) >= 4 && args[2] == "ls-remote" {
			return []byte("abc\trefs/heads/feat\n"), nil
		}
		return noRun(t)(context.Background(), args...)
	})
	d.onHost(t)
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

// A run settled past its review has its reviewer's tab closed and its pane dropped, by the refresh
// or the `worklog publish` that settled it. The project is no jj checkout, which refuses the run.
func TestSettlingClosesTheReadReviewer(t *testing.T) {
	t.Parallel()
	for name, settle := range map[string]func(Deps) error{
		"refresh": func(d Deps) error {
			_, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
			return err
		},
		"publish": func(d Deps) error {
			_, _, err := d.Publish(t.Context(), fixtureDate, "r-7", false)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ws := filepath.Join(t.TempDir(), "o", "r", "issue-7")
			report := []byte(`{"state":"IN_REVIEW","summary":"done","changes":[{"bookmark":"feat","title":"t","body":"b"}]}`)
			if err := os.MkdirAll(filepath.Join(ws, publish.ReportDir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), report, 0o644); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(report)
			d := vaultDeps(t, map[string]string{"r-7": recordSrc(t, "r-7",
				"state: IN_PROGRESS\nkind: issue\ntitle: t\nrepo: o/r\nharness: box\nws: "+ws+"\npane: w1/p5\nphase: review\nreview_round: 1\n"+
					"report: "+hex.EncodeToString(sum[:])+"\n", "", "")})
			d.Config.Projects = config.Projects{Repos: map[string]config.Project{"o/r": {Path: t.TempDir()}}}
			d.Config.Harness = map[string]config.Harness{"box": {Kind: "claude", Sandbox: config.SandboxPlaypen}}
			d.Host.GH = ghExec(func(context.Context, ...string) ([]byte, error) { return nil, errors.New("no gh") })
			d.Host.JJ = recordingJJ(t, d.Config.Vault.Repo, ghExec(noRun(t)))
			d.Host.Git = ghExec(func(_ context.Context, args ...string) ([]byte, error) {
				if len(args) >= 4 && args[2] == "ls-remote" {
					return []byte("abc\trefs/heads/feat\n"), nil
				}
				return noRun(t)(context.Background(), args...)
			})
			rx := rextest.New(t)
			rx.Edit(func(s *rextest.State) {
				s.Agent(rex.Agent{Kind: "claude", Name: "r-7", Workspace: "w1", Tab: "w1/t5", Pane: "w1/p5", Status: rex.Idle})
			})
			d.Host.Rex = rx.Client()
			d.onHost(t)
			if err := settle(d); err != nil {
				t.Fatal(err)
			}
			if r := d.rec(t, "r-7"); r.Phase != record.PhaseRefused || r.Pane != "" {
				t.Errorf("phase %q, pane %q (%s)", r.Phase, r.Pane, r.Summary)
			}
			if w := rx.Writes(); !strings.Contains(w, "close w1/t5\n") {
				t.Errorf("rex got %q", w)
			}
		})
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

// The question before a forced publish is the one its row asks, with the diff of what was refused, or
// why there is none.
func TestPublishAnywayShowsTheQuestion(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, map[string]string{"r-7": recordSrc(t, "r-7",
		"state: WAITING\nkind: issue\ntitle: t\nrepo: o/r\nref: o/r#7\nws: /none/o/r/x\nphase: refused\ngate: deny\n"+
			"refusal: {count: 1, paths: [{path: \"a\\e[2J\", added: 6, removed: 0}], base: \"12\", head: \"34\"}\n"+
			"summary: \"publish refused: deny: a matches the deny glob a*\"\n", "", "")})
	var out strings.Builder
	if _, _, ok, err := d.PublishAnyway(t.Context(), fixtureDate, "r-7", strings.NewReader("n\n"), &out); ok || err != nil {
		t.Fatalf("ok %v, %v", ok, err)
	}
	got := out.String()
	for _, want := range []string{"t\nThis run changed 1 file agents may not change without you: a\uFFFD[2J (+6 -0). Publish it as it is",
		"Publish anyway opens the PR as the worker left it.", "\nthe diff cannot be shown: ", "publish r-7 anyway"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "glob") || strings.Contains(got, "\x1b") {
		t.Errorf("got %q", got)
	}
}

// A run refused by its review is asked about with the recommendations that publishing ignores.
func TestPublishAnywayListsWhatItIgnores(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, map[string]string{"r-7": recordSrc(t, "r-7",
		"state: WAITING\nkind: issue\ntitle: t\nrepo: o/r\nws: /none/o/r/x\nphase: refused\ngate: review\nreview_round: 2\nrefusal: {count: 1}\n"+
			"recommendations:\n  - {round: 1, class: blocking, file: a.go, line: 1, text: old, answer: done}\n"+
			"  - {round: 2, class: blocking, file: b.go, line: 2, text: \"a\\e[2J lock\"}\n  - {round: 2, class: advice, file: c.go, line: 3, text: shorter}\n", "", "")})
	var out strings.Builder
	if _, _, ok, err := d.PublishAnyway(t.Context(), fixtureDate, "r-7", strings.NewReader("n\n"), &out); ok || err != nil {
		t.Fatalf("ok %v, %v", ok, err)
	}
	if got := out.String(); !strings.Contains(got, "as its instruction.\n- b.go:2: a\uFFFD[2J lock\npublish r-7 anyway") {
		t.Errorf("got\n%s", got)
	}
}

func TestChoosePublishFlags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		flags config.Flags
		want  string
	}{
		{"no flags", config.Flags{}, "window run w1 publish r-7 /src/r /bin/worklog publish --force --confirm --date " + fixtureDate + " r-7\n"},
		{"config and vault", config.Flags{Config: "/etc/worklog.toml", Vault: "/repo"},
			"window run w1 publish r-7 /src/r /bin/worklog publish --config /etc/worklog.toml --vault /repo --force --confirm --date " + fixtureDate + " r-7\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := vaultDeps(t, map[string]string{"r-7": recordSrc(t, "r-7",
				"state: WAITING\nkind: issue\ntitle: t\nrepo: o/r\nref: o/r#7\nws: /ws/x\nphase: refused\ngate: deny\n"+
					"summary: 'publish refused: deny: a'\n", "", "")})
			d.Config.Projects = config.Projects{Repos: map[string]config.Project{"o/r": {Path: "/src/r"}}}
			h := newFakeRex(t)
			h.workspaces(rex.Workspace{ID: "w1", Label: "r"})
			d.Host.Rex, d.Exe, d.Config.Flags = h.Client(), "/bin/worklog", tc.flags
			vault, err := d.vault()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.Choose(t.Context(), vault, fixtureDate, "r-7", record.ChoicePublish); err != nil {
				t.Fatal(err)
			}
			if got := h.Writes(); got != tc.want {
				t.Errorf("rex writes:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}
