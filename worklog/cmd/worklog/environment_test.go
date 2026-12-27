package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
)

// fakeTart keeps each machine as a file in $0's directory's vms; `run` powers off at once.
const fakeTart = `vms="${0%/*}/vms"; mkdir -p "$vms"
case "$1" in
list) sep='['; for m in "$vms"/*; do [ -e "$m" ] && printf '%s{"Name":"%s","State":"stopped"}' "$sep" "${m##*/}" && sep=,; done
  [ "$sep" = '[' ] && printf '['; echo ']';;
create) : > "$vms/$3";;
clone) cp "$vms/$2" "$vms/$3";;
delete) rm "$vms/$2";;
set|run) ;;
*) exit 1;;
esac
`

// fakeNix makes the installer's image where --out-link says.
const fakeNix = `while [ $# -gt 0 ]; do
[ "$1" = --out-link ] && mkdir -p "$2/iso" && : > "$2/iso/a.iso"
shift
done
`

// `worklog environment prepare` builds the base with the programs on PATH and prints what it did,
// once; the preflight asks for it before, and for nothing after.
func TestEnvironmentPrepare(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	bin := t.TempDir()
	for name, body := range map[string]string{"tart": fakeTart, "nix": fakeNix, "ssh": "exit 1\n"} {
		if err := exectest.WriteScript(filepath.Join(bin, name), body); err != nil {
			t.Fatal(err)
		}
	}
	h.environ = []string{"PATH=" + bin + ":/bin:/usr/bin"}
	h.lookPath = func(name string) (string, error) { return exec.LookPath(filepath.Join(bin, name)) }
	key, cfg := filepath.Join(h.cwd, "key"), filepath.Join(h.cwd, "worklog.toml")
	if err := os.WriteFile(key+".pub", []byte("ssh-ed25519 AAAA\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte(`[harness.claude]
kind = "claude"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
[environment.guest]
kind = "vm"
base = "path:/guests#agent"
ssh_key = "`+key+`"
ssh_user = "devbox"
memory_gb = 8
[environment.empty]
kind = "vm"
[environment.open]
kind = "host"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	try := func(want int, args ...string) (stdout, stderr string) {
		t.Helper()
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, h); code != want {
			t.Errorf("%q: code %d, stdout %q, stderr %q", args, code, out.String(), errb.String())
		}
		return out.String(), errb.String()
	}
	const missing = "environment guest: its base qm-vm-base-"
	if out, _ := try(1, "preflight", "--config", cfg); strings.Count(out, missing) != 1 || !strings.Contains(out, `environment empty: environment "empty" lacks base`) {
		t.Errorf("preflight before: %q", out)
	}
	if out, _ := try(0, "environment", "prepare", "--config", cfg, "guest"); !strings.HasPrefix(out, "building the installer of path:/guests#agent\n") || !strings.HasSuffix(out, ": made\n") {
		t.Errorf("prepare: %q", out)
	}
	if out, _ := try(0, "environment", "prepare", "--config", cfg, "guest"); !strings.HasSuffix(out, ": already there\n") || strings.Count(out, "\n") != 1 {
		t.Errorf("prepare again: %q", out)
	}
	if out, _ := try(1, "preflight", "--config", cfg); strings.Contains(out, missing) {
		t.Errorf("preflight after: %q", out)
	}
	for name, want := range map[string]string{"open": `is of kind "host"`, "empty": "lacks base, ssh_key, ssh_user, memory_gb", "nope": "no [environment.nope] table"} {
		if _, stderr := try(1, "environment", "prepare", "--config", cfg, name); !strings.Contains(stderr, want) {
			t.Errorf("%s: stderr %q, want %q", name, stderr, want)
		}
	}
	try(2, "environment")
	try(2, "environment", "prepare", "--config", cfg)
	try(2, "environment", "prepare", "--config", cfg, "guest", "o/r", "extra")
}
