package environment_test

import (
	"cmp"
	"context"
	"errors"
	"slices"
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
		Name: func(repo, _ string) string { return names[repo] }}
	for _, repo := range []string{"o/boxed", "o/none"} {
		if left := set.Remove(environment.Placed{Checkout: environment.Checkout{Repo: repo, Name: "issue-1", Path: t.TempDir()}}); len(left) != 0 {
			t.Fatal(left)
		}
	}
	if len(box.Removed()) != 1 || box.Removed()[0].Repo != "o/boxed" || len(other.Removed()) != 1 {
		t.Errorf("box removed %+v, the default %+v", box.Removed(), other.Removed())
	}
	of := func(get func(environment.Placed) (environment.Environment, error)) func(string) (environment.Environment, error) {
		return func(repo string) (environment.Environment, error) {
			return get(environment.Placed{Checkout: environment.Checkout{Repo: repo}})
		}
	}
	for _, c := range []struct {
		get  func(string) (environment.Environment, error)
		of   string
		want environment.Environment
	}{{of(set.For), "o/boxed", box}, {of(set.For), "o/none", other}, {set.Named, "box", box}, {set.Named, "", other}} {
		if e, err := c.get(c.of); err != nil || e != c.want {
			t.Errorf("%q: another environment, %v", c.of, err)
		}
	}

	far := environment.Placed{Checkout: environment.Checkout{Repo: "o/far", Name: "issue-1", Path: t.TempDir()}}
	run := set.Collect(far)
	_, stored := run.Store(t.Context())
	_, branches := run.Branches(t.Context())
	_, file := run.File(t.Context(), environment.Report, 1)
	_, forRepo := set.For(environment.Placed{Checkout: environment.Checkout{Repo: "o/far"}})
	_, named := set.Named("vm")
	for what, err := range map[string]error{"store": stored, "branches": branches, "file": file,
		"fetch": run.Fetch(t.Context(), t.TempDir()), "for": forRepo, "named": named, "missing": set.Missing(far)} {
		if !errors.Is(err, environment.ErrNone) {
			t.Errorf("%s of a run whose environment was never made: %v", what, err)
		}
	}
	if err := set.Missing(environment.Placed{Checkout: environment.Checkout{Repo: "o/boxed"}}); err != nil {
		t.Errorf("a run whose environment is there: %v", err)
	}
	if left := set.Remove(far); len(left) != 1 || !strings.Contains(left[0], `environment "vm"`) || len(other.Removed()) != 1 {
		t.Errorf("remove left %q; the default removed %+v", left, other.Removed())
	}
}

// A run is reviewed in the environment its own is reviewed in, whatever else its own does: only its
// recommendations are read there, and a finished run is removed from both, once when they are one.
func TestSetReviewer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, env string // the environment the project names
		apart     bool   // whether its reviewer is in the default one
	}{{"apart", "far", true}, {"the same", "box", false}, {"by default", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fakes := map[string]*environmenttest.Fake{"": environmenttest.New(t), "box": environmenttest.New(t), "far": environmenttest.New(t)}
			set := environment.Set{Default: fakes[""], ByName: map[string]environment.Environment{"box": fakes["box"], "far": fakes["far"]},
				Name: func(string, string) string { return tc.env },
				Reviews: func(name string) string {
					if name == "far" {
						return ""
					}
					return name
				}}
			own, reviewer := fakes[tc.env], fakes[tc.env]
			if tc.apart {
				reviewer = fakes[""]
			}
			if e, err := set.Reviewer(environment.Placed{Checkout: environment.Checkout{Repo: "o/r"}}); err != nil || e != environment.Environment(reviewer) {
				t.Errorf("reviewed in another environment, %v", err)
			}

			c := environment.Placed{Checkout: environment.Checkout{Repo: "o/r", Name: "issue-1", Path: "/ws/o/r/issue-1"}}
			hold := func(f *environmenttest.Fake, by string) {
				f.Hold(c.Checkout, environmenttest.Work{Store: environment.Own, Branches: []string{by}, Files: map[environment.File][]byte{
					environment.Report: []byte(by), environment.Recommendations: []byte(by)}})
			}
			hold(reviewer, "reviewer")
			hold(own, "own") // over the reviewer's when they are one
			want := "reviewer"
			if !tc.apart {
				want = "own"
			}
			run := set.Collect(c)
			if b, err := run.File(t.Context(), environment.Recommendations, 9); err != nil || string(b) != want {
				t.Errorf("recommendations %q, %v, want the %s's", b, err, want)
			}
			if b, err := run.File(t.Context(), environment.Report, 9); err != nil || string(b) != "own" {
				t.Errorf("report %q, %v", b, err)
			}
			if b, err := run.Branches(t.Context()); err != nil || len(b) != 1 || b[0] != "own" {
				t.Errorf("branches %q, %v", b, err)
			}

			own.Leave("own")
			lines := 1
			if tc.apart {
				reviewer.Leave("reviewer's")
				lines = 2
			}
			if left := set.Remove(c); len(left) != lines || len(own.Removed()) != 1 || len(reviewer.Removed()) != 1 {
				t.Errorf("left %q; removed %+v from its own, %+v from its reviewer's", left, own.Removed(), reviewer.Removed())
			}
		})
	}
}

