package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// With no terminal, `dash` prints the view once and exits; a vault that is not there fails it.
func TestDashPrintsWithNoTerminal(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	items := filepath.Join(h.cwd, "repo", "worklog", "items")
	if err := os.MkdirAll(items, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(items, "a.md"), []byte("---\nstate: TODO\nkind: decision\ntitle: Pick one\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := run([]string{"dash", "--vault", "repo"}, &out, &errb, h)
	if code != 0 || errb.Len() != 0 || !strings.HasPrefix(out.String(), "Pulse: quick unblock\n") || !strings.Contains(out.String(), "Pick one  [discuss]\n") {
		t.Errorf("code %d, stderr %q, stdout:\n%s", code, errb.String(), out.String())
	}
	out.Reset()
	if code := run([]string{"dash", "--vault", "none"}, &out, &errb, h); code != 1 || out.Len() != 0 || !strings.HasPrefix(errb.String(), "worklog dash: ") {
		t.Errorf("no vault: code %d, stderr %q, stdout %q", code, errb.String(), out.String())
	}
	if code := run([]string{"dash", "extra"}, &out, &errb, h); code != 2 {
		t.Errorf("an argument: code %d", code)
	}
}
