package environment_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
)

// Each run goes to the environment its project names, and to the default one with none named. One
// whose environment was never made goes nowhere, and says so.
func TestSet(t *testing.T) {
	t.Parallel()
	other, box := &environmenttest.Fake{}, &environmenttest.Fake{}
	names := map[string]string{"o/boxed": "box", "o/far": "vm"}
	set := environment.Set{Default: other, ByName: map[string]environment.Environment{"box": box},
		Name: func(repo string) string { return names[repo] }}
	for _, repo := range []string{"o/boxed", "o/none"} {
		if _, err := set.Prepare(t.Context(), environment.Run{Checkout: environment.Checkout{Repo: repo, Name: "issue-1", Path: t.TempDir()}}); err != nil {
			t.Fatal(err)
		}
	}
	if len(box.Prepared()) != 1 || box.Prepared()[0].Repo != "o/boxed" || len(other.Prepared()) != 1 {
		t.Errorf("box prepared %+v, the default %+v", box.Prepared(), other.Prepared())
	}
	for _, c := range []struct {
		get  func(string) (environment.Environment, error)
		of   string
		want environment.Environment
	}{{set.For, "o/boxed", box}, {set.For, "o/none", other}, {set.Named, "box", box}, {set.Named, "", other}} {
		if e, err := c.get(c.of); err != nil || e != c.want {
			t.Errorf("%q: another environment, %v", c.of, err)
		}
	}

	far := environment.Checkout{Repo: "o/far", Name: "issue-1", Path: t.TempDir()}
	run := set.Collect(far)
	_, prepared := set.Prepare(t.Context(), environment.Run{Checkout: far})
	_, stored := run.Store(t.Context())
	_, branches := run.Branches(t.Context())
	_, file := run.File(t.Context(), environment.Report, 1)
	_, forRepo := set.For("o/far")
	_, named := set.Named("vm")
	for what, err := range map[string]error{"prepare": prepared, "store": stored, "branches": branches, "file": file,
		"fetch": run.Fetch(t.Context(), t.TempDir()), "for": forRepo, "named": named} {
		if !errors.Is(err, environment.ErrNone) {
			t.Errorf("%s of a run whose environment was never made: %v", what, err)
		}
	}
	if left := set.Remove(far); len(left) != 1 || !strings.Contains(left[0], `environment "vm"`) || len(other.Removed()) != 0 {
		t.Errorf("remove left %q; the default removed %+v", left, other.Removed())
	}
}

func TestLacks(t *testing.T) {
	t.Parallel()
	if got := (environment.Allows{}).Lacks([]string{environment.NeedNix}); len(got) != 1 {
		t.Errorf("lacks %q", got)
	}
	if got := environment.Host.Lacks(environment.Needs); len(got) != 0 {
		t.Errorf("the host lacks %q", got)
	}
}
