package sandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/identity"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/checkout"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// answer is a program that writes the first of answers whose key is part of its command line.
func answer(answers map[string]string) machinetest.Program {
	return func(_ context.Context, c machine.Command) (stdout, stderr []byte, code int) {
		line := strings.Join(c.Args, " ")
		for part, out := range answers {
			if strings.Contains(line, part) {
				return []byte(out), nil, 0
			}
		}
		return nil, []byte("unexpected " + line), 1
	}
}

// tree is every path under dir on this disk, with its mode, its time, and a file's content.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		b.WriteString(path + " " + fi.Mode().String() + " " + fi.ModTime().String())
		if fi.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			b.Write(data)
		}
		b.WriteString("\n")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// project is a git project on this disk, whose trunk has a devshell and leaves a file out of an archive.
func project(t *testing.T, git hosttools.Exec) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "project")
	run := func(args ...string) {
		t.Helper()
		if _, err := git(t.Context(), "", args...); err != nil {
			t.Fatalf("git %q: %v", args, err)
		}
	}
	run("init", "--quiet", dir)
	for name, data := range map[string]string{"flake.nix": "{}", "flake.lock": "lock", "left-out": "in", ".gitattributes": "left-out export-ignore\n"} {
		writeT(t, filepath.Join(dir, name), data)
	}
	run("-C", dir, "add", ".")
	run("-C", dir, "commit", "--quiet", "-m", "trunk")
	run("-C", dir, "update-ref", "refs/remotes/origin/HEAD", "HEAD")
	return dir
}

// minting is a minter whose token is told by its host, in life; it appends each host it is asked for to log.
func minting(t *testing.T, life time.Duration) (argv []string, log string) {
	t.Helper()
	dir := t.TempDir()
	at, log := filepath.Join(dir, "mint"), filepath.Join(dir, "log")
	if err := exectest.WriteScript(at, `asked=$(cat); host=${asked#*'"host":"'}; host=${host%%'"'*}
echo "$host" >>'`+log+`'
printf '{"token":"SECRET-%s","expires_at":"%s"}' "$host" '`+time.Now().Add(life).UTC().Format(time.RFC3339)+"'\n"); err != nil {
		t.Fatal(err)
	}
	return []string{at}, log
}

// Everything Prepare does for a run is done on its machine, for claude and for agy, a worker and a later
// stage: every path of the machine's is one of this disk's too, with files there that Prepare would edit,
// replace or remove, and none is touched. What it leaves here is its locks, and when its tokens expire. The
// project and the developer's identity are read here.
func TestPrepareOnMachine(t *testing.T) {
	t.Parallel()
	const store = "/nix/store/aaa-shell-env"
	mint, _ := minting(t, time.Hour)
	account := config.Account{ModelMinter: mint, GitHubMinter: mint}
	for _, kind := range []string{quota.KindClaude, quota.KindAntigravity} {
		for _, stage := range []string{"worker", "later stage"} {
			t.Run(kind+" "+stage, func(t *testing.T) {
				t.Parallel()
				root, home, here := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "here")
				dir, agents, ws, tools := filepath.Join(root, "state"), filepath.Join(root, "agents"), filepath.Join(root, "o", "r", "issue-1"), filepath.Join(root, "tools")
				m := machinetest.New(map[string]machinetest.Program{
					"/opt/nix": answer(map[string]string{
						"--out-link": store + "\n", "path-info": store + "\n",
						"print-dev-env": `{"variables":{"PATH":{"value":"` + tools + `"}}}`,
					}),
					"/opt/playpen": answer(map[string]string{"check --policy": ""}),
				})
				m.Path = "/opt/bin"
				host := awayOn(t, m, root).host
				host.JJ = func(_ context.Context, _ string, args ...string) ([]byte, error) {
					return []byte(map[string]string{"user.name": "Dev\n", "user.email": "dev@example.com\n"}[args[len(args)-1]]), nil
				}
				project := project(t, host.Git)

				r := environment.Run{Checkout: environment.Checkout{Repo: "o/r", Name: "issue-1", Path: ws}, Harness: "h"}
				work, profile, runDir := ws, "qm-o-r", RunDir(dir, "o/r", "issue-1")
				report := filepath.Join(ws, publish.ReportDir)
				if stage == "later stage" {
					r.Files = map[string][]byte{publish.ReportDir + "/new": []byte("new"), publish.ReportDir + "/gone": nil}
				}
				if kind == quota.KindAntigravity {
					profile += "-agy"
				}
				state := filepath.Join(agents, profile, "claude")
				if kind == quota.KindAntigravity {
					state = filepath.Join(agents, profile, "agy", ".gemini")
				}

				// What is on the machine, and, as "here", on this disk.
				for path, there := range map[string]string{
					filepath.Join(tools, "git"):                                   "",
					filepath.Join(ws, "README"):                                   "",
					filepath.Join(report, "gone"):                                 "stale",
					filepath.Join(agents, "qm-login-pro", "login"):                "SECRET",
					filepath.Join(state, ".claude.json"):                          `{"kept":1}`,
					filepath.Join(state, "skills", "stale", "SKILL.md"):           "stale",
					filepath.Join(state, "GEMINI.md"):                             "stale",
					filepath.Join(state, "antigravity-cli", "settings.json"):      `{"kept":1}`,
					filepath.Join(state, "antigravity-cli/cache/onboarding.json"): `{"kept":1}`,
				} {
					m.Mkdir(filepath.Dir(path))
					if err := m.WriteFile(t.Context(), path, []byte(there), 0o755); err != nil {
						t.Fatal(err)
					}
					writeT(t, path, "here")
				}
				m.Mkdir("/opt/bin")
				m.Mkdir(store)
				if err := m.WriteFile(t.Context(), "/opt/bin/agent", nil, 0o755); err != nil {
					t.Fatal(err)
				}
				// The developer's own files, on the main machine alone, through links.
				source := t.TempDir()
				writeT(t, filepath.Join(source, "rule"), "be terse")
				writeT(t, filepath.Join(source, "skill", "SKILL.md"), "a skill")
				for _, of := range []string{".claude", ".gemini"} {
					writeT(t, filepath.Join(home, of, "skills", ".trash", "x"), "")
					for at, to := range map[string]string{"CLAUDE.md": "rule", "GEMINI.md": "rule", "skills/terse": "skill"} {
						if err := os.Symlink(filepath.Join(source, to), filepath.Join(home, of, at)); err != nil {
							t.Fatal(err)
						}
					}
				}
				before := tree(t, root)

				env := boundary{on: "shirka",
					cfg: config.Config{
						Machine:  map[string]config.Machine{"shirka": {Rex: "shirka", WorkspaceRoot: root}},
						Harness:  map[string]config.Harness{"h": {Kind: kind, Command: "agent", Account: "pro", Sandbox: config.SandboxPlaypen}},
						Account:  map[string]config.Account{"pro": account},
						Projects: config.Projects{Repos: map[string]config.Project{"o/r": {Path: project}}},
					},
					p: Playpen{Exe: "/opt/playpen", Nix: "/opt/nix", Host: host, Machine: m, Dir: dir, Agents: agents, Local: here, Home: home, System: "aarch64-darwin"},
				}
				// This machine's paths for the harness, and for a later stage those the other one names.
				h := env.cfg.Harness["h"]
				h.SandboxCommand, h.SandboxToolchain = "/here/bin/agent", []string{"/here/lib"}
				env.cfg.Harness["h"] = h
				program := "/opt/bin/agent"
				if stage == "later stage" {
					program = "/opt/there/agent"
					named(env, program, "/opt/there/lib")
				}
				if err := env.PrepareFor(t.Context(), "o/r", func(string) {}); err != nil {
					t.Fatal(err)
				}
				prepared := len(m.Ran())
				launch, err := env.Prepare(t.Context(), r)
				if err != nil {
					t.Fatal(err)
				}
				launch.Started()

				if after := tree(t, root); after != before {
					t.Errorf("this disk was changed:\n%s\nwas\n%s", after, before)
				}
				var left []string
				if err := filepath.WalkDir(here, func(path string, d os.DirEntry, err error) error {
					if err == nil && !d.IsDir() || filepath.Dir(path) == here {
						left = append(left, strings.TrimPrefix(path, here+"/"))
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				locks := []string{"expiries", "expiries/shirka/o/r/issue-1.json", "expiries/shirka/o/r/issue-1.json.lock", "locks", "locks/prepare/shirka/o/r.lock", "locks/" + profile + ".state.lock"}
				if kind == quota.KindAntigravity {
					locks = slices.Insert(locks, 5, "locks/"+profile+".lock")
				}
				if !slices.Equal(left, locks) {
					t.Errorf("left here: %q, want %q", left, locks)
				}

				want := map[string]string{filepath.Join(state, "skills", "terse", "SKILL.md"): "a skill"}
				gone := []string{filepath.Join(state, "skills", "stale", "SKILL.md"), filepath.Join(state, "skills", ".trash", "x")}
				if stage == "later stage" {
					want[filepath.Join(report, "new")] = "new"
					gone = append(gone, filepath.Join(report, "gone"))
				}
				has := func(path string, keys ...string) map[string]any {
					t.Helper()
					b, _, _ := m.File(path)
					var got map[string]any
					if err := json.Unmarshal(b, &got); err != nil || got["kept"] != 1.0 {
						t.Errorf("%s: %s, %v", path, b, err)
					}
					for _, k := range keys {
						if got[k] != true {
							t.Errorf("%s: no %s in %s", path, k, b)
						}
					}
					return got
				}
				if kind == quota.KindAntigravity {
					want[filepath.Join(state, "GEMINI.md")] = "be terse"
					gone = append(gone, filepath.Join(agents, "qm-login-pro", "login"))
					has(filepath.Join(state, "antigravity-cli", "cache", "onboarding.json"), "consumerOnboardingComplete", "onboardingComplete")
					if dirs, _ := has(filepath.Join(state, "antigravity-cli", "settings.json"))["trustedWorkspaces"].([]any); len(dirs) != 1 || dirs[0] != work {
						t.Errorf("trusted %v, want %s", dirs, work)
					}
				} else {
					want[filepath.Join(state, "rules", "developer.md")] = "be terse"
					has(filepath.Join(state, ".claude.json"), "hasCompletedOnboarding")
				}
				for path, content := range want {
					if b, _, ok := m.File(path); !ok || string(b) != content {
						t.Errorf("%s: %q, %v; want %q", path, b, ok, content)
					}
				}
				for _, path := range gone {
					if _, _, ok := m.File(path); ok {
						t.Errorf("%s is still there", path)
					}
				}
				policy, _, ok := m.File(filepath.Join(runDir, "policy.yaml"))
				if !ok || !strings.Contains(string(policy), "path: "+program+"\n") {
					t.Errorf("policy %s", policy)
				}
				if strings.Contains(string(policy), "/here/") || strings.Contains(string(policy), "path: /opt/there/lib\n") != (stage == "later stage") {
					t.Errorf("the toolchain of the wrong machine is in the policy:\n%s", policy)
				}
				if kind == quota.KindClaude && !slices.Contains(launch.Argv, program) {
					t.Errorf("launch %q does not run %s", launch.Argv, program)
				}
				for _, name := range []string{"policy.yaml", "jj.toml", "gitconfig"} {
					if b, perm, ok := m.File(filepath.Join(runDir, name)); !ok || len(b) == 0 || perm != 0o444 {
						t.Errorf("%s: %v, %d bytes, %v", name, ok, len(b), perm)
					}
				}
				if len(launch.Argv) < 4 || launch.Argv[0] != "/opt/playpen" || launch.Argv[3] != filepath.Join(runDir, "policy.yaml") || launch.Dir != work {
					t.Errorf("launch %+v", launch)
				}

				// The policy names no minter of the account, and grants no token file.
				files := tokenFiles(t, m, filepath.Join(runDir, "tokens"))
				if want := map[string]int{quota.KindClaude: 2, quota.KindAntigravity: 6}[kind]; len(files) != want {
					t.Errorf("%d token files, want %d: %v", len(files), want, files)
				}
				if strings.Contains(string(policy), mint[0]) || strings.Contains(string(policy), "SECRET") {
					t.Errorf("a minter or a token is in the policy:\n%s", policy)
				}
				for file, host := range files {
					if !strings.Contains(string(policy), file) {
						t.Errorf("no minter prints %s:\n%s", file, policy)
					}
					b, perm, _ := m.File(file)
					if perm != 0o600 || !strings.HasSuffix(string(b), "\n") || !strings.Contains(string(b), `"token":"SECRET-`+host+`"`) {
						t.Errorf("%s, mode %v: %s", file, perm, b)
					}
				}
				for _, granted := range grants(t, policy) {
					if rel, err := filepath.Rel(granted, runDir+"/tokens/x"); err != nil || !strings.HasPrefix(rel, "..") {
						t.Errorf("the tokens are in %s, which the policy grants", granted)
					}
				}
				if b, err := os.ReadFile(filepath.Join(here, "expiries/shirka/o/r/issue-1.json")); err != nil || strings.Contains(string(b), "SECRET") {
					t.Errorf("the expiries kept: %s, %v", b, err)
				}
				for _, c := range m.Ran() {
					if line := c.Program + " " + strings.Join(c.Args, " ") + strings.Join(c.Env, " ") + string(c.Stdin); strings.Contains(line, "SECRET") {
						t.Errorf("a token is in %s", line)
					}
				}
				// The closure comes from the cache there.
				for _, c := range m.Ran()[prepared:] {
					if c.Program == "/opt/nix" && !slices.Equal(c.Args, []string{"build", "--quiet", "--out-link", filepath.Join(runDir, "gcroot"), store}) {
						t.Errorf("not from the cache: nix %q", c.Args)
					}
				}

				// Given up on, no token is left, nor when it would expire.
				if err := launch.Undo(t.Context()); err != nil {
					t.Fatal(err)
				}
				if left := tokenFiles(t, m, filepath.Join(runDir, "tokens")); len(left) != 0 {
					t.Errorf("left %v", left)
				}
				if _, err := os.Stat(filepath.Join(here, "expiries/shirka/o/r/issue-1.json")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the expiries: %v", err)
				}
			})
		}
	}
}

// tokenFiles are the files in dir on m, with the host each is for.
func tokenFiles(t *testing.T, m *machinetest.Fake, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, host := range append([]string{environment.ModelHost, environment.GitHubHost}, agyHosts()...) {
		for _, name := range []string{modelMinter, githubMinter, agyMinter} {
			file := filepath.Join(dir, credential{route: route{Host: host, Minter: name}}.file())
			if _, _, ok := m.File(file); ok {
				out[file] = host
			}
		}
	}
	if there := m.Files(dir); len(there) != len(out) {
		t.Errorf("the files in %s are %q", dir, there)
	}
	return out
}

func agyHosts() (out []string) {
	for _, r := range agyRoutes {
		out = append(out, r.Host)
	}
	return out
}

// grants are the paths that a policy opens to the agent: its roots, and its toolchain's.
func grants(t *testing.T, data []byte) (out []string) {
	t.Helper()
	var doc any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	var walk func(v any, in bool)
	walk = func(v any, in bool) {
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				if k != "minters" {
					walk(x, in || k == "roots" || k == "toolchain")
				}
			}
		case []any:
			for _, x := range v {
				walk(x, in)
			}
		case string:
			if in && filepath.IsAbs(v) {
				out = append(out, v)
			}
		}
	}
	walk(doc, false)
	if len(out) == 0 {
		t.Fatalf("no grant found in %s", data)
	}
	return out
}