// A run whose own environment was never made keeps that from its implementer's side alone: what its
// reviewer left is read and removed where it was reviewed.
func TestSetReviewerOfNoEnvironment(t *testing.T) {
	t.Parallel()
	box := environmenttest.New(t)
	set := environment.Set{Default: box, Name: func(string, string) string { return "vm" }, Reviews: func(string) string { return "" }}
	c := environment.Placed{Checkout: environment.Checkout{Repo: "o/far", Name: "issue-1", Path: "/ws/o/far/issue-1"}}
	box.Hold(c.Checkout, environmenttest.Work{Files: map[environment.File][]byte{environment.Report: {}, environment.Recommendations: {}}})
	run := set.Collect(c)
	if _, err := run.File(t.Context(), environment.Recommendations, 1); err != nil {
		t.Errorf("recommendations: %v", err)
	}
	if _, err := run.File(t.Context(), environment.Report, 1); !errors.Is(err, environment.ErrNone) {
		t.Errorf("report: %v", err)
	}
	if _, err := run.Store(t.Context()); !errors.Is(err, environment.ErrNone) { // so its checkout stays
		t.Errorf("store: %v", err)
	}
	if left := set.Remove(c); len(left) != 1 || !strings.Contains(left[0], `environment "vm"`) || len(box.Removed()) != 1 {
		t.Errorf("left %q, removed %+v", left, box.Removed())
	}
}

// What a run lacks is asked of its machine and its environment at once.
func TestLacks(t *testing.T) {
	t.Parallel()
	mac := []string{environment.MacOS, environment.NeedNix, environment.KindPlaypen, environment.KindHost, "claude"}
	boxed := environment.Allows{}
	for name, c := range map[string]struct {
		needs  []string
		kind   string
		allows environment.Allows
		want   []string
	}{
		"nothing needed":               {nil, environment.KindPlaypen, boxed, nil},
		"nix, which the boundary bars": {[]string{"nix", "macos"}, environment.KindPlaypen, boxed, []string{"nix"}},
		"nix on the host":              {[]string{"nix", "macos", "claude"}, environment.KindHost, environment.Host, nil},
		"what the machine has not":     {[]string{"linux", "nix", "agy"}, environment.KindHost, environment.Host, []string{"linux", "agy"}},
		"another isolation":            {[]string{"playpen"}, environment.KindHost, environment.Host, []string{"playpen"}},
		"the isolation it is":          {[]string{"playpen"}, environment.KindPlaypen, boxed, nil},
		"no environment known yet":     {[]string{"nix", "playpen", "vm"}, "", boxed, []string{"vm"}},
	} {
		if got := environment.Lacks(c.needs, mac, c.kind, c.allows); !slices.Equal(got, c.want) {
			t.Errorf("%s: lacks %q, want %q", name, got, c.want)
		}
	}
}

