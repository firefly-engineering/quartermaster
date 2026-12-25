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
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/refresh"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// TestPublishWithCommitsRefusal exercises Deps.publishWith end-to-end against the engine (commit
// tool name, Store/Date wiring) when a gate refuses the run (project is not a jj checkout).
func TestPublishWithCommitsRefusal(t *testing.T) {
	t.Parallel()
	ws := filepath.Join(t.TempDir(), "o", "r", "issue-7")
	reportBytes := []byte(`{"state":"IN_REVIEW","summary":"done","changes":[{"bookmark":"feat","title":"t","body":"b"}]}`)
	if err := os.MkdirAll(filepath.Join(ws, ".quartermaster"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, run.ReportFile), reportBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(reportBytes)
	hash := hex.EncodeToString(sum[:])

	d := vaultDeps(t, map[string]string{
		"r-7": recordSrc(t, "r-7",
			"state: IN_PROGRESS\nkind: issue\ntitle: t\nrepo: o/r\nref: o/r#7\nharness: box\n"+
				"ws: "+ws+"\nreport: "+hash+"\npublish: awaiting\n", "", ""),
	})
	project := t.TempDir() // not a jj checkout: gateProject refuses without touching git/jj/gh
	rc := refresh.Reconciler{
		Projects: config.Projects{Repos: map[string]config.Project{"o/r": {Path: project}}},
		Run:      run.Settings{Publish: func(string) config.Publish { return config.Publish{Deny: config.PublishDenyFloor} }},
		GH:       noRun(t),
		JJ:       noRun(t),
		Git: func(_ context.Context, args ...string) ([]byte, error) {
			if len(args) >= 4 && args[2] == "ls-remote" {
				return []byte("abc\trefs/heads/feat\n"), nil
			}
			return noRun(t)(context.Background(), args...)
		},
	}
	got, err := d.publishWith(t.Context(), fixtureDate, "r-7", false, rc)
	if err != nil {
		t.Fatalf("publishWith: %v", err)
	}
	if got.To != "WAITING" || got.Publish != run.PublishRefused || !strings.Contains(got.Summary, "project:") {
		t.Errorf("got %+v", got)
	}
	r := d.rec(t, "r-7")
	if v, err := recordView(r); err != nil || v.Phase != string(record.PhaseRefused) {
		t.Errorf("view %+v, %v", v, err)
	}
	if r.State != note.Waiting || r.Phase != record.PhaseRefused {
		t.Errorf("record %+v", r)
	}
	if log := d.jj(t, "log", "--no-graph", "-r", "@-", "-T", "description"); !strings.HasPrefix(log,
		"worklog(2026-10-16): publish: r-7 IN_PROGRESS to WAITING refused\n") {
		t.Errorf("commit %q", log)
	}
}

func TestHeadlineForced(t *testing.T) {
	t.Parallel()
	base := refresh.Applied{Item: "quartermaster-485", From: "WAITING", To: "IN_REVIEW", PR: "https://github.com/o/r/pull/1", Publish: "published"}
	if got, want := headline([]refresh.Applied{base}), "quartermaster-485 WAITING to IN_REVIEW pr set published"; got != want {
		t.Errorf("plain: got %q, want %q", got, want)
	}
	one := base
	one.Forced = []string{"deny"}
	if got, want := headline([]refresh.Applied{one}), "quartermaster-485 WAITING to IN_REVIEW pr set published forced past deny"; got != want {
		t.Errorf("one gate: got %q, want %q", got, want)
	}
	two := base
	two.Forced = []string{"deny", "size"}
	if got, want := headline([]refresh.Applied{two}), "quartermaster-485 WAITING to IN_REVIEW pr set published forced past deny, size"; got != want {
		t.Errorf("two gates: got %q, want %q", got, want)
	}
}

// TestPublishWaitsForRefresh: publishWith takes refresh.lock before reading the record, so a
// running refresh and `worklog publish` never publish the same run at once.
func TestPublishWaitsForRefresh(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, nil)
	unlock, err := d.engine().LockRefresh(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := d.publishWith(ctx, fixtureDate, "r-7", false, refresh.Reconciler{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("publishWith while refresh lock held: got %v, want context.DeadlineExceeded", err)
	}
}