// archived is the names in a gzipped tar.
func archived(t *testing.T, data []byte) map[string]bool {
	t.Helper()
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for r := tar.NewReader(z); ; {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name] = true
	}
}

// Launches of one profile at once each find the developer's skills copied whole.
func TestSeedAtOnce(t *testing.T) {
	t.Parallel()
	p := Playpen{Host: tools(), Home: t.TempDir(), Dir: t.TempDir()}
	writeT(t, filepath.Join(p.Home, ".claude", "skills", "s", "SKILL.md"), "a skill")
	dir := filepath.Join(t.TempDir(), "p", "claude")
	var all sync.WaitGroup
	for range 8 {
		all.Go(func() {
			if err := p.seed(t.Context(), dir, nil); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	if b, err := os.ReadFile(filepath.Join(dir, "skills", "s", "SKILL.md")); err != nil || string(b) != "a skill" {
		t.Errorf("%q, %v", b, err)
	}
}

// A run on another machine is refused when what is this one's would be taken for it.
func TestPrepareNeedsLocal(t *testing.T) {
	t.Parallel()
	for _, p := range []Playpen{{System: "aarch64-darwin"}, {Local: t.TempDir()}} {
		p.Exe, p.Dir, p.Agents, p.Machine = "/opt/playpen", "/state", "/agents", machinetest.New(nil)
		if _, err := p.Prepare(t.Context(), Run{Repo: "o/r"}); err == nil || !strings.Contains(err.Error(), "another machine needs") {
			t.Errorf("%+v: %v", p, err)
		}
	}
}

// The refusal comes before anything is written, on either machine.
func TestPrepareNeedsLocalFirst(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		run   environment.Run
		spoil func(*boundary)
		want  string
	}{
		"reviewer": {environment.Run{Review: true, Files: map[string][]byte{"diff": []byte("diff")}}, func(*boundary) {}, errReviewThere.Error()},
		"no state here": {environment.Run{Files: map[string][]byte{publish.ReportDir + "/new": []byte("new")}},
			func(b *boundary) { b.p.Local = "" }, errNoState.Error()},
		"no minter":    {environment.Run{}, func(b *boundary) { b.cfg.Account = nil }, "needs both model_minter and github_minter"},
		"no directory": {environment.Run{}, func(b *boundary) { b.cfg.Machine = nil }, "workspace_root is not set"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, m := t.TempDir(), machinetest.New(nil)
			env, at := playpenOn(t, m, root)
			c.spoil(&env)
			before := tree(t, root)
			r := c.run
			r.Harness, r.Checkout = "h", at
			if _, err := env.Prepare(t.Context(), r); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err %v", err)
			}
			if ran := m.Ran(); len(ran) != 0 {
				t.Errorf("ran %v there", ran)
			}
			if after := tree(t, root); after != before {
				t.Errorf("this disk was changed:\n%s", after)
			}
		})
	}
}

