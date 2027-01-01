package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/checkout"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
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
clone) [ "$2" = --overwrite ] && shift; cp "$vms/$2" "$vms/$3";;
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

// fakeNix makes the installer's image in $0's directory's store, and a link to that store, which stands
// for the whole system too, where --out-link says; it logs its calls.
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
environment = ["open", "guest"]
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

// The default environment's projects are prepared as those that name it, and it is told that the unlisted
// ones are not.
func TestEnvironmentPrepareDefault(t *testing.T) {
	t.Parallel()
	h, _, cfg := guestHost(t, "environment = \"guest\"\n[projects.\"p/listed\"]\n")
	for _, repo := range []string{"p/listed", "x/unlisted"} {
		if err := os.MkdirAll(filepath.Join(h.cwd, repo), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(h.cwd, repo, "flake.lock"), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const unlisted = "projects.environment names guest: "
	if stdout, _ := runHost(t, h, 0, "environment", "prepare", "--config", cfg, "guest"); strings.Count(stdout, unlisted) != 1 || !strings.Contains(stdout, "-listed") {
		t.Errorf("stdout %q", stdout)
	}
	if stdout, _ := runHost(t, h, 0, "environment", "prepare", "--config", cfg, "guest", "x/unlisted"); strings.Contains(stdout, unlisted) || !strings.Contains(stdout, "-unlisted") {
		t.Errorf("stdout %q", stdout)
	}
}

// A project that moved to another environment is still prepared in the one an open run of it was claimed
// in, as that run's later agents start there; a finished run, another project's or one claimed elsewhere
// does not count, and a record that does not read is told of.
func TestEnvironmentPrepareMovedProject(t *testing.T) {
	t.Parallel()
	const claimed = "state: IN_REVIEW\nenvironment: guest\nws: /ws/o/moved/issue-1\n"
	for name, tt := range map[string]struct {
		record string
		code   int
		stderr string
	}{
		"open":              {claimed, 0, ""},
		"finished":          {strings.Replace(claimed, "IN_REVIEW", "DONE", 1), 1, "no open run of it was claimed there"},
		"another project's": {strings.Replace(claimed, "o/moved", "o/other", 1), 1, "no open run of it was claimed there"},
		"claimed elsewhere": {strings.Replace(claimed, "guest", "open", 1), 1, "no open run of it was claimed there"},
		"unreadable":        {"state: [\n", 1, "r-1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vault := t.TempDir()
			h, bin, cfg := guestHost(t, "[projects.\"o/moved\"]\nenvironment = \"open\"\n[vault]\nrepo = "+strconv.Quote(vault)+"\n")
			for path, body := range map[string]string{
				filepath.Join(h.cwd, "o", "moved", "flake.lock"):      "{}",
				filepath.Join(vault, "worklog", record.Dir, "r-1.md"): "---\nkind: issue\ntitle: t\n" + tt.record + "---\n",
			} {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			_, stderr := runHost(t, h, tt.code, "environment", "prepare", "--config", cfg, "guest", "o/moved")
			if !strings.Contains(stderr, tt.stderr) || tt.code == 0 && stderr != "" {
				t.Errorf("stderr %q, want %q", stderr, tt.stderr)
			}
			made, err := filepath.Glob(filepath.Join(bin, "vms", "qm-vm-template-*"))
			if err != nil || (len(made) == 1) != (tt.code == 0) {
				t.Errorf("templates %q, err %v", made, err)
			}
		})
	}
}

// `worklog environment prepare` builds the base with the programs on PATH and prints what it did,
// once; the preflight asks for it before, and for nothing after.
func TestEnvironmentPrepare(t *testing.T) {
	t.Parallel()
	h, bin, cfg := guestHost(t, "[prepare]\nauto = false\n")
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
	if out, _ := try(0, "environment", "prepare", "--config", cfg, "guest"); !strings.Contains(out, "\nbuilding the installer of path:/guests#agent: took ") || !strings.Contains(out, ": made in ") {
		t.Errorf("prepare: %q", out)
	}
	if out, _ := try(0, "environment", "prepare", "--config", cfg, "guest"); !strings.HasSuffix(out, ": already there\n") || strings.Count(out, "\n") != 1 {
		t.Errorf("prepare again: %q", out)
	}
	if out, _ := try(0, "environment", "prepare", "--config", cfg, "--from-scratch", "guest"); !strings.Contains(out, "\ninstalling path:/guests#agent: took ") || !strings.Contains(out, ": made in ") {
		t.Errorf("prepare from scratch: %q", out)
	}
	if out, _ := try(1, "preflight", "--config", cfg); strings.Contains(out, missing) || !strings.Contains(out, "environment guest: harness claude: model_minter mint not found on PATH") {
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

// With --machine, the project's playpen on that machine is prepared: one that is no other machine, or that no
// run of the project would work in, is refused, and one that does not answer is said as that.
func TestEnvironmentPrepareMachine(t *testing.T) {
	t.Parallel()
	vault := t.TempDir()
	h, _, cfg := guestHost(t, `[projects."o/r"]
pool = ["shirka", "ash"]
isolation = ["playpen", "host"]
[projects."o/bare"]
pool = ["shirka"]
isolation = ["host"]
[projects."o/here"]
[projects."o/moved"]
[machine.shirka]
rex = "shirka"
workspace_root = "/work"
[machine.ash]
[vault]
repo = `+strconv.Quote(vault)+"\n")
	files := map[string]string{filepath.Join(vault, "worklog", record.Dir, "r-1.md"): "---\nkind: issue\ntitle: t\nstate: IN_REVIEW\nenvironment: +sandbox\nmachine: shirka\nws: /work/o/moved/issue-1\n---\n"}
	for _, repo := range []string{"r", "bare", "here", "moved"} {
		files[filepath.Join(h.cwd, "o", repo, "flake.lock")] = "{}"
	}
	for path, body := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct{ machine, repo, want string }{
		{"nope", "o/r", "no [machine.nope]"},
		{"ash", "o/r", `machine "ash" is this one`},
		{"shirka", "r", `"r" is no project`},
		{"shirka", "o/bare", "no run of o/bare would use it"},
		{"shirka", "o/here", "no run of o/here would use it"},
		{"shirka", "o/r", "machine shirka: "},     // no rex to ask it with
		{"shirka", "o/moved", "machine shirka: "}, // for its open run
	} {
		if _, stderr := runHost(t, h, 1, "environment", "prepare", "--config", cfg, "--machine", tt.machine, tt.repo); !strings.Contains(stderr, tt.want) || strings.Contains(stderr, "not prepared") {
			t.Errorf("%s on %s: stderr %q, want %q", tt.repo, tt.machine, stderr, tt.want)
		}
	}
	runHost(t, h, 2, "environment", "prepare", "--config", cfg, "--machine", "shirka")
	runHost(t, h, 2, "environment", "prepare", "--config", cfg, "--machine", "shirka", "guest", "o/r")
	runHost(t, h, 2, "environment", "prepare", "--config", cfg, "--machine", "shirka", "--from-scratch", "o/r")
	runHost(t, h, 2, "environment", "prepare", "--config", cfg, "--auto", "--from-scratch", "guest", "o/r")
}

// With fetch_trunk, a preparation fetches the default branch of each project before it reads its trunk, and a
// fetch that fails is a warning; without, it fetches nothing, and nor does one that a tick started.
func TestEnvironmentPrepareFetches(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct{ keys, git, args, lock, stderr string }{
		"one":      {"[dispatch]\nfetch_trunk = true\n", "", "o/r", "new", ""},
		"all":      {"[dispatch]\nfetch_trunk = true\n", "", "", "new", ""},
		"failing":  {"[dispatch]\nfetch_trunk = true\n", "echo no route >&2; exit 1", "o/r", "old", "warning: o/r: its trunk is as last fetched: "},
		"off":      {"", "", "o/r", "old", ""},
		"a tick's": {"[dispatch]\nfetch_trunk = true\n", "", "o/r", "old", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, bin, cfg := guestHost(t, "[projects.\"o/r\"]\nenvironment = \"guest\"\n"+tt.keys)
			dir := filepath.Join(h.cwd, "o", "r")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			lock := filepath.Join(dir, "flake.lock")
			if err := os.WriteFile(lock, []byte("old"), 0o644); err != nil {
				t.Fatal(err)
			}
			// The fetch of main is what changes the lock.
			git := `case "$*" in
*symbolic-ref*) echo refs/remotes/origin/main; exit;;
*" fetch "*" origin +refs/heads/main:refs/remotes/origin/main") ` + tt.git + `
  printf new > '` + lock + `'; exit;;
esac
` + fakeGit
			if err := exectest.WriteScript(filepath.Join(bin, "git"), git); err != nil {
				t.Fatal(err)
			}
			args := []string{"environment", "prepare", "--config", cfg, "guest"}
			if name == "a tick's" {
				args = slices.Insert(args, 2, "--auto")
				runHost(t, h, 0, args...) // the base, which goes first
			}
			if tt.args != "" {
				args = append(args, tt.args)
			}
			_, stderr := runHost(t, h, 0, args...)
			if (tt.stderr == "") != (stderr == "") || !strings.Contains(stderr, tt.stderr) {
				t.Errorf("stderr %q, want %q", stderr, tt.stderr)
			}
			all, err := filepath.Glob(filepath.Join(bin, "vms", "qm-vm-template-*"))
			if err != nil || len(all) != 1 || !strings.Contains(all[0], checkout.LockHash([]byte(tt.lock))[:10]) {
				t.Errorf("templates %q, want one of the %s lock", all, tt.lock)
			}
		})
	}
}

// `worklog environment tend` starts this executable on what is missing, in a process of its own, which wakes bosun
// once it ends; with [prepare] auto off it answers that alone.
func TestEnvironmentTend(t *testing.T) {
	t.Parallel()
	h, bin, cfg := guestHost(t, "[bosun]\nwake = \"~/wake\"\n[projects.\"o/r\"]\nenvironment = \"guest\"\n")
	h.wake = &waker{}
	h.exe = filepath.Join(bin, "worklog")
	started := filepath.Join(bin, "started")
	if err := exectest.WriteScript(h.exe, `echo "$*" > "$0.new"; mv "$0.new" "${0%/*}/started"`+"\n"); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(h.cwd, "o", "r", "flake.lock")
	if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	tend := func(want string) {
		t.Helper()
		if out, _ := runHost(t, h, 0, "environment", "tend", "--config", cfg, `{"demand":[{"environment":"guest","repo":"o/r"}]}`); !strings.Contains(out, want) {
			t.Errorf("stdout %s, want %s", out, want)
		}
	}
	tend(`"environment":"guest","state":"started"`)
	// wait is for the process that a tend started, which outlives it: left alone, it may write as the test's files are removed.
	wait := func(want string) {
		t.Helper()
		var got []byte
		for end := time.Now().Add(10 * time.Second); string(got) != want && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			got, _ = os.ReadFile(started)
		}
		if string(got) != want {
			t.Fatalf("started %q, want %q", got, want)
		}
	}
	base := "environment prepare --auto --config " + cfg + " guest"
	wait(base + "\n")
	tend(`"environment":"guest","state":"running"`)
	runHost(t, h, 0, strings.Fields(base)...)
	if _, err := os.Stat(filepath.Join(h.home, "wake")); err != nil {
		t.Errorf("bosun is not woken: %v", err)
	}
	if made, err := filepath.Glob(filepath.Join(bin, "vms", "qm-vm-*")); err != nil || len(made) != 1 {
		t.Errorf("made %q, err %v: want the base alone", made, err)
	}
	tend(`"environment":"guest","repo":"o/r","state":"started"`)
	wait(base + " o/r\n")
	runHost(t, h, 0, "environment", "prepare", "--auto", "--config", cfg, "guest", "o/r")
	tend(`"ready":[{"environment":"guest","repo":"o/r"}]`)

	h, _, cfg = guestHost(t, "[prepare]\nauto = false\n")
	tend("{\"off\":true}\n")
	runHost(t, h, 2, "environment", "tend", "--config", cfg, "{}", "{}")
	runHost(t, h, 1, "environment", "tend", "--config", cfg, "{")
}

// A tick starts this executable to remove a base that no container environment names any more, from the Docker of this machine, once it has been so for
// keep_unused. It wakes bosun, whose next tick tells of it. A machine where no container was ever prepared is not asked.
func TestEnvironmentTendPrunesContainers(t *testing.T) {
	t.Parallel()
	h, bin, cfg := guestHost(t, "[bosun]\nwake = \"~/wake\"\n[environment.ship]\nkind = \"container\"\nbase = \"path:/g#agent\"\n")
	old := "qm-container-base:0123456789"
	if err := exectest.WriteScript(filepath.Join(bin, "docker"), `echo "$*" >> "$0.log"
case "$*" in
"image ls --format"*) echo `+old+`;;
"image ls --quiet"*) echo sha256:abc;;
esac
`); err != nil {
		t.Fatal(err)
	}
	h.wake = &waker{}
	h.exe = filepath.Join(bin, "worklog")
	started := filepath.Join(bin, "started")
	if err := exectest.WriteScript(h.exe, `echo "$*" > "$0.new"; mv "$0.new" "${0%/*}/started"`+"\n"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	h.now = func() time.Time { return now }
	log := func() string {
		b, _ := os.ReadFile(filepath.Join(bin, "docker.log"))
		return string(b)
	}
	tend := func() string {
		t.Helper()
		out, _ := runHost(t, h, 0, "environment", "tend", "--config", cfg)
		return out
	}
	if tend(); log() != "" {
		t.Errorf("docker was asked %q", log())
	}
	if err := os.MkdirAll(filepath.Join(stateDir(h, "quartermaster", "worklog", "sandbox"), "locks", "container", "+here"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out := tend(); strings.Contains(out, "removed "+old) {
		t.Errorf("stdout %s", out)
	}
	now = now.Add(24 * time.Hour)
	if out := tend(); strings.Contains(out, "removed "+old) || strings.Contains(log(), "image rm") {
		t.Errorf("the tick itself removed it: stdout %s, docker %q", out, log())
	}
	want := "environment remove-unused --config " + cfg
	var got []byte
	for end := time.Now().Add(10 * time.Second); len(got) == 0 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		got, _ = os.ReadFile(started)
	}
	if string(got) != want+"\n" {
		t.Fatalf("started %q, want %q", got, want)
	}
	if out, _ := runHost(t, h, 0, strings.Fields(want)...); !strings.Contains(out, "removed "+old) || !strings.HasSuffix(log(), "image rm "+old+"\n") {
		t.Errorf("stdout %s, docker %q", out, log())
	}
	if _, err := os.Stat(filepath.Join(h.home, "wake")); err != nil {
		t.Errorf("bosun is not woken: %v", err)
	}
	if out := tend(); !strings.Contains(out, "removed "+old+", unused since ") {
		t.Errorf("stdout %s", out)
	}
	runHost(t, h, 2, "environment", "remove-unused", "--config", cfg, "ash", "elm")
}
