package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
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
[projects."o/r"]
isolation = ["playpen"]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := run([]string{"preflight", "--config", cfg}, &out, &errb, h)
	if code != 1 || !strings.Contains(out.String(), "other-playpen") {
		t.Errorf("code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
	in := map[string]bool{}
	for line := range strings.Lines(out.String()) {
		env, _, ok := strings.Cut(line, ": harness claude: ")
		if in[env] = true; !ok {
			t.Errorf("line %q", line)
		}
	}
	// The default playpen too, though no harness sets sandbox: the project's isolation puts runs there.
	if len(in) != 2 || !in["environment box"] || !in["environment +sandbox"] {
		t.Errorf("checked in %v", in)
	}
}

// With only a vm configured, a harness without sandbox is checked in the default playpen, which reviews
// the vm's runs, and its lines say that is what they are about.
func TestPreflightForReview(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	h.environ = []string{"PATH=" + t.TempDir()}
	cfg := filepath.Join(h.cwd, "worklog.toml")
	if err := os.WriteFile(cfg, []byte(`[harness.claude]
kind = "claude"
sandbox_command = "/no/claude"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
[environment.guest]
kind = "vm"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := run([]string{"preflight", "--config", cfg}, &out, &errb, h)
	if code != 1 || !strings.Contains(out.String(), "a review in the default playpen: harness claude: program /no/claude does not exist\n") {
		t.Errorf("code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
	for line := range strings.Lines(out.String()) {
		if !strings.HasPrefix(line, "a review in the default playpen: ") && !strings.HasPrefix(line, "environment guest: ") {
			t.Errorf("line %q", line)
		}
	}
}

// The github_minter of an identity's own is looked for once a project names the identity, and is no harness's failure.
func TestPreflightIdentity(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	h.environ = []string{"PATH=" + t.TempDir()}
	cfg := filepath.Join(h.cwd, "worklog.toml")
	check := func(projects string) (int, string) {
		t.Helper()
		table := "gh_config_dir = \"/gh\"\nname = \"O\"\nemail = \"o@w.example\"\nsigning_key = \"k\"\ngithub_minter = [\"mint-tpyo\"]\n"
		if err := os.WriteFile(cfg, []byte("[identity.work]\n"+table+"[identity.unused]\n"+table+projects), 0o644); err != nil {
			t.Fatal(err)
		}
		var out, errb bytes.Buffer
		return run([]string{"preflight", "--config", cfg}, &out, &errb, h), out.String() + errb.String()
	}
	if code, out := check("[projects.\"acme/*\"]\nidentity = \"work\"\n"); code != 1 || !strings.HasPrefix(out, "identity work: github_minter mint-tpyo not found on PATH") || strings.Count(out, "\n") != 1 {
		t.Errorf("code %d, %q", code, out)
	}
	if code, out := check(""); code != 0 || out != "" {
		t.Errorf("no project names it: code %d, %q", code, out)
	}
}

// Another machine's warnings are printed under its name and fail nothing, and a script there that is sure to run what is
// not granted fails it.
func TestPreflightMachineWarning(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	bin, work := t.TempDir(), t.TempDir()
	wrapper := filepath.Join(bin, "claude")
	for _, name := range []string{"nix", "playpen", "mint"} {
		if err := exectest.WriteScript(filepath.Join(bin, name), "exit 0\n"); err != nil {
			t.Fatal(err)
		}
	}
	if err := exectest.WriteScript(wrapper, "echo '2.1.358 (Claude Code)'\n"); err != nil {
		t.Fatal(err)
	}
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) { s.Home, s.Path = t.TempDir(), bin+":"+os.Getenv("PATH") })
	h.lookPath = func(name string) (string, error) {
		if name == "rex" {
			return rx.Bin, nil
		}
		return "", errors.New("not found")
	}
	h.environ = []string{"PATH=" + bin + ":" + os.Getenv("PATH")}
	h.getenv = func(name string) string {
		return map[string]string{"XDG_STATE_HOME": filepath.Join(h.home, "state")}[name]
	}
	cfg := filepath.Join(h.cwd, "worklog.toml")
	if err := os.WriteFile(cfg, []byte(`[harness.claude]
kind = "claude"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
[machine.shirka]
rex = "shirka"
workspace_root = "`+work+`"
capabilities = ["nix", "playpen", "claude"]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	check := func(code int, want string) {
		t.Helper()
		var out, errb bytes.Buffer
		if got := run([]string{"preflight", "--config", cfg}, &out, &errb, h); got != code || out.String() != want {
			t.Errorf("code %d, stdout %q, stderr %q; want %d, %q", got, out.String(), errb.String(), code, want)
		}
	}
	const key = "the harness's sandbox_toolchain for machine shirka"
	check(0, "warning: machine shirka: harness claude: program "+wrapper+" is a script: what it runs must lie under "+key+", or the launch is refused\n")
	if err := exectest.WriteExecutable(wrapper, []byte("#!/opt/none/bash\nexit 0\n")); err != nil {
		t.Fatal(err)
	}
	check(1, "machine shirka: claude: harness claude: program "+wrapper+" is a script that runs /opt/none/bash, which the launch does not grant: name it in "+key+"\n")
}

// worklog preflight warns when another machine's harness is older or unreadable, stays quiet when equal or newer,
// and exits 0 in all cases.
func TestPreflightMachineHarnessVersion(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		thereScript string
		wantOut     string
	}{
		"older":      {"echo '2.1.318 (Claude Code)'\n", "warning: machine shirka: harness claude: version 2.1.318 is older than this machine's 2.1.358\n"},
		"equal":      {"echo '2.1.358 (Claude Code)'\n", ""},
		"newer":      {"echo '2.1.400 (Claude Code)'\n", ""},
		"unreadable": {"echo 'oops'\n", "warning: machine shirka: harness claude: its version could not be read:"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := testHost(t)
			hereBin, thereBin, work := t.TempDir(), t.TempDir(), t.TempDir()
			if err := exectest.WriteScript(filepath.Join(hereBin, "claude"), "echo '2.1.358 (Claude Code)'\n"); err != nil {
				t.Fatal(err)
			}
			if err := exectest.WriteScript(filepath.Join(hereBin, "mint"), "exit 0\n"); err != nil {
				t.Fatal(err)
			}
			if err := exectest.WriteScript(filepath.Join(thereBin, "claude"), c.thereScript); err != nil {
				t.Fatal(err)
			}
			rx := rextest.New(t)
			rx.Edit(func(s *rextest.State) { s.Home, s.Path = t.TempDir(), thereBin+":"+os.Getenv("PATH") })
			h.lookPath = func(name string) (string, error) {
				if name == "rex" {
					return rx.Bin, nil
				}
				return "", errors.New("not found")
			}
			h.environ = []string{"PATH=" + hereBin + ":" + os.Getenv("PATH")}
			cfg := filepath.Join(h.cwd, "worklog.toml")
			if err := os.WriteFile(cfg, []byte(`[harness.claude]
kind = "claude"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
[machine.shirka]
rex = "shirka"
workspace_root = "`+work+`"
capabilities = ["host", "claude"]
`), 0o644); err != nil {
				t.Fatal(err)
			}
			var out, errb bytes.Buffer
			code := run([]string{"preflight", "--config", cfg}, &out, &errb, h)
			if code != 0 || errb.Len() != 0 {
				t.Fatalf("code %d, stdout %q, stderr %q", code, out.String(), errb.String())
			}
			if c.wantOut == "" {
				if out.String() != "" {
					t.Errorf("got %q, want empty", out.String())
				}
				return
			}
			if !strings.HasPrefix(out.String(), c.wantOut) || strings.Count(out.String(), "\n") != 1 {
				t.Errorf("got %q, want one line starting %q", out.String(), c.wantOut)
			}
		})
	}
}