// playpenOn is the playpen of the runs on m, whose directories there are in root, a directory of this disk,
// and the checkout of one of its runs.
func playpenOn(t *testing.T, m machine.Machine, root string) (boundary, environment.Checkout) {
	t.Helper()
	bare := awayOn(t, m, filepath.Join(root, "work"))
	cfg := bare.cfg
	cfg.Harness = map[string]config.Harness{"h": {Kind: quota.KindClaude, Command: "agent", Sandbox: config.SandboxPlaypen}}
	cfg.Account = map[string]config.Account{"claude": {ModelMinter: []string{"mint-model"}, GitHubMinter: []string{"mint-github"}}}
	b := boundary{cfg: cfg, command: "playpen", on: "shirka",
		p: Playpen{Machine: m, Host: bare.host, Dir: filepath.Join(root, "state"), Agents: filepath.Join(root, "agents"), Local: filepath.Join(t.TempDir(), "here")}}
	return b, runAt(filepath.Join(root, "work", "o", "r", "issue-1"))
}

// named has the machine of env's runs name program, and toolchain, for harness h.
func named(env boundary, program string, toolchain ...string) {
	m := env.cfg.Machine["shirka"]
	m.Harness = map[string]config.MachineHarness{"h": {SandboxCommand: program, SandboxToolchain: toolchain}}
	env.cfg.Machine["shirka"] = m
}

// putThere puts a file on m, and its directory.
func putThere(t *testing.T, m *machinetest.Fake, path, data string) {
	t.Helper()
	m.Mkdir(filepath.Dir(path))
	if err := m.WriteFile(t.Context(), path, []byte(data), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A reviewer, whose PATH is the system's alone, has the programs of playpen's floor on a machine with one.
func TestPrepareReviewerHasFloor(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		floor bool
		want  string
	}{"with a floor": {true, hostPath + ":" + floorBin}, "with none": {false, hostPath}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := machinetest.New(map[string]machinetest.Program{"/opt/playpen": answer(map[string]string{"check --policy": ""})})
			if c.floor {
				m.Mkdir(floorBin)
			}
			env, at := playpenOn(t, m, "/box")
			p := env.p
			p.Exe, p.System = "/opt/playpen", "x86_64-linux"
			review := ReviewDir(p.Dir, at.Repo, at.Name)
			r := Run{Repo: at.Repo, Name: at.Name, Checkout: at.Path, Review: review, Program: "/opt/agent"}
			if _, err := p.Prepare(t.Context(), r); err != nil {
				t.Fatal(err)
			}
			b, _, _ := m.File(filepath.Join(filepath.Dir(review), "policy.yaml"))
			var doc struct {
				Profiles map[string]profile `yaml:"profiles"`
			}
			if err := yaml.Unmarshal(b, &doc); err != nil {
				t.Fatal(err)
			}
			if got := doc.Profiles[r.profile()].Env.Set["PATH"]; got != c.want {
				t.Errorf("the reviewer's PATH is %v, want %s", got, c.want)
			}
		})
	}
}

