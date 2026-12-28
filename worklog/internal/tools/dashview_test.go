package tools

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

func modelOf(t *testing.T, d Deps) viewmodel.Model {
	t.Helper()
	in, warnings, err := d.DashboardView()
	if err != nil || len(warnings) != 0 {
		t.Fatalf("warnings %q, err %v", warnings, err)
	}
	return viewmodel.Of(in)
}

// The view has the day's closed records, leaves out a project Projects.md switches off, and has what
// bosun last told the pulse.
func TestDashboardView(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	d := newDeps(t, now, map[string]string{
		"items/on.md":     "---\nstate: IN_REVIEW\nkind: issue\nrepo: acme/web\n---\n",
		"items/off.md":    "---\nstate: IN_REVIEW\nkind: issue\nrepo: acme/off\n---\n",
		"items/landed.md": "---\nstate: DONE\nkind: issue\nclosed: 2026-12-20\n---\n",
		"Projects.md":     "---\nacme/off: false\nacme/web: true\n---\n",
	}, true)
	d.StateDir = t.TempDir()

	m := modelOf(t, d)
	if rows := m.Section(viewmodel.SectionInReview).Rows; len(rows) != 1 || rows[0].ID != "on" {
		t.Errorf("in review: %+v", rows)
	}
	if rows := m.Section(viewmodel.SectionLanded).Rows; len(rows) != 1 || rows[0].ID != "landed" {
		t.Errorf("landed: %+v", rows)
	}
	if m.Pulse.InReview != 2 || !m.Pulse.At.IsZero() {
		t.Errorf("before any pulse: %+v", m.Pulse)
	}

	runPulse(t, d, `{"cap":3,"budgets":[{"account":"work","taken":"2026-12-20T08:55:00Z","windows":[{"name":"5h","used":0.4,"elapsed":0.5}]}]}`)
	p := modelOf(t, d).Pulse
	wantTaken := time.Date(2026, 12, 20, 8, 55, 0, 0, time.UTC)
	if p.Cap != 3 || len(p.Budgets) != 1 || p.Budgets[0].Windows[0].Used != 0.4 || !p.Budgets[0].Taken.Equal(wantTaken) || !p.At.Equal(now) {
		t.Errorf("after a pulse: %+v", p)
	}
}

// Budgets that cannot be kept for the terminal fail nothing: the page is written, and the result says so.
func TestPulseNotKept(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), nil, true)
	d.StateDir = filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(d.StateDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out := runPulse(t, d, `{"cap":3}`)
	if out.NotKept == "" || out.Verdict == "" || out.Result != PulseWritten {
		t.Errorf("%+v", out)
	}
	d.StateDir = t.TempDir()
	if out := runPulse(t, d, `{"cap":3}`); out.NotKept != "" {
		t.Errorf("kept, yet %+v", out)
	}
}

// A record that does not parse hides no other, a missing vault is an error, and nothing is written.
func TestDashboardViewFailures(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), map[string]string{
		"items/a.md":   "---\nstate: TODO\nkind: decision\n---\n",
		"items/bad.md": "no frontmatter\n",
		"Projects.md":  "---\n- a list\n---\n",
	}, true)
	in, warnings, err := d.DashboardView()
	if err != nil || len(in.Records) != 1 || len(warnings) != 2 ||
		!strings.Contains(warnings[1].Error(), "Projects.md") {
		t.Errorf("%d records, warnings %q, err %v", len(in.Records), warnings, err)
	}
	if bad := (*record.ReadError)(nil); !errors.As(warnings[0], &bad) || bad.ID != "bad" {
		t.Errorf("the first warning does not name the record: %v", warnings[0])
	}
	vault := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir)
	if s := d.DashboardSources(); !slices.Contains(s, filepath.Join(vault, "items")) || !slices.Contains(s, filepath.Join(vault, "Projects.md")) {
		t.Errorf("sources %q", s)
	}
	items := filepath.Join(vault, "items")
	if err := os.Remove(filepath.Join(items, "a.md")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.DashboardView(); err == nil {
		t.Error("a vault none of whose records can be read reads as an empty one")
	}
	if err := os.RemoveAll(items); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.DashboardView(); err == nil {
		t.Error("records that are gone read as none")
	}
}
