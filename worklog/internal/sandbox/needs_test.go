package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
)

// A wrapper in the store as nixpkgs writes one, by its paths there: its own, its interpreter's and its target's.
const (
	wrapperPath = "/nix/store/www-claude-code"
	bashPath    = "/nix/store/bbb-bash-interactive-5.3p9"
	targetPath  = "/nix/store/ccc-claude-code-2.1.318"
	wrapperText = "#! " + bashPath + "/bin/bash -e\nexport A='b c'\nexec -a \"$0\" \"" + targetPath + "/bin/claude\" \\\n  --plugin-dir /x \"$@\"\n"
	itsClosure  = bashPath + "\n" + targetPath + "\n" + wrapperPath + "\n"
)

// wrapped is shellsOn's playpen where h's program, found by its name, is a link to that wrapper, and which has all else
// that a launch needs.
func wrapped(t *testing.T) (*shells, boundary, environment.Checkout) {
	t.Helper()
	s, env, c := shellsOn(t)
	s.needs = map[string]string{wrapperPath: itsClosure}
	putThere(t, s.m, "/bin/playpen", "\x7fELF")
	s.m.Mkdir("/bin")
	src := t.TempDir()
	link := filepath.Join(src, "agent")
	if err := os.Symlink(wrapperPath+"/bin/claude", link); err != nil {
		t.Fatal(err)
	}
	s.m.Mkdir("/profile")
	if err := s.m.CopyIn(t.Context(), src, "/profile/bin"); err != nil {
		t.Fatal(err)
	}
	s.m.Path = "/bin:/profile/bin"
	putThere(t, s.m, wrapperPath+"/bin/claude", wrapperText)
	env.p.Exe = "/opt/playpen"
	env.p.Host.JJ = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		return []byte(map[string]string{"user.name": "Dev\n", "user.email": "dev@example.com\n"}[args[len(args)-1]]), nil
	}
	mint, _ := minting(t, time.Hour)
	env.cfg.Account = map[string]config.Account{"claude": {ModelMinter: mint, GitHubMinter: mint}}
	declare(env, environment.NeedNix)
	return s, env, c
}

// declare has the machine of env's runs declare capabilities.
func declare(env boundary, capabilities ...string) {
	m := env.cfg.Machine["shirka"]
	m.Capabilities = capabilities
	env.cfg.Machine["shirka"] = m
}

// launched is what the policy of a launch grants beside the checkout.
func launched(t *testing.T, s *shells, env boundary, c environment.Checkout) []string {
	t.Helper()
	launch, err := env.Prepare(t.Context(), environment.Run{Checkout: c, Harness: "h"})
	if err != nil {
		t.Fatal(err)
	}
	launch.Started()
	doc, _, _ := s.m.File(launch.Argv[3])
	if strings.Count(string(doc), "mode: readwrite") != 1 {
		t.Errorf("more than the checkout is granted to write:\n%s", doc)
	}
	return grants(t, doc)
}

// A launch whose program leads into the nix store is granted all that the store says it needs, asked once for all
// launches, and so is a path of its toolchain.
func TestStoreProgramGrantsItsClosure(t *testing.T) {
	t.Parallel()
	s, env, c := wrapped(t)
	const extra, itsNeed = "/nix/store/eee-extra", "/nix/store/fff-need"
	s.needs[extra] = extra + "\n" + itsNeed + "\n"
	putThere(t, s.m, extra+"/lib/x", "")
	named(env, "", extra, "/opt/lib")
	s.m.Mkdir("/opt/lib")
	if err := env.PrepareFor(t.Context(), "o/r", func(string) {}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got := launched(t, s, env, c)
		for _, p := range []string{wrapperPath, bashPath, targetPath, "/profile/bin/agent", extra, itsNeed, "/opt/lib"} {
			if n := len(slices.DeleteFunc(slices.Clone(got), func(g string) bool { return g != p })); n != 1 {
				t.Errorf("%s is granted %d times: %q", p, n, got)
			}
		}
	}
	if r := env.Preflight(t.Context(), "h")[0]; len(r.Failures)+len(r.Warnings) != 0 {
		t.Errorf("preflight %+v", r)
	}
	if !slices.Equal(s.asked, []string{wrapperPath, extra}) {
		t.Errorf("the store was asked for %q, want each once", s.asked)
	}
}