// A claimed run is collected and removed where it was claimed, whatever its project names since. One
// claimed in no named environment goes to the default one, once.
func TestSetClaimed(t *testing.T) {
	t.Parallel()
	for claimed, want := range map[string]string{"box": "box", environment.BySandbox: "", environment.None: "", "": "far"} {
		fakes := map[string]*environmenttest.Fake{"": environmenttest.New(t), "box": environmenttest.New(t), "far": environmenttest.New(t)}
		set := environment.Set{Default: fakes[""], ByName: map[string]environment.Environment{"box": fakes["box"], "far": fakes["far"]},
			Name: func(_, claimed string) string { return cmp.Or(claimed, "far") }}
		c := environment.Placed{Checkout: environment.Checkout{Repo: "o/r", Name: "issue-1", Path: "/ws/o/r/issue-1"}, Claimed: claimed}
		fakes[want].Hold(c.Checkout, environmenttest.Work{Store: environment.Own})
		if s, err := set.Collect(c).Store(t.Context()); err != nil || s != environment.Own {
			t.Errorf("claimed in %q: store %v, %v", claimed, s, err)
		}
		set.Remove(c)
		for name, f := range fakes {
			if n := len(f.Removed()); n != map[bool]int{true: 1}[name == want] {
				t.Errorf("claimed in %q: removed %d times from %q", claimed, n, name)
			}
		}
	}
	set := environment.Set{Default: environmenttest.New(t), Name: func(_, claimed string) string { return claimed }}
	if _, err := set.Collect(environment.Placed{Claimed: "gone"}).Store(t.Context()); !errors.Is(err, environment.ErrNone) {
		t.Errorf("claimed in one no longer there: %v", err)
	}
}

// A run on another machine is in the environment there that it was claimed in: its bare host for one
// claimed in none, the default playpen there for one claimed in a playpen with no name, and none for a name
// or a machine the configuration no longer has, which are told apart.
func TestSetClaimedElsewhere(t *testing.T) {
	t.Parallel()
	for claimed, want := range map[string]string{"": "host", environment.None: "host", environment.BySandbox: "playpen", "box": "box", "gone": ""} {
		there := map[string]*environmenttest.Fake{"host": environmenttest.New(t), "playpen": environmenttest.New(t), "box": environmenttest.New(t)}
		here := environmenttest.New(t)
		set := environment.Set{Default: here, Away: func(m string) bool { return m == "shirka" },
			Elsewhere: map[string]environment.There{"shirka": {Host: there["host"], Playpen: there["playpen"], ByName: map[string]environment.Environment{"box": there["box"]}}}}
		c := environment.Placed{Checkout: environment.Checkout{Repo: "o/r", Name: "issue-1", Path: "/ws/o/r/issue-1"}, Claimed: claimed, Machine: "shirka"}
		e, err := set.For(c)
		if want == "" {
			_, machine := errors.AsType[environment.NoMachineError](err)
			if !errors.Is(err, environment.ErrNone) || machine || !errors.Is(set.Missing(c), environment.ErrNone) {
				t.Errorf("claimed in %q: %v, %v", claimed, e, err)
			}
			if left := set.Remove(c); len(left) == 0 || len(there["playpen"].Removed()) != 0 {
				t.Errorf("claimed in %q: left %q, removed %v by the default playpen", claimed, left, there["playpen"].Removed())
			}
			c.Machine = "ash"
			set.Away = func(string) bool { return true }
			if _, ok := errors.AsType[environment.NoMachineError](set.Missing(c)); !ok {
				t.Errorf("on a machine that is gone: %v", set.Missing(c))
			}
			continue
		}
		if err != nil || e != environment.Environment(there[want]) {
			t.Errorf("claimed in %q: %v, not the %s", claimed, err, want)
		}
	}
}

// sweeper is an environment that looks through what through names, and fails.
type sweeper struct {
	*environmenttest.Fake
	through string
	swept   *[]string
}

func (s sweeper) Sweeps() string { return s.through }

func (s sweeper) Sweep(context.Context, func() ([]environment.Checkout, error)) ([]string, error) {
	*s.swept = append(*s.swept, s.through)
	return []string{"one of " + s.through}, errors.New("busy")
}

// Environments that share what they sweep are swept once, even when that fails, and any other by itself.
func TestSetSweepsWhatIsSharedOnce(t *testing.T) {
	t.Parallel()
	var swept []string
	of := func(through string) environment.Environment { return sweeper{environmenttest.New(t), through, &swept} }
	set := environment.Set{Default: environmenttest.New(t), ByName: map[string]environment.Environment{
		"a": of("/state"), "b": of("/state"), "c": of("/other"), "playpen": environmenttest.New(t)}}
	said := set.Sweep(t.Context(), nil)
	if !slices.Equal(swept, []string{"/state", "/other"}) || len(said) != 4 {
		t.Errorf("swept %q, said %q", swept, said)
	}
}
