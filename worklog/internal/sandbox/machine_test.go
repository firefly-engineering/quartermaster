package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
)

// Prepare runs every program on its machine, by name or by the path it was given, and writes the
// run's directory and the closure cache there: this disk has neither.
func TestPrepareOnMachine(t *testing.T) {
	t.Parallel()
	const store = "/nix/store/aaa-shell-env"
	tools := vcsBin(t, filepath.Join(t.TempDir(), "bin"), "git")
	answer := func(answers map[string]string) machinetest.Program {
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
	m := machinetest.New(map[string]machinetest.Program{
		"git": answer(map[string]string{"rev-parse": "c0ffee\n", "show c0ffee:flake.nix": "{}", "show c0ffee:flake.lock": "lock"}),
		"jj":  answer(map[string]string{"user.name": "Dev\n", "user.email": "dev@example.com\n"}),
		"/opt/nix": answer(map[string]string{
			"--out-link": store + "\n", "path-info": store + "\n",
			"print-dev-env": `{"variables":{"PATH":{"value":"` + tools + `"}}}`,
		}),
		"/opt/playpen": answer(map[string]string{"check --policy": ""}),
	})
	dir := filepath.Join(t.TempDir(), "state")
	p := Playpen{Exe: "/opt/playpen", Nix: "/opt/nix", Host: hosttools.Tools{}, prepareOn: m, Dir: dir, Agents: t.TempDir(), System: "aarch64-darwin"}
	m.Mkdir(dir) // where nix runs
	project := t.TempDir()
	m.Mkdir(project)
	r := Run{Repo: "o/r", Project: project, Checkout: "/ws/o/r/issue-1", Name: "issue-1", Program: "/opt/claude", Account: config.Account{ModelMinter: []string{"/mint"}, GitHubMinter: []string{"/mint"}}}
	argv, err := p.Prepare(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(RunDir(dir, r.Repo, r.Name), "policy.yaml")
	if len(argv) < 4 || argv[0] != "/opt/playpen" || argv[3] != policy {
		t.Errorf("launch %q", argv)
	}
	for _, name := range []string{"policy.yaml", "jj.toml", "gitconfig"} {
		if b, perm, ok := m.File(filepath.Join(filepath.Dir(policy), name)); !ok || len(b) == 0 || perm != 0o444 {
			t.Errorf("%s: %v, %d bytes, %v", name, ok, len(b), perm)
		}
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("written on this disk: %v", err)
	}
	// Again, the closure comes from the cache there.
	before := len(m.Ran())
	if _, err := p.Prepare(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	for _, c := range m.Ran()[before:] {
		if c.Program == "/opt/nix" && c.Args[0] != "build" {
			t.Errorf("not from the cache: nix %q", c.Args)
		}
	}
}