// With no nix declared, or a store that does not answer, a launch is granted what it was before, and the preflight says
// that what the program needs is not known. It fails for what a script is sure to lack.
func TestStoreProgramNotKnown(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set   func(s *shells, env boundary)
		why   string
		mend  string
		asked int
	}{
		"no nix declared": {func(_ *shells, env boundary) { declare(env) }, "the machine declares no nix", "add nix to the capabilities of machine shirka", 0},
		"no answer":       {func(s *shells, _ boundary) { s.needs[wrapperPath] = "" }, "cannot connect to the daemon", "have the nix store of machine shirka answer", 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, env, at := wrapped(t)
			c.set(s, env)
			preflight := func(runs ...string) {
				t.Helper()
				r := env.Preflight(t.Context(), "h")[0]
				if len(r.Failures) != len(runs) {
					t.Fatalf("failures %q, want one for each of %q", r.Failures, runs)
				}
				for i, path := range runs {
					for _, want := range []string{"program /profile/bin/agent is a script that runs " + path + ", which", c.why, c.mend} {
						if !strings.Contains(r.Failures[i], want) {
							t.Errorf("failure %q, want %q in it", r.Failures[i], want)
						}
					}
				}
				if !slices.ContainsFunc(r.Warnings, func(w string) bool {
					return strings.Contains(w, "what /profile/bin/agent needs of the nix store is not known") && strings.Contains(w, c.why)
				}) {
					t.Errorf("warnings %q, want one of %q", r.Warnings, c.why)
				}
			}
			preflight(bashPath+"/bin/bash", targetPath+"/bin/claude")
			s.m.Mkdir(bashPath)
			s.m.Mkdir(targetPath)
			named(env, "", bashPath, targetPath)
			s.needs[bashPath], s.needs[targetPath] = bashPath+"\n", targetPath+"\n"
			preflight()
			if err := env.PrepareFor(t.Context(), "o/r", func(string) {}); err != nil {
				t.Fatal(err)
			}
			if got := launched(t, s, env, at); slices.Contains(got, wrapperPath) || !slices.Contains(got, "/profile/bin/agent") {
				t.Errorf("granted %q", got)
			}
			if n := len(slices.DeleteFunc(slices.Clone(s.asked), func(p string) bool { return p != wrapperPath })); n != c.asked {
				t.Errorf("the store was asked %d times, want %d", n, c.asked)
			}
		})
	}
}

// A store that hangs is one that does not answer, and no machine that does not, however many paths it would be asked for.
func TestStoreHangs(t *testing.T) {
	t.Parallel()
	s, env, _ := wrapped(t)
	asked := 0
	named(env, "", "/nix/store/eee-a", "/nix/store/eee-b", "/nix/store/eee-c", "/nix/store/eee-d")
	for _, p := range []string{"a", "b", "c", "d"} {
		s.m.Mkdir("/nix/store/eee-" + p)
	}
	env.p.Machine = &stuck{s.m, func(c machine.Command) bool {
		if slices.Contains(c.Args, "path-info") {
			asked++
			return true
		}
		return false
	}}
	synctest.Test(t, func(t *testing.T) {
		r := env.Preflight(t.Context(), "h")[0]
		if asked != 1 || len(r.Failures) != 2 || !strings.Contains(strings.Join(r.Warnings, "\n"), "is not known") {
			t.Errorf("%+v", r)
		}
	})
}

// A path of the toolchain that is a link grants what it leads to, as playpen follows it.
func TestScriptRunsThroughALink(t *testing.T) {
	t.Parallel()
	s, env, _ := wrapped(t)
	src := t.TempDir()
	if err := os.Symlink("/opt/cellar/bash", filepath.Join(src, "bash")); err != nil {
		t.Fatal(err)
	}
	if err := s.m.CopyIn(t.Context(), src, "/linked"); err != nil {
		t.Fatal(err)
	}
	putThere(t, s.m, "/opt/cellar/bash/bin/bash", "")
	putThere(t, s.m, "/opt/agent", "#!/opt/cellar/bash/bin/bash\n")
	named(env, "/opt/agent", "/linked/bash")
	if r := env.Preflight(t.Context(), "h")[0]; len(r.Failures) != 0 || len(r.Warnings) != 1 {
		t.Errorf("%+v", r)
	}
	named(env, "/opt/agent")
	const says = "harness h: program /opt/agent is a script that runs /opt/cellar/bash/bin/bash, which the launch does not grant: name it in the harness's sandbox_toolchain for machine shirka"
	if r := env.Preflight(t.Context(), "h")[0]; !slices.Equal(r.Failures, []string{says}) {
		t.Errorf("with no toolchain: %+v", r)
	}
}

