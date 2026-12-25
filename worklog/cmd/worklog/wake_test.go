package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// TestWake: a verb run by hand that changes a record or publishes writes [bosun] wake; a read,
// and any verb with --no-wake, which is bosun calling, does not.
func TestWake(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	repo, bin, project := t.TempDir(), t.TempDir(), t.TempDir()
	wake := filepath.Join(t.TempDir(), "state", "wake")
	ws := filepath.Join(t.TempDir(), "o", "r", "issue-7")
	report := []byte(`{"state":"IN_REVIEW","summary":"done","changes":[{"bookmark":"feat","title":"t","body":"b"}]}`)
	sum := sha256.Sum256(report)
	rec := "---\nstate: IN_PROGRESS\nkind: issue\ntitle: t\nrepo: o/r\nref: o/r#7\nharness: box\nws: " + ws +
		"\nreport: " + hex.EncodeToString(sum[:]) + "\npublish: awaiting\n---\n"
	cfg := filepath.Join(h.home, ".config", "quartermaster", "worklog.toml")
	for path, content := range map[string]string{
		filepath.Join(ws, publish.ReportFile):             string(report),
		filepath.Join(repo, "worklog", "items", "r-7.md"): rec,
		cfg: "[vault]\nrepo = " + strconv.Quote(repo) + "\n[bosun]\nwake = " + strconv.Quote(wake) +
			"\n[projects.\"o/r\"]\npath = " + strconv.Quote(project) + "\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script(t, bin, "git", `printf 'abc\trefs/heads/feat\n'`+"\n")
	h.lookPath = func(name string) (string, error) {
		if name == "git" || name == "jj" || name == "gh" { // jj and gh only have to be there
			return filepath.Join(bin, name), nil
		}
		return "", errors.New("not found")
	}
	woke := func(args ...string) bool {
		t.Helper()
		_ = os.Remove(wake)
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, h); code != 0 {
			t.Fatalf("%q: code %d, stderr %q", args, code, errb.String())
		}
		_, err := os.Stat(wake)
		return err == nil
	}

	const item = `{"id":"a","title":"T","kind":"event"}`
	if !woke("note", "item", item) {
		t.Error("an upsert by hand did not wake")
	}
	if woke("note", "read") {
		t.Error("a read woke")
	}
	if woke("note", "--no-wake", "item", `{"id":"b","title":"T","kind":"event"}`) {
		t.Error("bosun's upsert woke")
	}
	// The project is no jj checkout, so the publisher refuses, which it writes on the record.
	saved, err := os.ReadFile(filepath.Join(repo, "worklog", "items", "r-7.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !woke("publish", "r-7") {
		t.Error("a publish by hand did not wake")
	}
	if err := os.WriteFile(filepath.Join(repo, "worklog", "items", "r-7.md"), saved, 0o644); err != nil {
		t.Fatal(err)
	}
	if woke("publish", "--no-wake", "r-7") {
		t.Error("bosun's publish woke")
	}
}
