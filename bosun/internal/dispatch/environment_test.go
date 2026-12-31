package dispatch

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// boxed is ghCfg with each of repos in environment box.
func boxed(cfg config.Config, repos ...string) config.Config {
	for _, repo := range repos {
		p := cfg.Projects[repo]
		p.Environment = "box"
		cfg.Projects[repo] = p
	}
	return cfg
}

func fullEnv(id string) error {
	return errors.Join(worklog.ErrFull, errors.New(id+" at its cap (2/2)"))
}

// TestFullEnvironmentSaysOneLine: a full environment is one line a tick, whatever the issues and
// projects that wait on it, and no failure; its slot goes to a project with another environment.
func TestFullEnvironmentSaysOneLine(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	for _, n := range []int{1, 2, 3} {
		f.Add(ready("o/a", n))
	}
	f.Add(ready("o/b", 4))
	f.Add(ready("x/y", 5))
	n := &notes{failDisp: map[string]error{}}
	for _, id := range []string{"a-1", "a-2", "a-3", "b-4"} {
		n.failDisp[id] = fullEnv(id)
	}
	out, err := exec(t, n, f, nil, boxed(ghCfg(1, "o/a", "o/b", "x/y"), "o/a", "o/b"))
	if err != nil {
		t.Fatalf("a full environment is a failure: %v", err)
	}
	if strings.Count(out, "waits on its environment box") != 1 || !strings.Contains(out, "dispatched ^y-5 in x/y") {
		t.Errorf("out:\n%s", out)
	}
}

// TestFullEnvironmentIsTheOneNamed: a project may have runs in another environment than the one bosun is told of. The
// refusal says which is full: that one's projects wait, with the work refused alike, and those of the other go on.
func TestFullEnvironmentIsTheOneNamed(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/a", 1))
	f.Add(ready("o/a", 2))
	f.Add(ready("o/b", 3))
	f.Add(ready("x/y", 4))
	full := func(id string) error { return errors.New(id + ": " + vocab.EnvironmentAtCap("ship") + " (2/2): ^z-1") }
	n := &notes{failDisp: map[string]error{}}
	for _, id := range []string{"a-1", "a-2", "y-4"} {
		n.failDisp[id] = errors.Join(worklog.ErrFull, full(id))
	}
	cfg := boxed(ghCfg(4, "o/a", "o/b", "x/y"), "o/a", "o/b")
	p := cfg.Projects["x/y"]
	p.Environment = "ship"
	cfg.Projects["x/y"] = p
	out, err := exec(t, n, f, nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "waits on its environment ship") != 1 || strings.Contains(out, "waits on its environment box") || !strings.Contains(out, "dispatched ^b-3 in o/b") {
		t.Errorf("out:\n%s", out)
	}
	r := &run{Pass: Pass{Out: &strings.Builder{}}, cfg: cfg}
	r.waitsOnEnvironment("o/a", "o/a\ndeep", full("a-1"))
	if !r.environmentFull("o/a", "o/a\ndeep") || r.environmentFull("o/a", "o/a\nquick") || r.environmentFull("o/b", "o/b\ndeep") || !r.environmentFull("x/y", "x/y\nquick") {
		t.Errorf("full %v", r.full)
	}
}

// TestFullEnvironmentHoldsUnblock: an unblock waits likewise, with no record of it written, and
// the picks of the environment with it.
func TestFullEnvironmentHoldsUnblock(t *testing.T) {
	t.Parallel()
	n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}, failDisp: map[string]error{"r-5": fullEnv("r-5")}}
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
	f := trackertest.New(t)
	f.Add(ready("o/r", 7))
	out, err := unblockPass(t, n, rv, nil, f, 4)
	if err != nil || strings.Count(out, "waits on its environment") != 1 || len(n.parts) != 0 ||
		slices.ContainsFunc(n.log, func(l string) bool { return strings.Contains(l, "r-7") }) {
		t.Errorf("err %v, parts %v, log %q, out:\n%s", err, n.parts, n.log, out)
	}
}

