package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
)

// TestPreflightWarningExitsZero: a harness whose program is a script is printed as a warning and
// fails nothing.
func TestPreflightWarningExitsZero(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	bin := t.TempDir()
	for _, name := range []string{"wrapper", "nix", "playpen", "mint"} {
		if err := exectest.WriteScript(filepath.Join(bin, name), "exit 0\n"); err != nil {
			t.Fatal(err)
		}
	}
	h.environ = []string{"PATH=" + bin}
	cfg := filepath.Join(h.cwd, "worklog.toml")
	if err := os.WriteFile(cfg, []byte(`[harness.claude]
kind = "claude"
[harness.boxed]
kind = "claude"
command = "wrapper"
sandbox = "playpen"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := run([]string{"preflight", "--config", cfg}, &out, &errb, h)
	if code != 0 || !strings.HasPrefix(out.String(), "warning: harness boxed: program ") || strings.Count(out.String(), "\n") != 1 {
		t.Errorf("code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
}

// Each playpen environment is checked for each harness it can run, sandbox key or not, and says so.
func TestPreflightEnvironment(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	h.environ = []string{"PATH=" + t.TempDir()}
	cfg := filepath.Join(h.cwd, "worklog.toml")
	if err := os.WriteFile(cfg, []byte(`[harness.claude]
kind = "claude"
[harness.pi]
kind = "omp"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
[environment.box]
kind = "playpen"
command = "other-playpen"
[environment.open]
kind = "host"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := run([]string{"preflight", "--config", cfg}, &out, &errb, h)
	if code != 1 || !strings.Contains(out.String(), "other-playpen") {
		t.Errorf("code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
	for line := range strings.Lines(out.String()) {
		if !strings.HasPrefix(line, "environment box: harness claude: ") {
			t.Errorf("line %q", line)
		}
	}
}
