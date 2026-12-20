package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

func runDashboard(t *testing.T, d Deps, in string) DashboardOutput {
	t.Helper()
	var buf bytes.Buffer
	if err := RunVerb(context.Background(), All(d), "dashboard", []byte(in), &buf); err != nil {
		t.Fatal(err)
	}
	var out DashboardOutput
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func results(o DashboardOutput) []string {
	var r []string
	for _, f := range o.Files {
		r = append(r, f.Result)
	}
	return r
}

func TestDashboardWritesBothFilesThenChangesNothing(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), nil, true)
	vault := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir)

	first := runDashboard(t, d, "")
	if got := results(first); !slices.Equal(got, []string{DashboardWritten, DashboardWritten, DashboardWritten}) || !first.Committed {
		t.Fatalf("first run: %+v", first)
	}
	for name, want := range map[string][]byte{
		dashboard.BaseFile: dashboard.Base(), dashboard.PageFile: dashboard.Page(), dashboard.SnippetFile: dashboard.Snippet()} {
		if got, err := os.ReadFile(filepath.Join(vault, name)); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	second := runDashboard(t, d, "")
	if got := results(second); !slices.Equal(got, []string{DashboardUnchanged, DashboardUnchanged, DashboardUnchanged}) || second.Committed {
		t.Errorf("second run: %+v", second)
	}
}

func TestDashboardKeepsAnEditedFileUnlessForced(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), map[string]string{
		dashboard.PageFile: "# my layout\n"}, true)
	vault := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir)

	out := runDashboard(t, d, "")
	if got := results(out); !slices.Equal(got, []string{DashboardWritten, DashboardKept, DashboardWritten}) {
		t.Fatalf("without force: %+v", out)
	}
	if b, _ := os.ReadFile(filepath.Join(vault, dashboard.PageFile)); string(b) != "# my layout\n" {
		t.Errorf("the edited page was rewritten: %q", b)
	}
	out = runDashboard(t, d, `{"force":true}`)
	if got := results(out); !slices.Equal(got, []string{DashboardUnchanged, DashboardWritten, DashboardUnchanged}) {
		t.Fatalf("with force: %+v", out)
	}
	if b, _ := os.ReadFile(filepath.Join(vault, dashboard.PageFile)); !bytes.Equal(b, dashboard.Page()) {
		t.Errorf("the page was not replaced: %q", b)
	}
}

func TestDashboardLivesBesideTheNotesAndTheRecords(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), nil, false)
	out := runDashboard(t, d, "")
	want := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir, dashboard.BaseFile)
	if out.Files[0].Path != want {
		t.Errorf("path %q, want %q", out.Files[0].Path, want)
	}
	// The records' directory is `items/` under the same root, which is what the base's
	// `file.inFolder("items")` is relative to.
	st := record.Store{Engine: d.engine()}
	if got, want := filepath.Dir(filepath.Dir(st.Path("x"))), filepath.Dir(out.Files[0].Path); got != want {
		t.Errorf("records live under %q, the dashboard in %q", got, want)
	}
}

// The base, the page and the snippet land in one jj change, the snippet in a folder the
// vault did not have.
func TestDashboardWritesBaseAndPageAndSnippetInOneCommit(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), nil, true)
	runDashboard(t, d, "")
	files := d.jj(t, "-R", d.Config.Vault.Repo, "diff", "--summary", "-r", "@-")
	for _, want := range []string{"Work items.base", "Dashboard.md", ".obsidian/snippets/quartermaster-dashboard.css"} {
		if !strings.Contains(files, want) {
			t.Errorf("the commit lacks %s:\n%s", want, files)
		}
	}
	log := d.jj(t, "-R", d.Config.Vault.Repo, "log", "--no-graph", "-T", `description.first_line() ++ "\n"`)
	if n := strings.Count(log, "dashboard: write the dashboard"); n != 1 {
		t.Errorf("%d dashboard changes, want one:\n%s", n, log)
	}
}

// bosun's pulse is between the page's markers: a rerun does not count it as an edit.
func TestDashboardKeepsThePulseBlock(t *testing.T) {
	t.Parallel()
	page := strings.Replace(string(dashboard.Page()), dashboard.PulseStart+dashboard.PulseEnd,
		dashboard.PulseStart+"\n> [!tip] AFK ok\n"+dashboard.PulseEnd, 1)
	d := newDeps(t, time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), map[string]string{dashboard.PageFile: page}, true)
	out := runDashboard(t, d, "")
	if got := results(out); got[1] != DashboardUnchanged {
		t.Errorf("the page with a pulse is %v, want unchanged", got)
	}
	runDashboard(t, d, `{"force":true}`)
	vault := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir)
	if b, _ := os.ReadFile(filepath.Join(vault, dashboard.PageFile)); string(b) != page {
		t.Errorf("force dropped the pulse:\n%s", b)
	}
}
