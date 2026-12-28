// Package placement picks which machine of its project's pool a run goes to and how it is isolated
// there (ADR 0033): [Choose], pure, over the machines as they are now, and [None], why there is
// none and whether that is a wait. What is configured, what is running, which machines answer and what
// each lacks of what it declares are its caller's to find out.
package placement

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
)

// Machine is one of a project's pool, as it is now.
type Machine struct {
	Name         string   // its name in the configuration; "" is this machine when it has none
	Capabilities []string // what it declares, the isolations it offers among them
	Harnesses    []string // the harnesses a run may start on there
	// Only is, by the kind of environment, those of Harnesses that may start in one there; a kind with no
	// entry takes them all.
	Only    map[string][]string
	Max     int      // the most runs at once; 0 is no cap
	Running []string // the ids of the records whose runs hold a place there
	Answers bool     // whether it can be reached
	// Broken is why it takes no run for now, and Missing each of Capabilities and Harnesses that was
	// looked for and is not there, to why.
	Broken  string
	Missing map[string]string
}

// free is how many more runs m takes.
func (m Machine) free() int {
	if m.Max <= 0 {
		return math.MaxInt
	}
	return m.Max - len(m.Running)
}

// HarnessesIn is the harnesses a run may start on there, isolated as kind.
func (m Machine) HarnessesIn(kind string) []string {
	only, some := m.Only[kind]
	if !some {
		return m.Harnesses
	}
	return slices.DeleteFunc(slices.Clone(m.Harnesses), func(h string) bool { return !slices.Contains(only, h) })
}

func (m Machine) String() string {
	if m.Name == "" {
		return "this machine"
	}
	return m.Name
}

// Want is what a run asks of a machine.
type Want struct {
	Needs []string // its project's
	// Labels is what its issue's labels add to them.
	Labels []string
	// Isolations are the kinds of environment the project accepts, in its order of preference. None
	// leaves the kind to the run's harness, and only the machine is chosen.
	Isolations []string
	// Allows is what an environment of each of those kinds lets the run do.
	Allows map[string]environment.Allows
	// Harnesses is those the run may start on in each of those kinds, by "" with no Isolations. A kind
	// with no entry is not asked for one.
	Harnesses map[string][]string
}

// Choice is where a run goes: a machine's name, and a kind of environment, "" with no Isolations.
type Choice struct{ Machine, Isolation string }

// Fit is the isolation a run gets on m, whatever runs there: the first the project accepts that m
// offers and that gives the run its needs. unfit is why there is none, and "" when there is one.
//
// Only what the project itself needs moves a run from a boundary to the bare host: when an isolation
// with a boundary gives that, neither a label nor the lack of a harness does.
func (w Want) Fit(m Machine) (isolation, unfit string) {
	needs := slices.Clone(w.Needs)
	for _, need := range w.Labels {
		if !slices.Contains(needs, need) {
			needs = append(needs, need)
		}
	}
	if len(w.Isolations) == 0 {
		if lacks := environment.Lacks(needs, m.Capabilities, "", environment.Allows{}); len(lacks) > 0 {
			return "", fmt.Sprintf("%s lacks %s", m, strings.Join(lacks, ", "))
		}
		if !w.starts(m, "") {
			return "", fmt.Sprintf("%s has %s", m, noHarness)
		}
		return "", ""
	}
	var why []string
	bounded := false // an isolation with a boundary gives what the project needs
	for _, kind := range w.Isolations {
		if !slices.Contains(m.Capabilities, kind) {
			continue
		}
		lacks := environment.Lacks(needs, m.Capabilities, kind, w.Allows[kind])
		switch {
		case len(lacks) > 0:
			why = append(why, fmt.Sprintf("lacks %s in %s", strings.Join(lacks, ", "), kind))
		case !w.starts(m, kind):
			why = append(why, fmt.Sprintf("has %s in %s", noHarness, kind))
		case kind == environment.KindHost && bounded:
			why = append(why, "leaves its boundary for "+kind+" only when the project's own needs ask it")
		default:
			return kind, ""
		}
		bounded = bounded || kind != environment.KindHost &&
			len(environment.Lacks(w.Needs, m.Capabilities, kind, w.Allows[kind])) == 0
	}
	if why == nil {
		return "", fmt.Sprintf("%s does not offer %s", m, strings.Join(w.Isolations, " or "))
	}
	return "", fmt.Sprintf("%s %s", m, strings.Join(why, ", and "))
}