// What a script runs is its interpreter, and what its last command becomes when that names it by a path.
func TestScriptRuns(t *testing.T) {
	t.Parallel()
	for script, want := range map[string][]string{
		"\x7fELF":                             nil,
		"#!/bin/sh":                           {"/bin/sh"},
		"#! /a/bash -e\n":                     {"/a/bash"},
		"#!node\n":                            nil,
		"#!\n":                                nil,
		wrapperText:                           {bashPath + "/bin/bash", targetPath + "/bin/claude"},
		"#!/usr/bin/env bash\nexec /b \"$@\"": {"/usr/bin/env", "/b"},
		"#!/usr/bin/env -S zsh -f\nexec /b":   {"/usr/bin/env", "/b"},
		"#!/bin/sh\nexec '/a b'\\ c/\"d\\\"e\" x # y\n\n# last\n": {"/bin/sh", "/a b c/d\"e"},
		"#!/bin/sh\nexec -a x -- /b":                              {"/bin/sh", "/b"},
		"#!/bin/sh\nexec -cl /b":                                  {"/bin/sh", "/b"},
		"#!/bin/sh\nA=1; exec /b;":                                {"/bin/sh", "/b"},
		"#!/bin/sh\nexec /b &":                                    {"/bin/sh"},
		"#!/bin/sh\nexec /b 2>/log":                               {"/bin/sh", "/b"},
		"#!/bin/sh\nA=$(x)\nexec /b":                              {"/bin/sh"},
		"#!/bin/sh\nset -- `x`\nexec /b":                          {"/bin/sh"},
		"#!/bin/sh\nPATH=${PATH/':/x:'/':'}\nexec /b":             {"/bin/sh", "/b"},
		"#!/bin/sh\nexec ~/b":                                     {"/bin/sh"},
		"#!/bin/sh\n[ -x /a ] && exec /a\nexec /b":                {"/bin/sh"},
		"#!/bin/sh\ntest -x /a &&\nexec /a":                       {"/bin/sh"},
		"#!/bin/sh\n/a\nexec /b":                                  {"/bin/sh"},
		"#!/bin/sh\nset -e\nA=1 B=\"$C\"\nPATH=${PATH:+':'$PATH':'}\nexport PATH\nexec /b": {"/bin/sh", "/b"},
		"#!/bin/sh\nA=1 cmd\nexec /b":        {"/bin/sh"},
		"#!/bin/sh\nexec \"$HOME/b\"":        {"/bin/sh"},
		"#!/bin/sh\nexec /b/$X":              {"/bin/sh"},
		"#!/bin/sh\nexec /b*":                {"/bin/sh"},
		"#!/bin/sh\nexec claude":             {"/bin/sh"},
		"#!/bin/sh\nexec 'open":              {"/bin/sh"},
		"#!/bin/sh\nexec >/log":              {"/bin/sh"},
		"#!/bin/sh\n/b \"$@\"":               {"/bin/sh"},
		"#!/bin/sh\nif x; then\nexec /b\nfi": {"/bin/sh"},
		"#!/a/python3\nexec /b":              {"/a/python3"},
	} {
		if got := scriptRuns([]byte(script)); !slices.Equal(got, want) {
			t.Errorf("%q runs %q, want %q", script, got, want)
		}
	}
}

// Here, a script in the store that runs what its closure lacks is a warning, and one that lacks nothing is none.
func TestStoreScriptHere(t *testing.T) {
	t.Parallel()
	_, env, _ := wrapped(t)
	for closure, want := range map[string]int{itsClosure: 0, wrapperPath + "\n" + bashPath + "\n": 1} {
		there := env.programsHere(t.Context())
		there.find = func(name string) (string, error) { return "/profile/bin/agent", nil }
		there.head = func(string) ([]byte, error) { return []byte(wrapperText), nil }
		there.needs = func(string) (storeNeed, error) {
			return storeNeed{real: wrapperPath + "/bin/claude", paths: strings.Fields(closure)}, nil
		}
		if failures, warnings := lacks(env.cfg, "playpen", "", "h", there, there); len(failures) != 0 || len(warnings) != want {
			t.Errorf("with %q: %q and %q, want %d warnings", closure, failures, warnings, want)
		}
	}
}