// TestPreflightByEnvironment: a harness that fails its preflight in one environment holds that
// environment's projects alone.
func TestPreflightByEnvironment(t *testing.T) {
	t.Parallel()
	var out strings.Builder
	r := &run{Pass: Pass{Rituals: quotaRituals, Out: &out, Preflight: map[string][]string{worklog.PreflightKey("box", "agy"): {"harness agy: x"}}}}
	r.cfg = boxed(ghCfg(4, "o/a", "o/b"), "o/a")
	if !r.preflightHolds("o/a", tier, "", "") || r.preflightHolds("o/b", tier, "", "") {
		t.Error("the failing environment's project is not held, or another is")
	}
	if !strings.Contains(out.String(), "harness agy in environment box") {
		t.Errorf("out %q", out.String())
	}

	// So is the default playpen, for a project whose isolation alone puts its runs there.
	r.Preflight = map[string][]string{worklog.PreflightKey(vocab.DefaultPlaypen, "agy"): {"harness agy: x"}}
	p := r.cfg.Projects["o/b"]
	p.Environment = vocab.DefaultPlaypen
	r.cfg.Projects["o/b"] = p
	if r.preflightHolds("o/a", tier, "", "") || !r.preflightHolds("o/b", tier, "", "") {
		t.Error("the default playpen's project is not held, or another is")
	}

	// A run that may go to another machine is not: the worklog passes this one over.
	p.Elsewhere = true
	r.cfg.Projects["o/b"] = p
	for _, c := range []struct {
		m    vocab.Marker
		held bool
	}{{vocab.Marker{}, false}, {vocab.Marker{Ws: "/w", Machine: "shirka"}, false}, {vocab.Marker{Ws: "/w"}, true}} {
		if got := r.runPreflightHolds("o/b", tier, c.m); got != c.held {
			t.Errorf("%+v: held %v, want %v", c.m, got, c.held)
		}
	}
	if !r.preflightHolds("o/b", tier, "", "") {
		t.Error("a triage, which always works here, is not held")
	}

	// Nor is one that gets one of several environments here, which may be another than the failing one.
	p.Elsewhere, p.EnvironmentPerRun = false, true
	r.cfg.Projects["o/b"] = p
	if r.runPreflightHolds("o/b", tier, vocab.Marker{}) || r.runPreflightHolds("o/b", tier, vocab.Marker{Ws: "/w", Machine: "ash"}) {
		t.Error("a run is held for the failure of an environment that it may not use")
	}
}

func busyMachines(id string) error {
	return errors.Join(worklog.ErrBusy, errors.New(id+": mac is at its cap (1/1)"))
}

// TestBusyMachinesSayOneLine: a project whose machines are busy says so once a tick, and it is no
// failure. The issues that need what a busy one has wait together, none of them tried again, and one
// that needs less of a machine still starts.
func TestBusyMachinesSayOneLine(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/a", 1, "needs:macos"))
	f.Add(ready("o/a", 2, "Needs:macos"))
	f.Add(ready("o/a", 3, "needs:linux"))
	f.Add(ready("o/a", 4))
	n := &notes{failDisp: map[string]error{"a-1": busyMachines("a-1"), "a-2": busyMachines("a-2"), "a-3": busyMachines("a-3")}}
	cfg := ghCfg(1, "o/a")
	cfg.NeedsLabelPrefix = "needs:"
	out, err := exec(t, n, f, nil, cfg)
	if err != nil {
		t.Fatalf("busy machines are a failure: %v", err)
	}
	if strings.Count(out, "o/a waits on its machines: ") != 1 || !strings.Contains(out, "dispatched ^a-4 in o/a") ||
		slices.ContainsFunc(n.log, func(l string) bool { return strings.Contains(l, "a-2") }) {
		t.Errorf("log %q, out:\n%s", n.log, out)
	}
}

// TestBusyMachinesHoldTheirOwnKind: busy machines hold back the work they were refused to alone: not that
// of another tier, whose harnesses may be on another machine, nor any other when what is busy is the one
// machine that has a record's checkout.
func TestBusyMachinesHoldTheirOwnKind(t *testing.T) {
	t.Parallel()
	home := errors.Join(worklog.ErrHomeBusy, worklog.ErrBusy)
	for name, c := range map[string]struct {
		second string // a label of the second issue
		err    error
		starts bool
	}{
		"the same tier":          {"bug", busyMachines("a-1"), false},
		"another tier":           {"tier:architecture", busyMachines("a-1"), true},
		"the checkout's machine": {"bug", home, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(ready("o/a", 1))
			f.Add(ready("o/a", 2, c.second))
			n := &notes{failDisp: map[string]error{"a-1": c.err}}
			out, err := exec(t, n, f, nil, ghCfg(1, "o/a"))
			if err != nil || strings.Contains(out, "dispatched ^a-2 in o/a") != c.starts || strings.Count(out, "o/a waits on its machines: ") != 1 {
				t.Errorf("err %v, log %q, out:\n%s", err, n.log, out)
			}
		})
	}
}

// TestBusyMachinesHoldUnblock: an unblock waits for its one machine, with no record of it written, and
// gives its slot to the picks, which may go to another.
func TestBusyMachinesHoldUnblock(t *testing.T) {
	t.Parallel()
	n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}, failDisp: map[string]error{"r-5": busyMachines("r-5")}}
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
	f := trackertest.New(t)
	f.Add(ready("o/r", 7))
	out, err := unblockPass(t, n, rv, nil, f, 1)
	if err != nil || strings.Count(out, "waits on its machines") != 1 || !strings.Contains(out, "dispatched ^r-7 in o/r") {
		t.Errorf("err %v, log %q, out:\n%s", err, n.log, out)
	}
}