// fails is why a run that m would give isolation cannot go there for now, as m's preflight failed; "" when
// it can. A boundary that is not there is not left for another isolation: it was declared, and is to be
// repaired.
func (w Want) fails(m Machine, isolation string) string {
	if m.Broken != "" || len(m.Missing) == 0 {
		return m.Broken
	}
	without := func(names ...string) bool { // it can go there with none of names
		has := func(all []string) []string {
			return slices.DeleteFunc(slices.Clone(all), func(n string) bool { return slices.Contains(names, n) })
		}
		left := m
		left.Capabilities, left.Harnesses = has(m.Capabilities), has(m.Harnesses)
		kept, unfit := w.Fit(left)
		return unfit == "" && kept == isolation
	}
	missing := slices.Sorted(maps.Keys(m.Missing))
	if without(missing...) {
		return ""
	}
	alone := slices.DeleteFunc(slices.Clone(missing), func(name string) bool { return without(name) })
	if len(alone) == 0 {
		alone = missing // several harnesses, any of which would do
	}
	var why []string
	for _, name := range alone {
		why = append(why, name+": "+m.Missing[name])
	}
	return strings.Join(why, ", ")
}

const noHarness = "no harness the run may start on"

// starts reports whether m has a harness the run may start on, isolated as kind.
func (w Want) starts(m Machine, kind string) bool {
	may, asked := w.Harnesses[kind]
	return !asked || slices.ContainsFunc(may, func(h string) bool { return slices.Contains(m.HarnessesIn(kind), h) })
}

// None is why no machine of a pool can take a run now.
type None struct {
	// Unfit says of each machine that could never take it what it lacks, Full of each that could
	// which runs hold its places, Silent of each that could that it does not answer, and Failing of each
	// that could what its preflight found.
	Unfit, Full, Silent, Failing []string
}

// Waits reports whether some machine could take the run, once it has a place, answers or is
// repaired.
func (n *None) Waits() bool { return len(n.Full)+len(n.Silent)+len(n.Failing) > 0 }

func (n *None) Error() string {
	if n.Waits() {
		return strings.Join(slices.Concat(n.Full, n.Silent, n.Failing), "; ")
	}
	return "no machine of its pool can take it: " + strings.Join(n.Unfit, "; ")
}

// Choose picks the machine of pool that a run which wants w goes to. Of those that fit it, that
// answer, whose preflight does not fail for it and that are under their cap, it is the one with the most free slots, the first in the
// pool's order when several have as many; one with no cap is as free as can be. The error is a *None.
func Choose(pool []Machine, w Want) (Choice, error) {
	var none None
	var best Choice
	most := 0
	for _, m := range pool {
		isolation, unfit := w.Fit(m)
		switch {
		case unfit != "":
			none.Unfit = append(none.Unfit, unfit)
		case !m.Answers:
			none.Silent = append(none.Silent, fmt.Sprintf("%s does not answer", m))
		case w.fails(m, isolation) != "":
			none.Failing = append(none.Failing, fmt.Sprintf("%s fails its preflight: %s", m, w.fails(m, isolation)))
		case m.free() <= 0:
			none.Full = append(none.Full, fmt.Sprintf("%s is at its cap (%d/%d): ^%s", m, len(m.Running), m.Max, strings.Join(m.Running, ", ^")))
		case m.free() > most:
			best, most = Choice{Machine: m.Name, Isolation: isolation}, m.free()
		}
	}
	if most == 0 {
		return Choice{}, &none
	}
	return best, nil
}