// symlinkThere places a symlink at dst pointing to target on the fake machine m.
func symlinkThere(t *testing.T, m *machinetest.Fake, target, dst string) {
	t.Helper()
	src := t.TempDir()
	name := filepath.Base(dst)
	if err := os.Symlink(target, filepath.Join(src, name)); err != nil {
		t.Fatal(err)
	}
	m.Mkdir(filepath.Dir(dst))
	stage := "/link-stage-" + name
	if err := m.CopyIn(t.Context(), src, stage); err != nil {
		t.Fatal(err)
	}
	if err := machine.Rename(t.Context(), m, stage+"/"+name, dst); err != nil {
		t.Fatal(err)
	}
	if err := machine.Remove(t.Context(), m, stage); err != nil {
		t.Fatal(err)
	}
}

// agyOn is wrapped with h switched to an antigravity harness whose program is a plain binary
// (no nix store wrapper of its own), and /bin/sh linked to target on the fake machine.
func agyOn(t *testing.T, shTarget string) (*shells, boundary, environment.Checkout) {
	t.Helper()
	s, env, c := wrapped(t)
	h := env.cfg.Harness["h"]
	h.Kind = quota.KindAntigravity
	env.cfg.Harness["h"] = h
	env.cfg.Account[quota.KindAntigravity] = env.cfg.Account["claude"]
	putThere(t, s.m, "/bin/agent", "\x7fELF")
	s.m.Mkdir(c.Path)
	named(env, "/bin/agent")
	if shTarget != "" {
		symlinkThere(t, s.m, shTarget, "/bin/sh")
	}
	return s, env, c
}

// An antigravity launch grants agy-phantom's interpreter (/bin/sh) as it resolves on the machine,
// with its nix store closure when it is in the store, with no sandbox_toolchain set; naming /bin/sh
// in sandbox_toolchain is still harmless; a non-store interpreter outside systemDirs is granted;
// and a system /bin/sh (as on macOS) adds nothing to the policy.
func TestLaunchScriptInterpreterGranted(t *testing.T) {
	t.Parallel()
	const glibcPath = "/nix/store/ggg-glibc-2.40"
	const shClosure = bashPath + "\n" + glibcPath + "\n"

	t.Run("nix store closure", func(t *testing.T) {
		t.Parallel()
		s, env, c := agyOn(t, bashPath+"/bin/sh")
		putThere(t, s.m, bashPath+"/bin/sh", "\x7fELF")
		s.needs[bashPath] = shClosure
		if err := env.PrepareFor(t.Context(), "o/r", func(string) {}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			got := launched(t, s, env, c)
			for _, p := range []string{bashPath, glibcPath} {
				if n := len(slices.DeleteFunc(slices.Clone(got), func(g string) bool { return g != p })); n != 1 {
					t.Errorf("%s is granted %d times: %q", p, n, got)
				}
			}
			if slices.Contains(got, "/bin/sh") {
				t.Errorf("/bin/sh redundantly granted alongside its store closure: %q", got)
			}
		}
		if !slices.Equal(s.asked, []string{bashPath}) {
			t.Errorf("the store was asked for %q, want [%s] once", s.asked, bashPath)
		}
		// Naming /bin/sh in sandbox_toolchain is still harmless and grants no duplicate closure paths.
		named(env, "/bin/agent", "/bin/sh")
		got := launched(t, s, env, c)
		for _, p := range []string{bashPath, glibcPath, "/bin/sh"} {
			if n := len(slices.DeleteFunc(slices.Clone(got), func(g string) bool { return g != p })); n != 1 {
				t.Errorf("with sandbox_toolchain: %s is granted %d times: %q", p, n, got)
			}
		}
	})

	t.Run("non-store outside system dirs", func(t *testing.T) {
		t.Parallel()
		const custom = "/opt/shell/bin/sh"
		s, env, c := agyOn(t, custom)
		putThere(t, s.m, custom, "\x7fELF")
		if err := env.PrepareFor(t.Context(), "o/r", func(string) {}); err != nil {
			t.Fatal(err)
		}
		got := launched(t, s, env, c)
		if !slices.Contains(got, custom) {
			t.Errorf("custom interpreter %s not granted: %q", custom, got)
		}
	})

	t.Run("system /bin/sh unchanged", func(t *testing.T) {
		t.Parallel()
		s, env, c := agyOn(t, "")
		putThere(t, s.m, "/bin/sh", "\x7fELF")
		if err := env.PrepareFor(t.Context(), "o/r", func(string) {}); err != nil {
			t.Fatal(err)
		}
		got := launched(t, s, env, c)
		if slices.Contains(got, "/bin/sh") || len(s.asked) != 0 {
			t.Errorf("system /bin/sh changed launch: granted %q, asked %q", got, s.asked)
		}
	})

	t.Run("unknown store closure grants no bare interpreter path", func(t *testing.T) {
		t.Parallel()
		s, env, c := agyOn(t, bashPath+"/bin/sh")
		putThere(t, s.m, bashPath+"/bin/sh", "\x7fELF")
		declare(env) // no nix capability declared -> unknown closure
		if err := env.PrepareFor(t.Context(), "o/r", func(string) {}); err != nil {
			t.Fatal(err)
		}
		got := launched(t, s, env, c)
		if slices.Contains(got, bashPath) || slices.Contains(got, bashPath+"/bin/sh") {
			t.Errorf("unknown store closure granted interpreter without closure: %q", got)
		}
	})
}

