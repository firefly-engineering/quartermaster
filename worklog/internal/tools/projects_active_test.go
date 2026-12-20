package tools

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
)

func runActive(t *testing.T, d Deps, in string) ProjectsActiveOutput {
	t.Helper()
	var buf bytes.Buffer
	if err := RunVerb(t.Context(), All(d), "active", []byte(in), &buf); err != nil {
		t.Fatal(err)
	}
	var out ProjectsActiveOutput
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func readProjects(t *testing.T, d Deps) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir, dashboard.ProjectsFile))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Projects.md holds the config's projects, the caller's and every record's repo, all ticked; a
// second call writes nothing.
func TestProjectsActiveCreatesTheFileFromEverySource(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{
		"items/a.md": "---\nstate: TODO\nkind: issue\ntitle: A\nrepo: rec/only\n---\n",
		"items/b.md": "---\nstate: DONE\nkind: issue\ntitle: B\n---\n"}, true)
	d.Config.Projects.Repos = map[string]config.Project{"cfg/one": {}}
	out := runActive(t, d, `{"known":["bosun/wild","cfg/one"]}`)
	if !slices.Equal(out.Added, []string{"bosun/wild", "cfg/one", "rec/only"}) || len(out.Inactive) != 0 || !out.Committed {
		t.Fatalf("%+v", out)
	}
	if got := readProjects(t, d); !strings.HasPrefix(got, "---\nbosun/wild: true\ncfg/one: true\nrec/only: true\n---\n") {
		t.Errorf("Projects.md:\n%s", got)
	}
	again := runActive(t, d, `{"known":["bosun/wild"]}`)
	if len(again.Added) != 0 || again.Committed {
		t.Errorf("second call %+v", again)
	}
}

// The developer's choice survives, and a new project arrives ticked beside it.
func TestProjectsActiveReportsInactiveAndKeepsChoices(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{dashboard.ProjectsFile: "---\nacme/api: false\nacme/web: true\n---\nmine\n"}, true)
	out := runActive(t, d, `{"known":["acme/api","acme/web","acme/new"]}`)
	if !slices.Equal(out.Inactive, []string{"acme/api"}) || !slices.Equal(out.Added, []string{"acme/new"}) {
		t.Fatalf("%+v", out)
	}
	if got := readProjects(t, d); got != "---\nacme/api: false\nacme/web: true\nacme/new: true\n---\nmine\n" {
		t.Errorf("Projects.md:\n%s", got)
	}
}

// The read changes nothing when the file has it all, and says so as an empty list, not null.
func TestProjectsActiveWritesNothingWhenNothingIsMissing(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{dashboard.ProjectsFile: "---\na/b: false\n---\n"}, true)
	var buf bytes.Buffer
	if err := RunVerb(t.Context(), All(d), "active", []byte(`{"known":["a/b"]}`), &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `"added": []`) || !strings.Contains(buf.String(), `"a/b"`) {
		t.Errorf("output %s", buf.String())
	}
}

func TestProjectsActiveRefusesAFileThatIsNotProperties(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{dashboard.ProjectsFile: "---\n- x\n---\n"}, true)
	var buf bytes.Buffer
	if err := RunVerb(t.Context(), All(d), "active", []byte(`{"known":["a/b"]}`), &buf); err == nil {
		t.Error("no error")
	}
}
