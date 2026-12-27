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

// fakeTart keeps each machine as a file in $0's directory's vms, and the one running in vms.on; `run`
// with an installer's disk powers off at once.
const fakeTart = `vms="${0%/*}/vms"; mkdir -p "$vms"
case "$1" in
list) on=$(cat "$vms.on" 2>/dev/null); sep='['
  for m in "$vms"/*; do
    [ -e "$m" ] || continue
    state=stopped; [ "${m##*/}" = "$on" ] && state=running
    printf '%s{"Name":"%s","State":"%s"}' "$sep" "${m##*/}" "$state"; sep=,
  done
  [ "$sep" = '[' ] && printf '['; echo ']';;
create) : > "$vms/$3";;
clone) cp "$vms/$2" "$vms/$3";;
delete) rm "$vms/$2";;
set) ;;
run) for last; do :; done
  case "$*" in *--disk*) exit 0;; esac
  echo "$last" > "$vms.on"; while [ -e "$vms.on" ]; do sleep 0.02; done; exit 1;;
ip) [ -e "$vms.on" ] && echo 192.0.2.1;;
stop) rm "$vms.on";;
*) exit 1;;
esac
`

// fakeNix makes the installer's image in $0's directory's store, and a link where --out-link says; it logs its calls.
const fakeNix = `store="${0%/*}/store"; echo "$*" >> "${0%/*}/nix.log"
while [ $# -gt 0 ]; do
[ "$1" = --out-link ] && mkdir -p "$store/iso" && : > "$store/iso/a.iso" && ln -s "$store" "$2"
shift
done
`

// `worklog environment prepare` builds the base with the programs on PATH and prints what it did,
// once; the preflight asks for it before, and for nothing after.
func TestEnvironmentPrepare(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	bin := t.TempDir()
	for name, body := range map[string]string{"tart": fakeTart, "nix": fakeNix, "ssh": "exit 0\n"} {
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
	// The developer's preflight asks the builder; the tool, which bosun's tick runs, does not.
	built := func() int {
		log, _ := os.ReadFile(filepath.Join(bin, "nix.log"))
		return strings.Count(string(log), "\n")
	}
	if n := built(); n != 1 {
		t.Errorf("worklog preflight ran nix %d times, not once", n)
	}
	if out, _ := try(0, "note", "--config", cfg, "preflight"); !strings.Contains(out, "its base qm-vm-base-") {
		t.Errorf("note preflight: %q", out)
	}
	if n := built(); n != 1 {
		t.Errorf("note preflight ran nix %d times", n-1)
	}
	if out, _ := try(0, "environment", "prepare", "--config", cfg, "guest"); !strings.HasPrefix(out, "building the installer of path:/guests#agent\n") || !strings.HasSuffix(out, ": made\n") {
		t.Errorf("prepare: %q", out)
	}
	if out, _ := try(0, "environment", "prepare", "--config", cfg, "guest"); !strings.HasSuffix(out, ": already there\n") || strings.Count(out, "\n") != 1 {
		t.Errorf("prepare again: %q", out)
	}
	if out, _ := try(1, "preflight", "--config", cfg); strings.Contains(out, missing) || strings.Count(out, "environment guest: runs in a vm are not built yet") != 1 {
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