// The programs of a launch are those of the run's machine, whatever is on this one, and the minters those
// of this one, which are never looked for there.
func TestPreflightThere(t *testing.T) {
	t.Parallel()
	root, bin := t.TempDir(), t.TempDir()
	m := machinetest.New(nil)
	m.Path = "/opt/bin"
	env, _ := playpenOn(t, m, root)
	env.cfg.Harness["again"], env.cfg.Harness["bare"] = env.cfg.Harness["h"], config.Harness{Kind: "other"}
	env.p.Host.Env = []string{"PATH=" + bin}
	check := func(want, warns []string) {
		t.Helper()
		ready := env.Preflight(t.Context(), "bare", "h")
		if len(ready) != 2 || len(ready[0].Failures) != 0 || !slices.Equal(ready[1].Failures, want) || !slices.Equal(ready[1].Warnings, warns) {
			t.Errorf("%+v, want %q and %q", ready, want, warns)
		}
	}
	executable := func(name string) {
		t.Helper()
		if err := exectest.WriteScript(filepath.Join(bin, name), "exit 0\n"); err != nil {
			t.Fatal(err)
		}
	}
	// All of the launch's are here, and there the minters alone.
	m.Mkdir("/opt/bin")
	for _, name := range []string{"agent", "nix", "playpen"} {
		executable(name)
	}
	for _, name := range []string{"mint-model", "mint-github"} {
		if err := m.WriteFile(t.Context(), "/opt/bin/"+name, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	check([]string{
		"harness h: program agent not found on PATH there", "harness h: tool nix not found on PATH there", "harness h: playpen.command playpen not found on PATH there",
		"harness h: model_minter mint-model not found on PATH (1 entries)", "harness h: github_minter mint-github not found on PATH (1 entries)",
	}, nil)

	// The other way round.
	for _, name := range []string{"agent", "nix", "playpen"} {
		if err := errors.Join(m.WriteFile(t.Context(), "/opt/bin/"+name, []byte("\x7fELF"), 0o755), os.Remove(filepath.Join(bin, name))); err != nil {
			t.Fatal(err)
		}
	}
	executable("mint-model")
	executable("mint-github")
	ran := len(m.Ran())
	check(nil, nil)
	for _, c := range m.Ran() {
		if slices.ContainsFunc(append([]string{c.Program}, c.Args...), func(a string) bool { return strings.Contains(a, "mint-") }) {
			t.Errorf("a minter was looked for there: %+v", c)
		}
	}
	once := len(m.Ran()) - ran
	if ready := env.Preflight(t.Context(), "h", "again"); len(ready[0].Failures)+len(ready[1].Failures) != 0 || len(m.Ran())-ran != 2*once {
		t.Errorf("for two harnesses %+v, by %d commands, want %d", ready, len(m.Ran())-ran-once, once)
	}

	if err := m.WriteFile(t.Context(), "/opt/bin/agent", []byte("#!/bin/sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	check(nil, []string{"harness h: program /opt/bin/agent is a script: what it runs must lie under the harness's sandbox_toolchain for machine shirka, or the launch is refused"})
	named(env, "/opt/none")
	check([]string{"harness h: program /opt/none is not an executable file there"}, nil)
	own := env.cfg.Machine["shirka"]
	own.Harness, own.PlaypenCommand = nil, "/opt/none"
	env.cfg.Machine["shirka"], env.command = own, "/opt/none"
	check([]string{"harness h: machine.shirka.playpen_command /opt/none is not an executable file there"},
		[]string{"harness h: program /opt/bin/agent is a script: what it runs must lie under the harness's sandbox_toolchain for machine shirka, or the launch is refused"})
	own.PlaypenCommand = ""
	env.cfg.Machine["shirka"], env.command = own, "playpen"
	named(env, "/opt/bin/nix", "/opt/lib", "/opt/bin")
	check([]string{"harness h: sandbox_toolchain path /opt/lib does not exist on machine shirka"}, nil)
	named(env, "/opt/bin/nix", "/opt/bin")
	check(nil, nil)

	// This machine's paths are not looked for there: the program is, by its name.
	named(env, "")
	env.cfg.Harness["h"] = config.Harness{Kind: quota.KindClaude, SandboxCommand: "/here/nix", SandboxToolchain: []string{"/here/lib"}, Sandbox: config.SandboxPlaypen}
	check(nil, nil)

	// The state directories are there, not here, or are made; a file in the place of one is no directory.
	if err := os.MkdirAll(env.p.Agents, 0o755); err != nil {
		t.Fatal(err)
	}
	m.Mkdir(root)
	if err := m.WriteFile(t.Context(), env.p.Agents, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	check([]string{"harness h: the sandbox's state directory " + env.p.Agents + " is not a directory there"}, nil)
	env.p.Dir = ""
	check([]string{"harness h: " + errNoState.Error()}, nil)
}

// git acts out, on m, the gits that a run's commits are bundled by, whose clone has one branch at id.
func bundling(m *machinetest.Fake, id string, bundle []byte) machinetest.Program {
	return func(ctx context.Context, c machine.Command) (stdout, stderr []byte, code int) {
		if slices.Contains(c.Args, "ls-remote") {
			return []byte(id + "\trefs/heads/feat\n"), nil, 0
		}
		if i := slices.Index(c.Args, "--quiet"); slices.Contains(c.Args, "bundle") {
			m.Mkdir(filepath.Dir(c.Args[i+1]))
			if err := m.WriteFile(ctx, c.Args[i+1], bundle, 0o644); err != nil {
				return nil, []byte(err.Error()), 1
			}
		}
		return nil, nil, 0
	}
}

// The commits and the files of a run are its machine's, held to the rules of those here, and what is at
// their paths on this disk is neither read nor changed.
func TestCollectThere(t *testing.T) {
	t.Parallel()
	ctx, root := t.Context(), t.TempDir()
	programs := map[string]machinetest.Program{}
	m := machinetest.New(programs)
	env, c := playpenOn(t, m, root)
	git := func(args ...string) string {
		t.Helper()
		out, err := env.p.Host.Git(ctx, "", args...)
		if err != nil {
			t.Fatalf("git %q: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	clone, project := filepath.Join(t.TempDir(), "clone"), filepath.Join(t.TempDir(), "project")
	git("init", "-b", "feat", clone)
	git("-C", clone, "commit", "--allow-empty", "-m", "feat")
	git("init", "--bare", project)
	file := filepath.Join(t.TempDir(), "bundle")
	git("-C", clone, "bundle", "create", file, "--branches")
	bundle, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	feat := git("-C", clone, "rev-parse", "HEAD")
	programs["env"] = bundling(m, feat, bundle)

	run := env.Collect(c)
	report := filepath.Join(c.Path, publish.ReportFile)
	writeT(t, filepath.Join(c.Path, ".git", "HEAD"), "here")
	writeT(t, report, "here")
	before := tree(t, root)
	if store, err := run.Store(ctx); err != nil || store != environment.Gone {
		t.Errorf("with nothing there: store %v, %v", store, err)
	}
	for f, want := range map[environment.File]error{environment.Report: os.ErrNotExist, environment.Recommendations: environment.ErrNoReviewer} {
		if b, err := run.File(ctx, f, 10); !errors.Is(err, want) {
			t.Errorf("with nothing there: file %d %q, %v; want %v", f, b, err, want)
		}
	}

	m.Mkdir(filepath.Join(c.Path, ".git"))
	if store, err := run.Store(ctx); err != nil || store != environment.Own {
		t.Errorf("store %v, %v", store, err)
	}
	if names, err := run.Branches(ctx); err != nil || !slices.Equal(names, []string{"feat"}) {
		t.Errorf("branches %q, %v", names, err)
	}
	if err := run.Fetch(ctx, project, "+refs/heads/*:refs/heads/qm/*"); err != nil {
		t.Fatal(err)
	}
	if got := git("--git-dir", project, "rev-parse", "refs/heads/qm/feat"); got != feat {
		t.Errorf("fetched %s, want %s", got, feat)
	}
	for _, c := range m.Ran() {
		if c.Dir != "" || c.Program == "git" || c.Program == "env" && !slices.Contains(c.Args, "core.hooksPath=/dev/null") {
			t.Errorf("ran %+v", c)
		}
	}

	dir := filepath.Dir(report)
	link := func(at, target string) {
		t.Helper()
		src := filepath.Join(t.TempDir(), "links")
		if err := errors.Join(os.Mkdir(src, 0o755), os.Symlink(target, filepath.Join(src, filepath.Base(at))), machine.Remove(ctx, m, filepath.Dir(at)), m.CopyIn(ctx, src, filepath.Dir(at))); err != nil {
			t.Fatal(err)
		}
	}
	gets := func(what, content string, want error) {
		t.Helper()
		if b, err := run.File(ctx, environment.Report, 5); !errors.Is(err, want) || string(b) != content {
			t.Errorf("%s: %q, %v; want %q, %v", what, b, err, content, want)
		}
	}
	m.Mkdir(dir)
	for content, want := range map[string]error{"there": nil, "larger": environment.TooLarge} {
		if err := m.WriteFile(ctx, report, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if want != nil {
			content = ""
		}
		gets("a file", content, want)
	}
	m.Mkdir("/secret")
	if err := m.WriteFile(ctx, "/secret/"+filepath.Base(report), []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	link(report, "/secret/"+filepath.Base(report))
	gets("a link", "", environment.Symlink)
	link(dir, "/secret")
	gets("in a linked directory", "", environment.Symlink)
	if after := tree(t, root); after != before {
		t.Errorf("this disk was changed:\n%s\nwas\n%s", after, before)
	}
}

// Removing a run drops its folders from the agy profiles there and deletes its checkout and its directories
// there; another run's stay, and so does all that is at the same paths on this disk.
func TestRemoveThere(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	m := machinetest.New(nil)
	env, c := playpenOn(t, m, root)
	work, review := filepath.Join(root, "work"), ReviewDir(env.p.Dir, "o/r", "issue-1")
	gone := []string{filepath.Join(c.Path, "README"), filepath.Join(work, ".runs/o/r/issue-1/x"), filepath.Join(RunDir(env.p.Dir, "o/r", "issue-1"), "policy.yaml"), filepath.Join(review, "diff")}
	stay := []string{filepath.Join(work, "o/r/issue-10/README"), filepath.Join(work, ".runs/o/r/issue-10/x"), filepath.Join(RunDir(env.p.Dir, "o/r", "issue-10"), "policy.yaml")}
	for _, path := range append(slices.Clone(gone), stay...) {
		putThere(t, m, path, "there")
		writeT(t, path, "here")
	}
	settings := map[string]string{settingsFile(geminiDir(env.p.Agents, "qm-o-r-agy")): c.Path, settingsFile(geminiDir(env.p.Agents, "qm-o-r-review-agy")): review}
	trusting := func(folder string) string { return `{"trustedWorkspaces": ["` + folder + `", "/other"]}` }
	for file, folder := range settings {
		putThere(t, m, file, trusting(folder))
		writeT(t, file, trusting(folder))
	}
	before := tree(t, root)

	if left := env.Remove(c); len(left) != 0 {
		t.Errorf("left %q", left)
	}
	for _, path := range gone {
		if _, _, ok := m.File(path); ok {
			t.Errorf("%s is still there", path)
		}
	}
	for _, path := range stay {
		if _, _, ok := m.File(path); !ok {
			t.Errorf("%s is gone", path)
		}
	}
	for file, folder := range settings {
		if b, _, _ := m.File(file); strings.Contains(string(b), folder) || !strings.Contains(string(b), "/other") {
			t.Errorf("%s: %s", file, b)
		}
	}
	if left := env.Remove(c); len(left) != 0 { // again, with nothing there
		t.Errorf("again: left %q", left)
	}

	// Trust that cannot be edited is said, and holds back nothing else.
	for _, path := range gone {
		putThere(t, m, path, "there")
	}
	putThere(t, m, settingsFile(geminiDir(env.p.Agents, "qm-o-r-agy")), "not json")
	if left := env.Remove(c); len(left) != 1 || !strings.HasPrefix(left[0], "still trusted by its agy profile: machine shirka: ") {
		t.Errorf("left %q", left)
	}
	if _, _, ok := m.File(gone[0]); ok {
		t.Error("the checkout is still there")
	}
	if left := env.Remove(c); len(left) != 0 { // or no refresh would ever be done with the run
		t.Errorf("once it was said: left %q", left)
	}
	if after := tree(t, root); after != before {
		t.Errorf("this disk was changed:\n%s\nwas\n%s", after, before)
	}
}

// Nothing is deleted there but by a path in the directory configured for it, and through no link.
func TestRemoveThereChecksThePath(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set  func(b *boundary, c *environment.Checkout)
		link string
		want string
		kept []string // of the checkout and the run's directory, what is left
	}{
		"another path":        {set: func(_ *boundary, c *environment.Checkout) { c.Path = "/home/dev" }, want: "is not a checkout in", kept: []string{"work", "state"}},
		"a name that goes up": {set: func(_ *boundary, c *environment.Checkout) { c.Name = ".." }, want: "names no run", kept: []string{"work", "state"}},
		"no workspace_root":   {set: func(b *boundary, _ *environment.Checkout) { b.cfg.Machine = nil }, want: "workspace_root is not set", kept: []string{"work", "state"}},
		"a relative state":    {set: func(b *boundary, _ *environment.Checkout) { b.p.Dir = "state" }, want: "is not in state", kept: []string{"state"}},
		"no state":            {set: func(b *boundary, _ *environment.Checkout) { b.p.Dir = "" }, kept: []string{"state"}},
		"linked runs":         {link: "state/runs/o", want: "runs/o is a link", kept: []string{"state"}},
		"linked checkouts":    {link: "work/o", want: "work/o is a link", kept: []string{"work", "state"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m, root := machinetest.New(nil), "/box"
			env, run := playpenOn(t, m, root)
			at := map[string]string{"work": filepath.Join(run.Path, "file"), "state": filepath.Join(RunDir(env.p.Dir, "o/r", "issue-1"), "file")}
			for _, path := range at {
				putThere(t, m, path, "there")
			}
			if c.link != "" { // moved away, with a link in its place
				link := filepath.Join(root, c.link)
				src := filepath.Join(t.TempDir(), "links")
				if err := errors.Join(os.Mkdir(src, 0o755), os.Symlink("/moved", filepath.Join(src, filepath.Base(link))),
					machine.Rename(t.Context(), m, link, "/moved"), machine.Remove(t.Context(), m, filepath.Dir(link)), m.CopyIn(t.Context(), src, filepath.Dir(link))); err != nil {
					t.Fatal(err)
				}
				for what, path := range at {
					if rest, under := strings.CutPrefix(path, link); under {
						at[what] = "/moved" + rest
					}
				}
			}
			if c.set != nil {
				c.set(&env, &run)
			}
			if left := env.Remove(run); (len(left) != 0) != (c.want != "") || c.want != "" && !strings.Contains(left[0], c.want) {
				t.Errorf("left %q, want %q", left, c.want)
			}
			for what, path := range at {
				if _, _, there := m.File(path); there != slices.Contains(c.kept, what) {
					t.Errorf("%s is there: %v", path, there)
				}
			}
		})
	}
}

// A machine that stops answering holds up neither a preflight nor a removal for long, and is all that is
// said of it.
func TestPlaypenThereHangs(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := &stuck{machinetest.New(nil), func(machine.Command) bool { return true }}
		env, c := playpenOn(t, m, "/box")
		const want = "machine shirka: not reachable: it did not finish within 2m0s"
		if ready := env.Preflight(t.Context(), "h"); len(ready[0].Failures) != 1 || !strings.Contains(ready[0].Failures[0], want) {
			t.Errorf("Preflight %+v", ready)
		}
		if left := env.Remove(c); len(left) != 1 || !strings.Contains(left[0], want) {
			t.Errorf("Remove left %q", left)
		}
	})
}

// A devshell given as a flake reference that is not built there in time is said as that, with the command that builds it, and not as a
// machine that is not reachable; a caller that gives up first is told of that alone.
func TestSlowDevshellThere(t *testing.T) {
	t.Parallel()
	m := &stuck{machinetest.New(nil), func(c machine.Command) bool { return c.Program == "/opt/nix" }}
	env, c := playpenOn(t, m, "/box")
	env.p.Exe, env.p.Nix, env.p.System = "/opt/playpen", "/opt/nix", "aarch64-darwin"
	named(env, "/opt/agent")
	at := project(t, env.p.Host.Git)
	const want = "`nix develop 'github:o/shells#go' -c true`"
	env.cfg.Projects = config.Projects{Repos: map[string]config.Project{"o/r": {Path: at, SandboxDevshell: []string{"github:o/shells#go"}}}}
	synctest.Test(t, func(t *testing.T) {
		_, err := env.Prepare(t.Context(), environment.Run{Checkout: c, Harness: "h"})
		if err == nil || errors.Is(err, machine.ErrNotReachable) || !strings.Contains(err.Error(), "not built on machine shirka within 10m0s") || !strings.Contains(err.Error(), want) {
			t.Error(err)
		}
		given, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if _, err := env.Prepare(given, environment.Run{Checkout: c, Harness: "h"}); !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "not built") {
			t.Errorf("given up on: %v", err)
		}
	})
}

// shells is a nix on m that makes its closures in the store there, and each out-link; ran is each call but the
// ones that only link a path that is there. fail, when set, is asked first, then refuse, of the whole line, whether
// the path is not valid to nix.
type shells struct {
	m     *machinetest.Fake
	store string
	ran   []string
	fail  func(ctx context.Context, verb string) bool

	refuse func(line string) bool

	// needs is what path-info lists for a store path that is not store, "" a store that does not answer, and asked each
	// of those queries.
	needs map[string]string
	asked []string
}

func (s *shells) nix(ctx context.Context, c machine.Command) (stdout, stderr []byte, code int) {
	line := strings.Join(c.Args, " ")
	if s.fail != nil && s.fail(ctx, c.Args[0]) {
		return nil, []byte("nix broke"), 1
	}
	if s.refuse != nil && s.refuse(line) {
		return nil, []byte("path '" + s.store + "' is not valid"), 1
	}
	switch c.Args[0] {
	case "path-info":
		if list, ok := s.needs[c.Args[len(c.Args)-1]]; ok {
			s.asked = append(s.asked, c.Args[len(c.Args)-1])
			if list == "" {
				return nil, []byte("cannot connect to the daemon"), 1
			}
			return []byte(list), nil, 0
		}
		return []byte(s.store + "\n"), nil, 0
	case "print-dev-env":
		s.ran = append(s.ran, line)
		return []byte(`{"variables":{"PATH":{"value":"/shell"}}}`), nil, 0
	}
	out := s.store
	if !strings.HasSuffix(line, out) {
		s.ran = append(s.ran, line)
		s.m.Mkdir(out)
	}
	if err := s.m.WriteFile(ctx, c.Args[slices.Index(c.Args, "--out-link")+1], []byte(out), 0o644); err != nil {
		return nil, []byte(err.Error()), 1
	}
	return []byte(out + "\n"), nil, 0
}

// shellsOn is the playpen of the runs on a machine with that nix, for a project with a flake of its own.
func shellsOn(t *testing.T) (*shells, boundary, environment.Checkout) {
	t.Helper()
	s := &shells{store: "/nix/store/aaa-shell-env"}
	s.m = machinetest.New(map[string]machinetest.Program{"/bin/nix": s.nix, "/opt/playpen": answer(map[string]string{"check --policy": ""})})
	s.m.Path = "/bin"
	env, c := playpenOn(t, s.m, "/box")
	env.p.Agents = "" // as the machine says
	env.cfg.Projects = config.Projects{Repos: map[string]config.Project{"o/r": {Path: project(t, env.p.Host.Git)}}}
	for _, path := range []string{"/bin/nix", "/shell/git"} {
		putThere(t, s.m, path, "")
	}
	return s, env, c
}

// relock changes the flake.lock of the trunk of the project of env.
func relock(t *testing.T, env boundary, lock string) {
	t.Helper()
	at := env.cfg.Projects.Repos["o/r"].Path
	writeT(t, filepath.Join(at, "flake.lock"), lock)
	for _, args := range [][]string{{"commit", "--quiet", "-am", lock}, {"update-ref", "refs/remotes/origin/HEAD", "HEAD"}} {
		if _, err := env.p.Host.Git(t.Context(), "", append([]string{"-C", at}, args...)...); err != nil {
			t.Fatal(err)
		}
	}
}

func notReadyOn(err error) string {
	if e, ok := errors.AsType[*environment.NotReadyError](err); ok {
		return e.Machine
	}
	return ""
}

// A playpen on another machine is ready for a project once the devshell of trunk's flake.lock was prepared
// there, and no more once that lock changes, or nix has collected it. Asking makes nothing and runs no nix. What
// was prepared has a GC root that no run's removal takes, and the next preparation replaces.
func TestPrepareFor(t *testing.T) {
	t.Parallel()
	s, env, c := shellsOn(t)
	const roots = "/box/state/closures/o/r/roots"
	root := func() string {
		t.Helper()
		lock, err := os.ReadFile(filepath.Join(env.cfg.Projects.Repos["o/r"].Path, "flake.lock"))
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(roots, checkout.LockHash(lock), "gcroot")
	}
	ready := func(want bool, when string) {
		t.Helper()
		files, ran := s.m.Files("/box"), len(s.ran)
		err := env.ReadyFor(t.Context(), c, "h")
		if want != (err == nil) || !want && (notReadyOn(err) != "shirka" || !strings.Contains(err.Error(), "run `worklog environment prepare --machine shirka o/r`")) {
			t.Errorf("%s: %v, want ready %v", when, err, want)
		}
		if !slices.Equal(s.m.Files("/box"), files) || len(s.ran) != ran {
			t.Errorf("%s: asking changed something", when)
		}
	}
	prepare := func(want ...string) {
		t.Helper()
		var said []string
		if err := env.PrepareFor(t.Context(), "o/r", func(l string) { said = append(said, l) }); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(said, want) {
			t.Errorf("said %q, want %q", said, want)
		}
		if left := s.m.Files("/box/state/closures/o/r/sent"); len(left) != 0 {
			t.Errorf("what was sent is left: %q", left)
		}
		if b, _, _ := s.m.File(root()); string(b) != s.store {
			t.Errorf("the GC root is of %q, want %s", b, s.store)
		}
		if got := s.m.Files(roots); !slices.Equal(got, []string{root()}) {
			t.Errorf("GC roots %q, want the present lock's alone", got)
		}
	}
	made := []string{"sending the files of trunk", "building the devshell of o/r on machine shirka", "the devshell of o/r on machine shirka: made"}

	ready(false, "nothing prepared")
	var sent map[string]bool
	s.fail = func(context.Context, string) bool {
		for _, f := range s.m.Files("/box/state/closures/o/r/sent") {
			b, _, _ := s.m.File(f)
			sent = archived(t, b)
		}
		return false
	}
	prepare(made...)
	if !sent["source/left-out"] || !sent["source/flake.nix"] {
		t.Errorf("the trunk's archive has %v", sent)
	}
	rev, err := env.p.Host.Git(t.Context(), "", "-C", env.cfg.Projects.Repos["o/r"].Path, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	// The archive's path is its commit's, as nix does not soon read one it has read again.
	flake := "tarball+file:///box/state/closures/o/r/sent/trunk-" + strings.TrimSpace(string(rev)) + ".tar.gz#devShells.aarch64-darwin.default"
	if len(s.ran) != 2 || !strings.HasSuffix(s.ran[0], " "+flake+".inputDerivation") || !strings.HasSuffix(s.ran[1], " "+flake) {
		t.Errorf("nix ran %q, want it to build %s", s.ran, flake)
	}
	ready(true, "prepared")
	prepare("the devshell of o/r on machine shirka: already there")

	putThere(t, s.m, RunDir("/box/state", "o/r", "issue-1")+"/gcroot", s.store)
	if left := env.Remove(c); len(left) != 0 {
		t.Errorf("left %q", left)
	}
	if b, _, _ := s.m.File(root()); string(b) != s.store {
		t.Errorf("a run's removal took the GC root: %q", b)
	}
	ready(true, "a run removed")

	s.store = "/nix/store/bbb-shell-env"
	relock(t, env, "another lock")
	ready(false, "another lock")
	prepare(made...)
	ready(true, "prepared again")

	if err := machine.Remove(t.Context(), s.m, s.store); err != nil {
		t.Fatal(err)
	}
	ready(false, "collected")
	prepare(made...)
	ready(true, "prepared after that")
	putThere(t, s.m, env.p.ownShell("o/r", []byte("another lock")), "{")
	ready(false, "a cache that does not read")
}

// A store path that is there but that nix refuses to link is built again by a preparation, and a launch
// that meets it names the command. One that nix was too slow to link is the machine's, and is not.
func TestPrepareForRepairs(t *testing.T) {
	t.Parallel()
	s, env, c := shellsOn(t)
	env.p.Exe = "/opt/playpen"
	putThere(t, s.m, "/opt/agent", "")
	named(env, "/opt/agent")
	prepare := func(ctx context.Context, env boundary) (said string, err error) {
		err = env.PrepareFor(ctx, "o/r", func(l string) { said += l + "\n" })
		return said, err
	}
	if _, err := prepare(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	invalid := true
	s.refuse = func(line string) bool {
		if !strings.HasSuffix(line, s.store) {
			invalid = false // the build makes it valid
		}
		return invalid
	}
	if err := env.ReadyFor(t.Context(), c, "h"); err != nil {
		t.Errorf("ReadyFor: %v", err)
	}
	if _, err := env.Prepare(t.Context(), environment.Run{Checkout: c, Harness: "h"}); err == nil || notReadyOn(err) != "" || !strings.Contains(err.Error(), "is not valid") || !strings.Contains(err.Error(), "`worklog environment prepare --machine shirka o/r`") {
		t.Errorf("a launch: %v", err)
	}
	ran := len(s.ran)
	synctest.Test(t, func(t *testing.T) {
		hung := env
		hung.p.Machine = &stuck{s.m, func(c machine.Command) bool { return c.Program == "/bin/nix" }}
		if said, err := prepare(t.Context(), hung); !errors.Is(err, machine.ErrNotReachable) || said != "" {
			t.Errorf("a machine that hangs: %v, said %q", err, said)
		}
	})
	if len(s.ran) != ran {
		t.Errorf("nix ran %q", s.ran[ran:])
	}
	said, err := prepare(t.Context(), env)
	if err != nil || !strings.Contains(said, "is not valid: building it again") || !strings.HasSuffix(said, ": made\n") {
		t.Errorf("%v, said %q", err, said)
	}
	if said, err = prepare(t.Context(), env); err != nil || !strings.HasSuffix(said, ": already there\n") {
		t.Errorf("again: %v, said %q", err, said)
	}
}

// A preparation that trunk's lock moved under says so, and leaves every GC root: one may be of a preparation
// for the new lock. The next one removes the old.
func TestPrepareForWhileTrunkMoves(t *testing.T) {
	t.Parallel()
	s, env, c := shellsOn(t)
	var said []string
	prepare := func() {
		t.Helper()
		if err := env.PrepareFor(t.Context(), "o/r", func(l string) { said = append(said, l) }); err != nil {
			t.Fatal(err)
		}
	}
	prepare()
	relock(t, env, "lock 2")
	s.fail = func(_ context.Context, verb string) bool {
		if verb == "print-dev-env" {
			relock(t, env, "lock 3")
		}
		return false
	}
	said = nil
	prepare()
	const moved = "the flake.lock of o/r's trunk changed meanwhile: prepare it again, unless another preparation has"
	if len(said) == 0 || said[len(said)-1] != moved {
		t.Errorf("said %q", said)
	}
	if got := s.m.Files("/box/state/closures/o/r/roots"); len(got) != 2 {
		t.Errorf("GC roots %q, want both", got)
	}
	if err := env.ReadyFor(t.Context(), c, "h"); notReadyOn(err) != "shirka" {
		t.Errorf("ready: %v", err)
	}
	s.fail, said = nil, nil
	prepare()
	if slices.Contains(said, moved) || len(s.m.Files("/box/state/closures/o/r/roots")) != 1 {
		t.Errorf("said %q, GC roots %q", said, s.m.Files("/box/state/closures/o/r/roots"))
	}
}

// A launch that finds the devshell gone since it was asked for refuses as ReadyFor does, and builds nothing.
func TestPrepareWithNoDevshellThere(t *testing.T) {
	t.Parallel()
	s, env, c := shellsOn(t)
	env.p.Exe = "/opt/playpen"
	putThere(t, s.m, "/opt/agent", "")
	named(env, "/opt/agent")
	if _, err := env.Prepare(t.Context(), environment.Run{Checkout: c, Harness: "h"}); notReadyOn(err) != "shirka" {
		t.Errorf("err %v", err)
	}
	if len(s.ran) != 0 {
		t.Errorf("nix ran %q", s.ran)
	}
}

// A devshell given as a flake reference is the launch's to build, wherever the machine: nothing is asked of it,
// and there is nothing to prepare. Nor is anything for the runs on this machine.
func TestReadyWithoutPreparing(t *testing.T) {
	t.Parallel()
	s, env, c := shellsOn(t)
	here := env
	here.p.Machine, here.on = nil, ""
	if err := here.ReadyFor(t.Context(), c, "h"); err != nil {
		t.Errorf("here: %v", err)
	}
	if err := here.PrepareFor(t.Context(), "o/r", nil); err == nil {
		t.Error("here: prepared")
	}
	p := env.cfg.Projects.Repos["o/r"]
	p.SandboxDevshell = []string{"github:o/shells#go"}
	env.cfg.Projects.Repos["o/r"] = p
	if err := env.ReadyFor(t.Context(), c, "h"); err != nil {
		t.Errorf("a reference: %v", err)
	}
	if err := env.PrepareFor(t.Context(), "o/r", nil); err == nil || !strings.Contains(err.Error(), "nothing to prepare") {
		t.Errorf("a reference: %v", err)
	}
	if ran := s.m.Ran(); len(ran) != 0 {
		t.Errorf("ran %v there", ran)
	}
}

// A preparation that fails or is interrupted says why, leaves nothing it sent, and leaves the project not
// ready.
func TestPrepareForFails(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		fail func(cancel func()) func(context.Context, string) bool
		want func(error) bool
	}{
		"the build": {func(func()) func(context.Context, string) bool {
			return func(_ context.Context, verb string) bool { return verb == "build" }
		}, func(err error) bool { return strings.Contains(err.Error(), "nix broke") }},
		"after the build": {func(func()) func(context.Context, string) bool {
			return func(_ context.Context, verb string) bool { return verb == "print-dev-env" }
		}, func(err error) bool { return strings.Contains(err.Error(), "nix broke") }},
		"an interrupt": {func(cancel func()) func(context.Context, string) bool {
			return func(context.Context, string) bool { cancel(); return true }
		}, func(err error) bool {
			return errors.Is(err, context.Canceled) && !errors.Is(err, machine.ErrNotReachable)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, env, c := shellsOn(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s.fail = tt.fail(cancel)
			if err := env.PrepareFor(ctx, "o/r", func(string) {}); err == nil || !tt.want(err) {
				t.Errorf("err %v", err)
			}
			if left := s.m.Files("/box/state/closures/o/r/sent"); len(left) != 0 {
				t.Errorf("left %q", left)
			}
			if err := env.ReadyFor(t.Context(), c, "h"); notReadyOn(err) != "shirka" {
				t.Errorf("ready: %v", err)
			}
		})
	}
}

// A build has no limit of time, and a machine that stops answering is said as that, to who asks whether it is
// ready as to who prepares it, and never as one that is not prepared.
func TestPrepareForTakesItsTime(t *testing.T) {
	t.Parallel()
	s, env, c := shellsOn(t)
	synctest.Test(t, func(t *testing.T) {
		hung := env
		hung.p.Machine = &stuck{s.m, func(machine.Command) bool { return true }}
		const want = "machine shirka: not reachable: it did not finish within 2m0s"
		if err := hung.PrepareFor(t.Context(), "o/r", func(string) {}); !errors.Is(err, machine.ErrNotReachable) || !strings.Contains(err.Error(), want) {
			t.Errorf("PrepareFor: %v", err)
		}
		s.fail = func(ctx context.Context, verb string) bool {
			select {
			case <-time.After(5 * time.Hour):
				return false
			case <-ctx.Done():
				return true
			}
		}
		if err := env.PrepareFor(t.Context(), "o/r", func(string) {}); err != nil {
			t.Errorf("a slow build: %v", err)
		}
		if err := hung.ReadyFor(t.Context(), c, "h"); !errors.Is(err, machine.ErrNotReachable) || notReadyOn(err) != "" || !strings.Contains(err.Error(), want) {
			t.Errorf("ReadyFor: %v", err)
		}
		// The launch finds the devshell there: nix hanging is then the machine's, not a build's.
		env.p.Exe = "/opt/playpen"
		named(env, "/opt/agent")
		if _, err := env.Prepare(t.Context(), environment.Run{Checkout: c, Harness: "h"}); !errors.Is(err, machine.ErrNotReachable) || notReadyOn(err) != "" {
			t.Errorf("a launch: %v", err)
		}
	})
}

// A copy that cannot be staged leaves the profile's last one; a source that is gone removes it.
func TestRefreshKeepsLastCopy(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	p := Playpen{Host: tools(), Dir: t.TempDir()}
	src, dst := filepath.Join(home, "skills"), filepath.Join(t.TempDir(), "skills")
	kept := filepath.Join(dst, "s", "SKILL.md")
	writeT(t, filepath.Join(src, "s", "SKILL.md"), "a skill")
	// What a launch that was killed had staged is no part of the copy, and is gone after it.
	stale := filepath.Join(p.Dir, "stage-p")
	writeT(t, filepath.Join(stale, "copy", "s", "OLD.md"), "an old skill")
	if err := p.refresh(t.Context(), "p", src, dst); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{stale, filepath.Join(dst, "s", "OLD.md")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s of a killed launch: %v", path, err)
		}
	}
	if err := os.Symlink(filepath.Join(home, "gone"), filepath.Join(src, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := p.refresh(t.Context(), "p", src, dst); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a dangling link: %v", err)
	}
	if b, err := os.ReadFile(kept); err != nil || string(b) != "a skill" {
		t.Errorf("the last copy: %q, %v", b, err)
	}
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	if err := p.refresh(t.Context(), "p", src, dst); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the copy of a source that is gone: %v", err)
	}
}

// Untrust gives up on a launch that keeps the state lock, and leaves the trust.
func TestUntrustGivesUp(t *testing.T) {
	t.Parallel()
	agents, dir := t.TempDir(), t.TempDir()
	file := settingsFile(geminiDir(agents, "qm-o-r-agy"))
	writeT(t, file, `{"trustedWorkspaces": ["/ws/issue-1"]}`)
	synctest.Test(t, func(t *testing.T) {
		release, err := lockState(t.Context(), dir, "qm-o-r-agy")
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if err := (Playpen{Host: tools(), Agents: agents, Dir: dir}).Untrust(t.Context(), "o/r", "issue-1", "/ws/issue-1"); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "profile qm-o-r-agy") {
			t.Errorf("err %v", err)
		}
	})
	if b, err := os.ReadFile(file); err != nil || !strings.Contains(string(b), "/ws/issue-1") {
		t.Errorf("%s, %v", b, err)
	}
}

// Untrust follows no link an agent left in its state, the settings file's or a directory's: it fails,
// and what the link leads to keeps its content.
func TestUntrustLinkedState(t *testing.T) {
	t.Parallel()
	for _, link := range []string{"agy", "agy/.gemini", "agy/.gemini/antigravity-cli", "agy/.gemini/antigravity-cli/settings.json"} {
		t.Run(link, func(t *testing.T) {
			t.Parallel()
			agents, away := t.TempDir(), t.TempDir()
			profile := filepath.Join(agents, "qm-o-r-agy")
			file := settingsFile(geminiDir(agents, "qm-o-r-agy"))
			writeT(t, file, `{"trustedWorkspaces": ["/ws/issue-1"]}`)
			moved := filepath.Join(away, "moved")
			if err := os.Rename(filepath.Join(profile, link), moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(moved, filepath.Join(profile, link)); err != nil {
				t.Fatal(err)
			}
			before := tree(t, away)
			if err := (Playpen{Host: tools(), Agents: agents, Dir: t.TempDir()}).Untrust(t.Context(), "o/r", "issue-1", "/ws/issue-1"); err == nil || !strings.Contains(err.Error(), filepath.Join(profile, link)) {
				t.Errorf("err %v, want one that names the link", err)
			}
			if after := tree(t, away); after != before {
				t.Errorf("changed through the link:\n%s\nwas\n%s", after, before)
			}
		})
	}
}

// Trust that cannot be dropped is said by the call that deletes the checkout, though the machine stops
// answering right after: the next one no longer says it. One that stops before leaves it all to the next.
func TestRemoveThereHangsMidway(t *testing.T) {
	t.Parallel()
	const silent = "machine shirka: not reachable: it did not finish within 2m0s"
	for name, c := range map[string]struct {
		stops func(b boundary, c environment.Checkout, cmd machine.Command) bool
		want  []string
		gone  bool
	}{
		"after the checkout's removal": {func(b boundary, _ environment.Checkout, cmd machine.Command) bool {
			return cmd.Program == "rm" && slices.Contains(cmd.Args, RunDir(b.p.Dir, "o/r", "issue-1"))
		}, []string{"still trusted by its agy profile: ", silent}, true},
		"while the trust is dropped": {func(b boundary, _ environment.Checkout, cmd machine.Command) bool {
			return slices.Contains(cmd.Args, settingsFile(geminiDir(b.p.Agents, "qm-o-r-review-agy")))
		}, []string{silent}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				m := machinetest.New(nil)
				env, run := playpenOn(t, m, "/box")
				file := filepath.Join(run.Path, "README")
				putThere(t, m, file, "there")
				putThere(t, m, settingsFile(geminiDir(env.p.Agents, "qm-o-r-agy")), "not json")
				env.p.Machine = &stuck{m, func(cmd machine.Command) bool { return c.stops(env, run, cmd) }}
				left := env.Remove(run)
				if !slices.EqualFunc(left, c.want, strings.Contains) {
					t.Errorf("left %q, want %q", left, c.want)
				}
				if _, _, there := m.File(file); there == c.gone {
					t.Errorf("the checkout is there: %v", there)
				}
			})
		})
	}
}

// adapter is one kind of machine, and a directory on it, by its real path.
type adapter struct {
	name string
	m    machine.Machine
	dir  string
}

// adapters are the three kinds of machine, the last over a fake rex.
func adapters(t *testing.T) []adapter {
	t.Helper()
	real := func() string {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	fake := machinetest.New(nil)
	fake.Mkdir("/work")
	f := rextest.New(t)
	home := real()
	f.Edit(func(s *rextest.State) { s.Home, s.Path = home, exectest.Path() })
	return []adapter{
		{"local", local(), real()},
		{"fake", fake, "/work"},
		{"rex", machine.Remote(f.Client(), "studio", t.TempDir(), filepath.Join(t.TempDir(), "lock"), func(err error) { t.Errorf("left behind: %v", err) }), real()},
	}
}

// put puts a tree in dir on m, links by their target.
func put(t *testing.T, m machine.Machine, dir string, files, links map[string]string) {
	t.Helper()
	src := t.TempDir()
	for path, data := range files {
		writeT(t, filepath.Join(src, path), data)
	}
	for path, target := range links {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(src, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(src, path)); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.CopyIn(t.Context(), src, dir); err != nil {
		t.Fatal(err)
	}
}

// A checkout whose report directory an agent made a link, or a file, is refused on every machine, with
// nothing written or removed where it leads; a file in it that is a link is made anew.
func TestReportDirLinked(t *testing.T) {
	t.Parallel()
	for _, a := range adapters(t) {
		t.Run(a.name, func(t *testing.T) {
			t.Parallel()
			ctx, ws := t.Context(), filepath.Join(a.dir, "ws")
			put(t, a.m, ws, map[string]string{"away/file": "kept", "ok/.quartermaster/x": "", "plain/.quartermaster": ""},
				map[string]string{"dir/.quartermaster": "../away", "none/.quartermaster": "../new", "ok/.quartermaster/file": "../../away/file"})
			files := map[string][]byte{publish.ReportDir + "/file": []byte("new")}
			for _, name := range []string{"dir", "none", "plain"} {
				if err := writeInto(ctx, a.m, filepath.Join(ws, name), files); err == nil || !strings.Contains(err.Error(), "is not a directory") {
					t.Errorf("%s: %v", name, err)
				}
			}
			if err := writeInto(ctx, a.m, filepath.Join(ws, "ok"), files); err != nil {
				t.Error(err)
			}
			for path, want := range map[string]string{"away/file": "kept", "ok/.quartermaster/file": "new"} {
				if b, err := a.m.CopyOut(ctx, filepath.Join(ws, path), 10); err != nil || string(b) != want {
					t.Errorf("%s: %q, %v; want %q", path, b, err, want)
				}
			}
			if there, err := machine.Exists(ctx, a.m, filepath.Join(ws, "new")); err != nil || there {
				t.Errorf("made through a link: %v, %v", there, err)
			}
		})
	}
}

// A shared store with a link where the policy takes write back is refused on every machine; what is
// missing there is made, and jj's own link becomes a copy of what it names.
func TestSharedStoreLinked(t *testing.T) {
	t.Parallel()
	for _, a := range adapters(t) {
		t.Run(a.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			m := withJJ{a.m}
			store := map[string]string{".jj/repo/store/git_target": "../../../.git", ".git/HEAD": "", ".git/modules/lib/a/HEAD": "", ".git/worktrees/w/HEAD": "", "own.toml": "own"}
			good, bad := filepath.Join(a.dir, "good"), filepath.Join(a.dir, "bad")
			put(t, a.m, good, store, map[string]string{".jj/repo/config.toml": filepath.Join(good, "own.toml")})
			put(t, a.m, bad, store, map[string]string{".git/modules/lib/a/hooks": "../../../../elsewhere"})
			run := func(project string) Run { return Run{Repo: "o/r", Project: project, Checkout: "/ws", Shared: true} }

			roots, err := Playpen{Machine: m}.protect(ctx, run(good))
			if err != nil {
				t.Fatal(err)
			}
			var excluded []string
			for _, r := range roots {
				for _, x := range r.Exclude {
					excluded = append(excluded, x.Path)
				}
			}
			if want := 2 + 4 + 2 + 4; len(excluded) != want {
				t.Errorf("%d exclusions, want %d: %q", len(excluded), want, excluded)
			}
			found, err := machine.Look(ctx, a.m, excluded...)
			if err != nil {
				t.Fatal(err)
			}
			for i, f := range found {
				if f.Link || f.Dir != (filepath.Base(excluded[i]) == "hooks") || !f.Exists() {
					t.Errorf("%s: %+v", excluded[i], f)
				}
			}
			for path, want := range map[string]string{".jj/repo/config.toml": "own", "own.toml": "own", ".git/commondir": ".\n"} {
				if b, err := a.m.CopyOut(ctx, filepath.Join(good, path), 10); err != nil || string(b) != want {
					t.Errorf("%s: %q, %v; want %q", path, b, err, want)
				}
			}

			if _, err := (Playpen{Machine: m}).protect(ctx, run(bad)); err == nil || !strings.Contains(err.Error(), "lib/a/hooks read-only in the sandbox: it is a symlink") {
				t.Errorf("a linked hooks: %v", err)
			}
		})
	}
}

// withJJ is a machine whose jj does nothing.
type withJJ struct{ machine.Machine }

func (w withJJ) Run(ctx context.Context, c machine.Command) ([]byte, error) {
	if c.Program == "jj" {
		return nil, nil
	}
	return w.Machine.Run(ctx, c)
}

// An agent's state whose directories it made links out of it is refused, and nothing is removed where
// they lead.
func TestSeedLinkedState(t *testing.T) {
	t.Parallel()
	home, dir, agents, away := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	writeT(t, filepath.Join(away, "developer.md"), "kept")
	writeT(t, filepath.Join(away, "skills", "s", "SKILL.md"), "kept")
	claude := filepath.Join(agents, "p", "claude")
	for _, link := range []string{filepath.Join(claude, "rules"), filepath.Join(agents, "p", "agy", ".gemini")} {
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(away, link); err != nil {
			t.Fatal(err)
		}
	}
	before := tree(t, away)
	p := Playpen{Host: tools(), Home: home, Dir: dir, Agents: agents}
	if err := p.seed(t.Context(), claude, nil); err == nil || !strings.Contains(err.Error(), "rules is not a directory") {
		t.Errorf("claude's: %v", err)
	}
	if err := p.seedAgy(t.Context(), "p", dir); err == nil || !strings.Contains(err.Error(), ".gemini is not a directory") {
		t.Errorf("agy's: %v", err)
	}
	if after := tree(t, away); after != before {
		t.Errorf("changed through a link:\n%s\nwas\n%s", after, before)
	}
}

// A token past half its life is minted again and replaced whole, and a fresher one is left. One that cannot
// be minted, or written, keeps the old file and is due still; one whose run was removed is not made again.
func TestRenew(t *testing.T) {
	t.Parallel()
	ctx, m := t.Context(), machinetest.New(nil)
	env, c := playpenOn(t, m, "/box")
	mint, asked := minting(t, time.Hour)
	bad := filepath.Join(t.TempDir(), "mint")
	if err := exectest.WriteScript(bad, "exit 3\n"); err != nil {
		t.Fatal(err)
	}
	minters := func(model, github []string) {
		env.cfg.Account = map[string]config.Account{"claude": {ModelMinter: model, GitHubMinter: github}}
	}
	minters(mint, mint)
	run := env.run(environment.Run{Checkout: c, Harness: "h"})
	model, github := run.credentials()[0].file(), run.credentials()[1].file()
	now := time.Now()
	fresh, due := expiry{now.Add(-25 * time.Minute), now.Add(35 * time.Minute)}, expiry{now.Add(-35 * time.Minute), now.Add(25 * time.Minute)}
	set := func(model_, github_ expiry) {
		t.Helper()
		for _, name := range []string{model, github} {
			putThere(t, m, filepath.Join(run.Tokens, name), "old")
		}
		if err := env.keep(c, map[string]expiry{model: model_, github: github_}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what string, wantRenewed bool, wantErr string, isNew map[string]bool) {
		t.Helper()
		renewed, err := env.RenewTokens(ctx, c, "h")
		if renewed != wantRenewed || (err != nil) != (wantErr != "") || err != nil && (!strings.Contains(err.Error(), wantErr) || strings.Contains(err.Error(), "SECRET")) {
			t.Errorf("%s: renewed %v, %v; want %v, %q", what, renewed, err, wantRenewed, wantErr)
		}
		for name, fresh := range isNew {
			b, perm, _ := m.File(filepath.Join(run.Tokens, name))
			if strings.Contains(string(b), "SECRET-") != fresh || !fresh && string(b) != "old" || fresh && perm != 0o600 {
				t.Errorf("%s: %s is %q, mode %v", what, name, b, perm)
			}
		}
	}

	set(due, fresh)
	check("one due", true, "", map[string]bool{model: true, github: false})
	if b, err := os.ReadFile(asked); err != nil || string(b) != environment.ModelHost+"\n" {
		t.Errorf("minted for %q, %v", b, err)
	}
	ran := len(m.Ran())
	check("none due", false, "", map[string]bool{model: true, github: false})
	if len(m.Ran()) != ran {
		t.Errorf("the machine was asked: %v", m.Ran()[ran:])
	}

	set(due, due)
	minters([]string{bad}, mint)
	check("a mint fails", true, "model_minter", map[string]bool{model: false, github: true})
	minters(mint, mint)
	check("the next time", true, "", map[string]bool{model: true, github: true})

	// A GitHub identity with no login renews nothing of GitHub's, and the model's token all the same.
	set(due, due)
	host := env.p.Host
	env.p.Host.ForProject = func(string) hosttools.Tools {
		return hosttools.Tools{Identity: identity.Identity{Name: "work", GHConfigDir: filepath.Join(t.TempDir(), "gone")}}
	}
	check("no login", true, "identity work", map[string]bool{model: true, github: false})
	env.p.Host = host
	check("logged in again", true, "", map[string]bool{github: true})

	set(due, fresh)
	env.p.Machine = &stuck{m, func(cmd machine.Command) bool { return slices.Contains(cmd.Args, machine.ReplaceScript) }}
	given, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if renewed, err := env.RenewTokens(given, c, "h"); renewed || err == nil {
		t.Errorf("not replaced: %v, %v", renewed, err)
	}
	env.p.Machine = m
	check("once it answers", true, "", map[string]bool{model: true, github: false})

	if err := env.forget(c); err != nil {
		t.Fatal(err)
	}
	check("nothing known of either", true, "", map[string]bool{model: true, github: true})
	for _, c := range m.Ran() {
		if line := strings.Join(c.Args, " ") + string(c.Stdin); strings.Contains(line, "SECRET") {
			t.Errorf("a token is in %s", line)
		}
	}

	// One near its end when it was minted is due before half its life.
	set(expiry{now.Add(-time.Minute), now.Add(11 * time.Minute)}, fresh)
	check("a short one", true, "", map[string]bool{model: true, github: false})

	// What a launch wrote while the token was minted stays.
	set(due, fresh)
	if put, err := env.replaceToken(ctx, c, filepath.Join(run.Tokens, model), fresh, token{"SECRET-late", fresh}); put || err != nil {
		t.Errorf("over a launch's: %v, %v", put, err)
	}
	if b, _, _ := m.File(filepath.Join(run.Tokens, model)); string(b) != "old" {
		t.Errorf("over a launch's: %q", b)
	}

	if left := env.Remove(c); len(left) != 0 {
		t.Fatalf("left %q", left)
	}
	if _, err := os.Stat(env.expiries(c)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the expiries: %v", err)
	}
	if renewed, err := env.RenewTokens(ctx, c, "h"); renewed || err != nil {
		t.Errorf("once removed: %v, %v", renewed, err)
	}
	if left := tokenFiles(t, m, run.Tokens); len(left) != 0 {
		t.Errorf("made again: %v", left)
	}
}

// The minter that a policy there names prints the file as it is, an expired token too, whether it is given
// its request with an end of line or without.
func TestPrintToken(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "it's a token")
	const line = `{"expires_at":"2001-01-01T00:00:00Z","token":"a\\b%s"}` + "\n"
	writeT(t, file, line)
	r := Run{Kind: quota.KindClaude, Tokens: filepath.Dir(file)}
	minters, routes := r.authenticated()
	argv := slices.Clone(minters[routes[0].Minter].Command)
	if want := filepath.Join(r.Tokens, "model-api-anthropic-com"); argv[len(argv)-1] != want {
		t.Errorf("it prints %s, want %s", argv[len(argv)-1], want)
	}
	argv[len(argv)-1] = file
	for _, asked := range []string{"", "{}", "{}\n"} {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env, cmd.Stdin = []string{}, strings.NewReader(asked)
		if out, err := cmd.Output(); err != nil || string(out) != line {
			t.Errorf("asked %q: %q, %v", asked, out, err)
		}
	}
}
