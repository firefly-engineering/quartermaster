package placement

import (
	"errors"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
)

func TestChoose(t *testing.T) {
	t.Parallel()
	allows := map[string]environment.Allows{"playpen": {}, "vm": {Nix: true}, "host": environment.Host}
	runs := func(ids []string) (out []Run) { // "x" is a run of no known isolation, "x vm" one in a vm
		for _, id := range ids {
			id, kind, _ := strings.Cut(id, " ")
			out = append(out, Run{ID: id, Isolation: kind})
		}
		return out
	}
	linux := func(name string, max int, running ...string) Machine {
		return Machine{Name: name, Capabilities: []string{"linux", "x86_64", "nix", "host"}, Max: max, Running: runs(running), Answers: true}
	}
	mac := func(name string, max int, running ...string) Machine {
		return Machine{Name: name, Capabilities: []string{"macos", "aarch64", "nix", "playpen", "host", "claude"}, Harnesses: []string{"claude"}, Max: max, Running: runs(running), Answers: true}
	}
	// tart offers a vm too, and caps each kind by itself.
	tart := func(name string, max int, by map[string]int, running ...string) Machine {
		m := mac(name, max, running...)
		m.Capabilities, m.MaxBy = append(m.Capabilities, "vm"), by
		return m
	}
	one := map[string]int{"vm": 1}
	silent := func(m Machine) Machine { m.Answers = false; return m }
	either := []string{"playpen", "host"}
	lacks := func(m Machine, missing ...string) Machine {
		m.Missing = map[string]string{}
		for _, name := range missing {
			m.Missing[name] = "not found"
		}
		return m
	}
	guests, boxes := []string{"vm", "playpen"}, []string{"playpen"}
	broken := func(m Machine) Machine { m.Broken = "no directory"; return m }
	for name, c := range map[string]struct {
		pool       []Machine
		needs      []string
		labels     []string
		isolations []string
		harnesses  map[string][]string
		want       Choice
		none       string // the error's text
		waits      bool
	}{
		"a need no machine has": {pool: []Machine{linux("a", 0), mac("m", 0)}, needs: []string{"agy", "nix"}, isolations: []string{"host"},
			none: "no machine of its pool can take it: a lacks agy in host; m lacks agy in host"},
		"needs no one machine has together": {pool: []Machine{linux("a", 0), mac("m", 0)}, needs: []string{"linux", "claude"}, isolations: either,
			none: "no machine of its pool can take it: a lacks claude in host; m lacks linux in playpen, and lacks linux in host"},
		"the freer of two":                     {pool: []Machine{linux("a", 3, "x", "y"), linux("b", 3, "z")}, isolations: either, want: Choice{"b", "host"}},
		"free slots, not fewer runs":           {pool: []Machine{linux("a", 1), linux("b", 9, "x", "y")}, isolations: either, want: Choice{"b", "host"}},
		"a tie goes by the pool's order":       {pool: []Machine{linux("b", 2, "x"), linux("a", 1)}, isolations: either, want: Choice{"b", "host"}},
		"no cap is freest":                     {pool: []Machine{linux("a", 50), linux("b", 0, "x")}, isolations: either, want: Choice{"b", "host"}},
		"a full one is passed over":            {pool: []Machine{linux("a", 1, "x"), linux("b", 9, "1", "2", "3", "4", "5", "6", "7", "8")}, isolations: either, want: Choice{"b", "host"}},
		"one over its cap is full":             {pool: []Machine{linux("a", 1, "x", "y")}, isolations: either, none: "a is at its cap (2/1): ^x, ^y", waits: true},
		"an unreachable one is passed over":    {pool: []Machine{silent(linux("a", 0)), linux("b", 1)}, isolations: either, want: Choice{"b", "host"}},
		"none reachable":                       {pool: []Machine{silent(linux("a", 0))}, isolations: either, none: "a does not answer", waits: true},
		"none free, and one that never could":  {pool: []Machine{mac("m", 0), silent(linux("a", 0)), linux("b", 1, "x")}, needs: []string{"linux"}, isolations: either, none: "b is at its cap (1/1): ^x; a does not answer", waits: true},
		"one that lacks a need is passed over": {pool: []Machine{lacks(linux("a", 0), "nix"), linux("b", 1)}, needs: []string{"nix"}, isolations: either, want: Choice{"b", "host"}},
		"a lack the run does not need":         {pool: []Machine{lacks(linux("a", 0), "nix"), linux("b", 1)}, isolations: either, want: Choice{"a", "host"}},
		"a broken one is passed over":          {pool: []Machine{broken(linux("a", 0)), linux("b", 1)}, isolations: either, want: Choice{"b", "host"}},
		"a boundary that is gone is not left for the host": {pool: []Machine{lacks(mac("m", 0), "playpen", "nix")}, isolations: either,
			none: "m fails its preflight: playpen: not found", waits: true},
		"every one failing": {pool: []Machine{lacks(linux("a", 0), "nix"), broken(linux("b", 0))}, needs: []string{"nix"}, isolations: either,
			none: "a fails its preflight: nix: not found; b fails its preflight: no directory", waits: true},
		"the harness the run may start on is gone": {pool: []Machine{lacks(mac("m", 0), "claude")}, isolations: either, harnesses: map[string][]string{"playpen": {"claude"}},
			none: "m fails its preflight: claude: not found", waits: true},
		"only playpen is never bare":             {pool: []Machine{linux("a", 0), mac("m", 1)}, isolations: []string{"playpen"}, want: Choice{"m", "playpen"}},
		"only playpen, where only host is":       {pool: []Machine{linux("a", 0)}, isolations: []string{"playpen"}, none: "no machine of its pool can take it: a does not offer playpen"},
		"only playpen, the one that has it full": {pool: []Machine{linux("a", 0), mac("m", 1, "x")}, isolations: []string{"playpen"}, none: "m is at its cap (1/1): ^x", waits: true},
		"the first isolation offered":            {pool: []Machine{mac("m", 0)}, isolations: either, want: Choice{"m", "playpen"}},
		"the project's order, not the machine's": {pool: []Machine{mac("m", 0)}, isolations: []string{"host", "playpen"}, want: Choice{"m", "host"}},
		"the first that gives the needs":         {pool: []Machine{mac("m", 0)}, needs: []string{"nix"}, isolations: either, want: Choice{"m", "host"}},
		"an accepted one that lacks a need":      {pool: []Machine{mac("m", 0)}, needs: []string{"nix"}, isolations: []string{"playpen"}, none: "no machine of its pool can take it: m lacks nix in playpen"},
		"a label does not leave the boundary": {pool: []Machine{mac("m", 0)}, labels: []string{"nix"}, isolations: either,
			none: "no machine of its pool can take it: m lacks nix in playpen, and leaves its boundary for host only when the project's own needs ask it"},
		"a label, where the project left it":     {pool: []Machine{mac("m", 0)}, needs: []string{"nix"}, labels: []string{"macos", "nix"}, isolations: either, want: Choice{"m", "host"}},
		"a label, to a machine with no boundary": {pool: []Machine{mac("m", 0), linux("a", 1)}, labels: []string{"linux"}, isolations: either, want: Choice{"a", "host"}},
		"a label, from the host to a boundary":   {pool: []Machine{mac("m", 0)}, labels: []string{"playpen"}, isolations: []string{"host", "playpen"}, want: Choice{"m", "playpen"}},
		"one with a harness of the run's": {pool: []Machine{mac("m", 0), {Name: "b", Capabilities: []string{"host"}, Harnesses: []string{"omp"}, Max: 1, Answers: true}},
			isolations: either, harnesses: map[string][]string{"playpen": {"agy"}, "host": {"omp"}}, want: Choice{"b", "host"}},
		"a harness for one isolation alone": {pool: []Machine{{Name: "b", Capabilities: []string{"host", "playpen"}, Harnesses: []string{"agy", "claude"}, Only: map[string][]string{"host": {"claude"}}, Answers: true}},
			isolations: []string{"host", "playpen"}, harnesses: map[string][]string{"playpen": {"agy"}, "host": {"agy"}}, want: Choice{"b", "playpen"}},
		"a kind at its cap": {pool: []Machine{tart("m", 0, one, "x vm", "y playpen")}, isolations: []string{"vm"},
			none: "m is at its cap for vm (1/1): ^x", waits: true},
		"a kind at its cap is not left for the next": {pool: []Machine{tart("m", 0, one, "x vm")}, isolations: guests,
			none: "m is at its cap for vm (1/1): ^x", waits: true},
		"nor for the host":                             {pool: []Machine{tart("m", 0, one, "x vm")}, isolations: []string{"vm", "host"}, none: "m is at its cap for vm (1/1): ^x", waits: true},
		"another kind has room":                        {pool: []Machine{tart("m", 0, one, "x vm", "y vm")}, isolations: boxes, want: Choice{"m", "playpen"}},
		"other kinds take no place of one":             {pool: []Machine{tart("m", 3, one, "x playpen", "y host")}, isolations: guests, want: Choice{"m", "vm"}},
		"a run of no known kind takes a place of each": {pool: []Machine{tart("m", 0, one, "x")}, isolations: guests, none: "m is at its cap for vm (1/1): ^x", waits: true},
		"and none of a kind with no cap":               {pool: []Machine{tart("m", 0, one, "x")}, isolations: boxes, want: Choice{"m", "playpen"}},
		"a kind at its cap, elsewhere":                 {pool: []Machine{tart("m", 0, one, "x vm"), tart("n", 9, one, "y playpen")}, isolations: guests, want: Choice{"n", "vm"}},
		"the total is reached first":                   {pool: []Machine{tart("m", 2, one, "x playpen", "y playpen")}, isolations: guests, none: "m is at its cap (2/2): ^x, ^y", waits: true},
		"the total and the kind's are reached":         {pool: []Machine{tart("m", 2, one, "x vm", "y playpen")}, isolations: guests, none: "m is at its cap (2/2): ^x, ^y, and at its cap for vm (1/1): ^x", waits: true},
		"free slots are the lower of the two":          {pool: []Machine{tart("m", 9, one), tart("n", 3, nil)}, isolations: guests, want: Choice{"n", "vm"}},
		"free slots of the run's kind alone":           {pool: []Machine{tart("n", 3, nil), tart("m", 9, one, "x vm")}, isolations: boxes, want: Choice{"m", "playpen"}},
		"a kind's cap of 0 is none":                    {pool: []Machine{tart("m", 0, map[string]int{"vm": 0}, "x vm")}, isolations: guests, want: Choice{"m", "vm"}},
		"the harness says how, whatever is full":       {pool: []Machine{tart("m", 0, one, "x vm")}, want: Choice{Machine: "m"}},
		"no harness of the run's": {pool: []Machine{mac("m", 0)}, isolations: either, harnesses: map[string][]string{"playpen": {"agy"}, "host": {"claude"}},
			none: "no machine of its pool can take it: m has no harness the run may start on in playpen, and leaves its boundary for host only when the project's own needs ask it"},
		"no harness, which says how":          {pool: []Machine{mac("m", 0)}, harnesses: map[string][]string{"": {"omp"}}, none: "no machine of its pool can take it: m has no harness the run may start on"},
		"the harness says how":                {pool: []Machine{linux("a", 0), mac("m", 0)}, needs: []string{"macos"}, want: Choice{Machine: "m"}},
		"the harness says how, a need lacked": {pool: []Machine{linux("", 0)}, needs: []string{"macos"}, none: "no machine of its pool can take it: this machine lacks macos"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := Choose(c.pool, Want{Needs: c.needs, Labels: c.labels, Harnesses: c.harnesses, Isolations: c.isolations, Allows: allows})
			if c.none == "" {
				if err != nil || got != c.want {
					t.Errorf("chose %+v, %v, want %+v", got, err, c.want)
				}
				return
			}
			none := (*None)(nil)
			if !errors.As(err, &none) || err.Error() != c.none || none.Waits() != c.waits || got != (Choice{}) {
				t.Errorf("chose %+v, err %v\nwant err %s, waits %v", got, err, c.none, c.waits)
			}
		})
	}
}
