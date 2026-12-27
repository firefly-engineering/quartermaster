package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
get) echo '{"MACAddress":"0a:00:00:00:00:01"}';;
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

// fakeGit has a trunk in every checkout, and a flake.lock in those that hold one; a push does nothing.
const fakeGit = `case "$*" in
*rev-parse*) echo 0123456789abcdef0123456789abcdef01234567;;
*show*) cat "$2/flake.lock";;
esac
`

// fakeNix makes the installer's image in $0's directory's store, and a link where --out-link says; it logs its calls.
const fakeNix = `store="${0%/*}/store"; echo "$*" >> "${0%/*}/nix.log"
[ "$1" = flake ] && echo '{"original":{"rev":"0123"}}'
while [ $# -gt 0 ]; do
[ "$1" = --out-link ] && mkdir -p "$store/iso" && : > "$store/iso/a.iso" && ln -s "$store" "$2"
shift
done
`

// guestHost is a host with the fake programs, in bin, and a config of the vm environment guest, two
// others and the tables in projects.
func guestHost(t *testing.T, projects string) (h host, bin, cfg string) {
	t.Helper()
	h, bin = testHost(t), t.TempDir()
	for name, body := range map[string]string{"tart": fakeTart, "nix": fakeNix, "git": fakeGit, "ssh": "exit 0\n"} {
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
[projects]
root = "`+h.cwd+`"
`+projects), 0o644); err != nil {
		t.Fatal(err)
	}
	return h, bin, cfg
}

// runHost runs the worklog on h, which must exit with want.
func runHost(t *testing.T, h host, want int, args ...string) (stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	if code := run(args, &out, &errb, h); code != want {
		t.Errorf("%q: code %d, stdout %q, stderr %q", args, code, out.String(), errb.String())
	}
	return out.String(), errb.String()
}

// Without a project, every one the config lists that names the environment is prepared, one's failure
// stopping no other's, and an owner's table is told of; with one, it alone is, if it names it.
func TestEnvironmentPrepareProjects(t *testing.T) {
	t.Parallel()
	h, bin, cfg := guestHost(t, `[projects."o/*"]
environment = "guest"
[projects."o/bare"]
[projects."o/good"]
[projects."p/last"]
environment = "guest"
[projects."p/open"]
environment = "open"
[projects."p/none"]
`)
	for _, repo := range []string{"o/bare", "o/good", "o/unlisted", "p/last"} {
		if err := os.MkdirAll(filepath.Join(h.cwd, repo), 0o755); err != nil {
			t.Fatal(err)
		}
		if repo == "o/bare" {
			continue
		}
		if err := os.WriteFile(filepath.Join(h.cwd, repo, "flake.lock"), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	templates := func(want ...string) {
		t.Helper()
		all, err := filepath.Glob(filepath.Join(bin, "vms", "qm-vm-template-*"))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range all {
			got = append(got, m[strings.LastIndex(m, "-")+1:])
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("templates of %q, want %q", got, want)
		}
	}
	for repo, in := range map[string]string{"p/open": `"open"`, "p/none": `""`} {
		if _, stderr := runHost(t, h, 1, "environment", "prepare", "--config", cfg, "guest", repo); !strings.Contains(stderr, "no run of "+repo+" would use it: its environment is "+in) {
			t.Errorf("%s: stderr %q", repo, stderr)
		}
	}
	if _, err := os.Stat(filepath.Join(bin, "vms")); err == nil {
		t.Error("a project refused had something made")
	}
	const owner = `projects."o/*" names it too: `
	stdout, stderr := runHost(t, h, 1, "environment", "prepare", "--config", cfg, "guest")
	if strings.Count(stdout, owner) != 1 || strings.Count(stderr, "\n") != 1 || !strings.Contains(stderr, "o/bare has no flake.lock at trunk") {
		t.Errorf("stdout %q, stderr %q", stdout, stderr)
	}
	templates("good", "last")
	if stdout, _ := runHost(t, h, 1, "environment", "prepare", "--config", cfg, "guest"); strings.Count(stdout, "qm-vm-base-") != 1 || strings.Count(stdout, "already there") != 3 {
		t.Errorf("the base is not told of once: stdout %q", stdout)
	}
	if stdout, _ := runHost(t, h, 0, "environment", "prepare", "--config", cfg, "guest", "o/unlisted"); strings.Contains(stdout, owner) {
		t.Errorf("stdout %q", stdout)
	}
	templates("good", "last", "unlisted")
}

// `worklog environment prepare` builds the base with the programs on PATH and prints what it did,
// once; the preflight asks for it before, and for nothing after.
func TestEnvironmentPrepare(t *testing.T) {
	t.Parallel()
	h, bin, cfg := guestHost(t, "")
	try := func(want int, args ...string) (stdout, stderr string) {
		t.Helper()
		return runHost(t, h, want, args...)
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