// Preflight fails for a machine when a generated launch script's interpreter cannot be resolved
// or is in the nix store with an unknown closure, naming the script and the path; it passes when
// the interpreter resolves and its closure (if in the store) is known.
func TestPreflightLaunchScriptInterpreter(t *testing.T) {
	t.Parallel()
	const glibcPath = "/nix/store/ggg-glibc-2.40"
	const shClosure = bashPath + "\n" + glibcPath + "\n"

	for name, c := range map[string]struct {
		shTarget string
		putSh    bool
		setup    func(s *shells, env boundary)
		wantFail []string
		wantWarn []string
	}{
		"missing /bin/sh": {
			wantFail: []string{"agy-phantom", "/bin/sh"},
		},
		"dangling /bin/sh symlink": {
			shTarget: bashPath + "/bin/sh",
			wantFail: []string{"agy-phantom", "/bin/sh"},
		},
		"store /bin/sh with no nix declared": {
			shTarget: bashPath + "/bin/sh",
			putSh:    true,
			setup:    func(_ *shells, env boundary) { declare(env) },
			wantFail: []string{"agy-phantom", "/bin/sh", bashPath + "/bin/sh", "the machine declares no nix", "add nix to the capabilities of machine shirka"},
		},
		"store /bin/sh with nix not answering": {
			shTarget: bashPath + "/bin/sh",
			putSh:    true,
			setup:    func(s *shells, _ boundary) { s.needs[bashPath] = "" },
			wantFail: []string{"agy-phantom", "/bin/sh", bashPath + "/bin/sh", "cannot connect to the daemon", "have the nix store of machine shirka answer"},
		},
		"store /bin/sh with no nix declared still fails with sandbox_toolchain": {
			shTarget: bashPath + "/bin/sh",
			putSh:    true,
			setup: func(_ *shells, env boundary) {
				declare(env)
				named(env, "/bin/agent", bashPath)
			},
			wantFail: []string{"agy-phantom", "/bin/sh", bashPath + "/bin/sh", "the machine declares no nix", "add nix to the capabilities of machine shirka"},
			wantWarn: []string{"what " + bashPath + " needs of the nix store is not known"},
		},
		"store /bin/sh with nix not answering still fails with sandbox_toolchain": {
			shTarget: bashPath + "/bin/sh",
			putSh:    true,
			setup: func(s *shells, env boundary) {
				s.needs[bashPath] = ""
				named(env, "/bin/agent", bashPath)
			},
			wantFail: []string{"agy-phantom", "/bin/sh", bashPath + "/bin/sh", "cannot connect to the daemon", "have the nix store of machine shirka answer"},
			wantWarn: []string{"what " + bashPath + " needs of the nix store is not known"},
		},
		"store /bin/sh with closure known": {
			shTarget: bashPath + "/bin/sh",
			putSh:    true,
			setup:    func(s *shells, _ boundary) { s.needs[bashPath] = shClosure },
		},
		"system /bin/sh": {
			putSh: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, env, _ := agyOn(t, c.shTarget)
			if c.putSh {
				target := c.shTarget
				if target == "" {
					target = "/bin/sh"
				}
				putThere(t, s.m, target, "\x7fELF")
			}
			if c.setup != nil {
				c.setup(s, env)
			}
			r := env.Preflight(t.Context(), "h")[0]
			if len(c.wantFail) == 0 {
				if len(r.Failures) != 0 {
					t.Errorf("got failures %q, want none", r.Failures)
				}
				if len(c.wantWarn) == 0 {
					if len(r.Warnings) != 0 {
						t.Errorf("got warnings %q, want none", r.Warnings)
					}
				} else {
					for _, want := range c.wantWarn {
						if !slices.ContainsFunc(r.Warnings, func(w string) bool { return strings.Contains(w, want) }) {
							t.Errorf("warnings %q missing %q", r.Warnings, want)
						}
					}
				}
				return
			}
			if len(r.Failures) != 1 {
				t.Fatalf("got failures %q, want 1", r.Failures)
			}
			for _, want := range c.wantFail {
				if !strings.Contains(r.Failures[0], want) {
					t.Errorf("failure %q missing %q", r.Failures[0], want)
				}
			}
			if strings.Contains(r.Failures[0], "sandbox_toolchain") {
				t.Errorf("failure %q must not offer sandbox_toolchain as a remedy", r.Failures[0])
			}
			for _, want := range c.wantWarn {
				if !slices.ContainsFunc(r.Warnings, func(w string) bool { return strings.Contains(w, want) }) {
					t.Errorf("warnings %q missing %q", r.Warnings, want)
				}
			}
		})
	}

	// On this machine: unresolved or unknown-closure /bin/sh fails (offering only the nix remedy,
	// not silenced by naming the store path in sandbox_toolchain), and system /bin/sh passes unchanged.
	t.Run("local machine", func(t *testing.T) {
		t.Parallel()
		_, env, _ := agyOn(t, "")
		mk := func(findSh error, shNeed storeNeed) programs {
			return programs{
				find: func(name string) (string, error) {
					if name == "/bin/sh" {
						if findSh != nil {
							return "", findSh
						}
						return "/bin/sh", nil
					}
					return "/opt/" + filepath.Base(name), nil
				},
				head: func(string) ([]byte, error) { return []byte("\x7fELF"), nil },
				real: func(p string) (string, error) { return p, nil },
				needs: func(p string) (storeNeed, error) {
					if p == "/bin/sh" {
						return shNeed, nil
					}
					if p == bashPath {
						return storeNeed{real: bashPath, unknown: shNeed.unknown}, nil
					}
					return storeNeed{real: p}, nil
				},
			}
		}
		if f, w := lacks(env.cfg, "playpen", "", "h", mk(nil, storeNeed{real: "/bin/sh"}), mk(nil, storeNeed{real: "/bin/sh"})); len(f) != 0 || len(w) != 0 {
			t.Errorf("system /bin/sh here: failures %q, warnings %q", f, w)
		}
		p := mk(&os.PathError{Op: "stat", Path: "/bin/sh", Err: os.ErrNotExist}, storeNeed{})
		if f, _ := lacks(env.cfg, "playpen", "", "h", p, p); len(f) != 1 || !strings.Contains(f[0], "agy-phantom") || !strings.Contains(f[0], "/bin/sh") {
			t.Errorf("missing /bin/sh here: failures %q", f)
		}
		p = mk(nil, storeNeed{real: bashPath + "/bin/sh", unknown: errNoNix})
		if f, _ := lacks(env.cfg, "playpen", "", "h", p, p); len(f) != 1 || !strings.Contains(f[0], "agy-phantom") || !strings.Contains(f[0], "/bin/sh") || strings.Contains(f[0], "sandbox_toolchain") {
			t.Errorf("unknown store closure here: failures %q", f)
		}
		h := env.cfg.Harness["h"]
		h.SandboxToolchain = []string{bashPath}
		env.cfg.Harness["h"] = h
		if f, w := lacks(env.cfg, "playpen", "", "h", p, p); len(f) != 1 || len(w) != 1 || !strings.Contains(f[0], "agy-phantom") {
			t.Errorf("unknown store closure here with sandbox_toolchain still fails: failures %q, warnings %q", f, w)
		}
	})
}
