package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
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

// Everything Prepare does for a run is done on its machine, for claude and for agy, a worker, a later
// stage and a reviewer: every path of the machine's is one of this disk's too, with files there that
// Prepare would edit, replace or remove, and none is touched. What it leaves here is its locks.
func TestPrepareOnMachine(t *testing.T) {
	t.Parallel()
	const store = "/nix/store/aaa-shell-env"
	account := config.Account{ModelMinter: []string{"/mint"}, GitHubMinter: []string{"/mint"}}
	for _, kind := range []string{quota.KindClaude, quota.KindAntigravity} {
		for _, stage := range []string{"worker", "later stage", "reviewer"} {
			t.Run(kind+" "+stage, func(t *testing.T) {
				t.Parallel()
				root, home, here := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "here")
				dir, agents, project, ws, tools := filepath.Join(root, "state"), filepath.Join(root, "agents"), filepath.Join(root, "project"), filepath.Join(root, "ws", "issue-1"), filepath.Join(root, "tools")
				m := machinetest.New(map[string]machinetest.Program{
					"git": answer(map[string]string{"rev-parse": "c0ffee\n", "show c0ffee:flake.nix": "{}", "show c0ffee:flake.lock": "lock"}),
					"jj":  answer(map[string]string{"user.name": "Dev\n", "user.email": "dev@example.com\n"}),
					"/opt/nix": answer(map[string]string{
						"--out-link": store + "\n", "path-info": store + "\n",
						"print-dev-env": `{"variables":{"PATH":{"value":"` + tools + `"}}}`,
					}),
					"/opt/playpen": answer(map[string]string{"check --policy": ""}),
				})
				m.Path = "/opt/bin"

				r := environment.Run{Checkout: environment.Checkout{Repo: "o/r", Name: "issue-1", Path: ws}, Harness: "h"}
				work, profile, runDir := ws, "qm-o-r", RunDir(dir, "o/r", "issue-1")
				report := filepath.Join(ws, publish.ReportDir)
				switch stage {
				case "later stage":
					r.Files = map[string][]byte{publish.ReportDir + "/new": []byte("new"), publish.ReportDir + "/gone": nil}
				case "reviewer":
					r.Review, r.Files = true, map[string][]byte{"diff": []byte("diff"), "docs/adr/1.md": []byte("one")}
					work, profile, runDir = ReviewDir(dir, "o/r", "issue-1"), "qm-o-r-review", filepath.Dir(ReviewDir(dir, "o/r", "issue-1"))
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
					filepath.Join(project, "README"):                              "",
					filepath.Join(ws, "README"):                                   "",
					filepath.Join(report, "gone"):                                 "stale",
					filepath.Join(ReviewDir(dir, "o/r", "issue-1"), "stale"):      "stale",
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

				env := boundary{
					cfg: config.Config{
						Harness:  map[string]config.Harness{"h": {Kind: kind, Command: "agent", Account: "pro", Sandbox: config.SandboxPlaypen}},
						Account:  map[string]config.Account{"pro": account},
						Projects: config.Projects{Repos: map[string]config.Project{"o/r": {Path: project}}},
					},
					p: Playpen{Exe: "/opt/playpen", Nix: "/opt/nix", Machine: m, Dir: dir, Agents: agents, Local: here, Home: home, System: "aarch64-darwin"},
				}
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
				locks := []string{"locks", "locks/" + profile + ".state.lock"}
				if kind == quota.KindAntigravity {
					locks = slices.Insert(locks, 1, "locks/"+profile+".lock")
				}
				if !slices.Equal(left, locks) {
					t.Errorf("left here: %q, want %q", left, locks)
				}

				want := map[string]string{filepath.Join(state, "skills", "terse", "SKILL.md"): "a skill"}
				gone := []string{filepath.Join(state, "skills", "stale", "SKILL.md"), filepath.Join(state, "skills", ".trash", "x")}
				switch stage {
				case "later stage":
					want[filepath.Join(report, "new")] = "new"
					gone = append(gone, filepath.Join(report, "gone"))
				case "reviewer":
					want[filepath.Join(work, "diff")], want[filepath.Join(work, "docs", "adr", "1.md")] = "diff", "one"
					gone = append(gone, filepath.Join(work, "stale"))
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
				if !ok || !strings.Contains(string(policy), "path: /opt/bin/agent\n") {
					t.Errorf("policy %s", policy)
				}
				written := []string{"policy.yaml"}
				if stage != "reviewer" {
					written = append(written, "jj.toml", "gitconfig")
				}
				for _, name := range written {
					if b, perm, ok := m.File(filepath.Join(runDir, name)); !ok || len(b) == 0 || perm != 0o444 {
						t.Errorf("%s: %v, %d bytes, %v", name, ok, len(b), perm)
					}
				}
				if len(launch.Argv) < 4 || launch.Argv[0] != "/opt/playpen" || launch.Argv[3] != filepath.Join(runDir, "policy.yaml") || launch.Dir != work {
					t.Errorf("launch %+v", launch)
				}

				// Again, the closure comes from the cache there.
				ran := len(m.Ran())
				if launch, err = env.Prepare(t.Context(), r); err != nil {
					t.Fatal(err)
				}
				launch.Started()
				for _, c := range m.Ran()[ran:] {
					if c.Program == "/opt/nix" && c.Args[0] != "build" {
						t.Errorf("not from the cache: nix %q", c.Args)
					}
				}
			})
		}
	}
}

// Launches of one profile at once each find the developer's skills copied whole.
func TestSeedAtOnce(t *testing.T) {
	t.Parallel()
	p := Playpen{Home: t.TempDir(), Dir: t.TempDir()}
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
	for name, r := range map[string]environment.Run{
		"reviewer":    {Review: true, Files: map[string][]byte{"diff": []byte("diff")}},
		"later stage": {Files: map[string][]byte{publish.ReportDir + "/new": []byte("new")}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, m := t.TempDir(), machinetest.New(nil)
			env := boundary{
				cfg: config.Config{Harness: map[string]config.Harness{"h": {Kind: quota.KindAntigravity, Command: "agent"}}},
				p:   Playpen{Exe: "/opt/playpen", Machine: m, Dir: filepath.Join(root, "state"), Agents: filepath.Join(root, "agents"), System: "aarch64-darwin"},
			}
			before := tree(t, root)
			r.Harness, r.Checkout = "h", environment.Checkout{Repo: "o/r", Name: "issue-1", Path: filepath.Join(root, "ws")}
			if _, err := env.Prepare(t.Context(), r); err == nil || !strings.Contains(err.Error(), "another machine needs") {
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

// What only the main machine can do is refused for a run on another, and what is at the run's paths
// here is left alone.
func TestElsewhereRefused(t *testing.T) {
	t.Parallel()
	root, ctx := t.TempDir(), t.Context()
	c := environment.Checkout{Repo: "o/r", Name: "issue-1", Path: filepath.Join(root, "ws")}
	env := boundary{
		cfg: config.Config{Harness: map[string]config.Harness{"h": {Kind: quota.KindClaude, Command: "agent", Sandbox: config.SandboxPlaypen}}},
		p:   Playpen{Machine: machinetest.New(nil), Dir: filepath.Join(root, "state"), Agents: filepath.Join(root, "agents"), Local: filepath.Join(root, "here")},
	}
	writeT(t, filepath.Join(c.Path, publish.ReportFile), "{}")
	writeT(t, filepath.Join(ReviewDir(env.p.Dir, c.Repo, c.Name), publish.RecommendationsFile), "{}")
	writeT(t, settingsFile(geminiDir(env.p.Agents, "qm-o-r-agy")), `{"trustedWorkspaces": ["`+c.Path+`"]}`)
	before := tree(t, root)

	if left := env.Remove(c); len(left) != 1 || !strings.Contains(left[0], errElsewhere.Error()) {
		t.Errorf("Remove left %q", left)
	}
	if ready := env.Preflight(ctx, "h"); len(ready[0].Failures) != 1 || !strings.Contains(ready[0].Failures[0], errElsewhere.Error()) {
		t.Errorf("Preflight %+v", ready)
	}
	got := env.Collect(c)
	_, store := got.Store(ctx)
	_, branches := got.Branches(ctx)
	_, report := got.File(ctx, environment.Report, 10)
	_, recommendations := got.File(ctx, environment.Recommendations, 10)
	for what, err := range map[string]error{"Store": store, "Branches": branches, "Fetch": got.Fetch(ctx, root), "the report": report, "the recommendations": recommendations} {
		if !errors.Is(err, errElsewhere) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if after := tree(t, root); after != before {
		t.Errorf("this disk was changed:\n%s\nwas\n%s", after, before)
	}
}

// A copy that cannot be staged leaves the profile's last one; a source that is gone removes it.
func TestRefreshKeepsLastCopy(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	p := Playpen{Dir: t.TempDir()}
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
		if err := (Playpen{Agents: agents, Dir: dir}).Untrust("o/r", "issue-1", "/ws/issue-1"); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "profile qm-o-r-agy") {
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
			if err := (Playpen{Agents: agents, Dir: t.TempDir()}).Untrust("o/r", "issue-1", "/ws/issue-1"); err == nil || !strings.Contains(err.Error(), filepath.Join(profile, link)) {
				t.Errorf("err %v, want one that names the link", err)
			}
			if after := tree(t, away); after != before {
				t.Errorf("changed through the link:\n%s\nwas\n%s", after, before)
			}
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
	f.Edit(func(s *rextest.State) { s.Home, s.Path = home, "/usr/bin:/bin" })
	return []adapter{
		{"local", local(), real()},
		{"fake", fake, "/work"},
		{"rex", machine.Remote(f.Client(), "studio", t.TempDir(), func(err error) { t.Errorf("left behind: %v", err) }), real()},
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
	p := Playpen{Home: home, Dir: dir, Agents: agents}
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
