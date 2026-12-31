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
	Only map[string][]string
	Max  int // the most runs at once; 0 is no cap
	// MaxBy is, by the kind of environment, the most runs at once in one of that kind, beside Max; a kind
	// with no entry, or 0, has no cap of its own.
	MaxBy   map[string]int
	Running []Run // those that hold a place there
	Answers bool  // whether it can be reached
	// Broken is why it takes no run for now, and Missing each of Capabilities and Harnesses that was
	// looked for and is not there, to why.
	Broken  string
	Missing map[string]string
}

// Run is a run that holds a place on a machine.
type Run struct {
	ID        string // its record's
	Isolation string // the kind of environment its agent works in; "" is not known, and counts under every kind's cap
}

// Capped reports whether a cap of m bears on a run isolated as isolation, "" for one that may be isolated
// in any way.
func (m Machine) Capped(isolation string) bool {
	for kind, most := range m.MaxBy {
		if most > 0 && (isolation == "" || isolation == kind) {
			return true
		}
	}
	return m.Max > 0
}

// Room is how many more runs isolated as isolation m takes, the lower of what Max and that kind's cap
// leave, and Max's alone for "". A run of no known isolation counts under each kind's, as it may hold a place
// of any: a needless wait costs less than one run too many. full says which of them is reached and by which runs, "" for none.
func (m Machine) Room(isolation string) (free int, full string) {
	free = math.MaxInt
	var reached []string
	for _, kind := range slices.Compact([]string{"", isolation}) {
		most, of := m.Max, ""
		if kind != "" {
			most, of = m.MaxBy[kind], " for "+kind
		}
		if most <= 0 {
			continue
		}
		var ids []string
		for _, r := range m.Running {
			if kind == "" || r.Isolation == "" || r.Isolation == kind {
				ids = append(ids, "^"+r.ID)
			}
		}
		free = min(free, most-len(ids))
		if len(ids) >= most {
			reached = append(reached, fmt.Sprintf("at its cap%s (%d/%d): %s", of, len(ids), most, strings.Join(ids, ", ")))
		}
	}
	if len(reached) > 0 {
		full = fmt.Sprintf("%s is %s", m, strings.Join(reached, ", and "))
	}
	return free, full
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

// Could is the isolations that some run could get on m, whatever runs there: Fit's, for any labels and harnesses beside
// what w needs. None but a need of the project's leaves a boundary for the bare host.
func (w Want) Could(m Machine) []string {
	var out []string
	bounded := false
	for _, kind := range w.Isolations {
		if !slices.Contains(m.Capabilities, kind) || kind == environment.KindHost && bounded ||
			len(environment.Lacks(w.Needs, m.Capabilities, kind, w.Allows[kind])) > 0 {
			continue
		}
		out = append(out, kind)
		bounded = bounded || kind != environment.KindHost
	}
	return out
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
// answer, whose preflight does not fail for it and that have room for it (Machine.Room), it is the one with the most free
// slots, the first in the pool's order when several have as many; one with no cap is as free as can be. A
// machine whose cap for the isolation the run gets there is reached is full for it: no cap gives a run another
// isolation. The error is a *None.
func Choose(pool []Machine, w Want) (Choice, error) {
	var none None
	var best Choice
	most := 0
	for _, m := range pool {
		isolation, unfit := w.Fit(m)
		free, full := m.Room(isolation)
		switch {
		case unfit != "":
			none.Unfit = append(none.Unfit, unfit)
		case !m.Answers:
			none.Silent = append(none.Silent, fmt.Sprintf("%s does not answer", m))
		case w.fails(m, isolation) != "":
			none.Failing = append(none.Failing, fmt.Sprintf("%s fails its preflight: %s", m, w.fails(m, isolation)))
		case full != "":
			none.Full = append(none.Full, full)
		case free > most:
			best, most = Choice{Machine: m.Name, Isolation: isolation}, free
		}
	}
	if most == 0 {
		return Choice{}, &none
	}
	return best, nil
}
