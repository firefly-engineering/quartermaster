package dispatch

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// kind is what a candidate asks of the pass.
type kind int

const (
	// implement starts a fresh dispatch of the issue's work, or of a batch's.
	implement kind = iota
	// triage starts a session dispatch of a short agent that sets the issue's `repo:` label.
	triage
)

// candidate is an issue the pass may dispatch.
type candidate struct {
	kind      kind
	repo      string        // the project it is dispatched in: its section, its cap, its weight
	issue     tracker.Issue // a batch's: the best ranked of its group
	demoted   bool          // an issue it starts has failed implement picks repeatedly in backoff
	objective bool          // an unsettled objective of today's note names it
	inProfile bool          // its project is in the profile in force
	weight    int           // its project's weight
	tier      string        // its record's, or its batch's, "" for none; a triage's is not set
	run       func(ctx context.Context) error
	members   []tracker.Issue // a batch's issues; none for one issue's candidate
}

// starts are the issues c starts.
func (c candidate) starts() []tracker.Issue {
	if len(c.members) > 0 {
		return c.members
	}
	return []tracker.Issue{c.issue}
}

// names is starts, by their refs.
func (c candidate) names() []string {
	var names []string
	for _, is := range c.starts() {
		names = append(names, is.Ref.String())
	}
	return names
}

// noPriority sorts after the lowest real priority: Linear's priority 0 means none.
const noPriority = 5

// priority is the issue's tracker priority as a sort key, lower first: Linear's 1 (urgent) to 4
// (low), then no priority, which Linear says as 0 and GitHub, having none, always.
func priority(is tracker.Issue) int {
	if is.Priority < 1 {
		return noPriority
	}
	return is.Priority
}

// rank orders cs in place, first pick first:
//
//  1. an issue an unsettled objective of today's note names;
//  2. untried candidates and first retries before due retries that have failed repeatedly
//     (two or more consecutive implement pick failures);
//  3. an issue of a project in the profile in force, if one is;
//  4. tracker priority: Linear's urgent, high, medium, low, then none (GitHub's always);
//  5. the project's weight, higher first;
//  6. a stable tiebreak: the project's repo, then the issue's ref (repo, workspace, site, team), then
//     its number (a beadwork task: its id), lowest first.
//
// A beadwork task's priority P0 to P4 has been mapped onto the same scale by its tracker
// (P0 urgent, P1 high, P2 medium, P3 and P4 low), so a project's private and shared work rank
// together.
//
// A batch is ranked as the best of its group (ADR 0023).
func rank(cs []candidate) { slices.SortStableFunc(cs, byRank) }

// byRank compares two candidates in rank's order.
func byRank(a, b candidate) int {
	return cmp.Or(
		trueFirst(a.objective, b.objective),
		trueFirst(!a.demoted, !b.demoted),
		trueFirst(a.inProfile, b.inProfile),
		cmp.Compare(priority(a.issue), priority(b.issue)),
		cmp.Compare(b.weight, a.weight),
		strings.Compare(a.repo, b.repo),
		strings.Compare(a.issue.Ref.Repo, b.issue.Ref.Repo),
		strings.Compare(a.issue.Ref.Workspace, b.issue.Ref.Workspace),
		strings.Compare(a.issue.Ref.Site, b.issue.Ref.Site),
		strings.Compare(a.issue.Ref.Team, b.issue.Ref.Team),
		cmp.Compare(a.issue.Ref.N, b.issue.Ref.N),
		strings.Compare(a.issue.Ref.Task, b.issue.Ref.Task),
	)
}

// trueFirst compares two flags, a set one before an unset one.
func trueFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	}
	return 1
}

// slots is how many more dispatches the caps allow.
type slots struct {
	global  int
	project map[string]int // by repo: what is left of its own cap
}

// take takes the slots of c, reporting false, with none taken, when a cap is full. An implement
// candidate takes a slot of the global cap and one of its project's; a triage candidate, which
// holds no fresh workspace, only one of the global cap.
func (s *slots) take(c candidate) bool {
	if s.global <= 0 || c.kind == implement && s.project[c.repo] <= 0 {
		return false
	}
	s.add(c, -1)
	return true
}

// giveBack returns the slots take took for c.
func (s *slots) giveBack(c candidate) { s.add(c, 1) }

func (s *slots) add(c candidate, n int) {
	s.global += n
	if c.kind == implement {
		s.project[c.repo] += n
	}
}

// mentions reports whether text names issue is: by its ref (`o/r#7`, `acme/ENG-12`), by its URL,
// or, for a Linear issue or a Jira ticket, by its bare key (`ENG-12`), or, for a beadwork task, by its bare
// id (`bw-a1b2`) or its `beadwork:` link. A name counts only as a whole word:
// `o/r#7` is not in `o/r#70`, nor `ENG-1` in `ENG-12`.
func mentions(text string, is tracker.Issue) bool {
	names := []string{is.Ref.String()}
	if is.URL != "" {
		names = append(names, is.URL)
	}
	if key := is.Ref.Key(); key != "" {
		names = append(names, key, is.Ref.URL())
	} else if is.Ref.Beadwork() {
		names = append(names, is.Ref.Task)
	} else {
		names = append(names, "https://github.com/"+is.Ref.Repo+"/issues/"+strconv.Itoa(is.Ref.N))
	}
	return slices.ContainsFunc(names, func(name string) bool { return hasWord(text, name) })
}

// hasWord reports whether text holds name with no name character, a letter, digit, `-` or `_`,
// right before or after it. A `.` and a digit after it continue the name too, so `bw-a1b2` is
// not in its child `bw-a1b2.1`.
func hasWord(text, name string) bool {
	for from := 0; ; {
		i := strings.Index(text[from:], name)
		if i < 0 {
			return false
		}
		i += from
		end := i + len(name)
		if (i == 0 || !wordRune(lastRune(text[:i]))) && (end == len(text) || !wordRune(firstRune(text[end:])) && !childSuffix(text[end:])) {
			return true
		}
		from = i + 1
	}
}

func wordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' }

func firstRune(s string) rune {
	for _, r := range s {
		return r
	}
	return 0
}

func lastRune(s string) rune {
	var last rune
	for _, r := range s {
		last = r
	}
	return last
}

// childSuffix reports whether s starts with `.` and a digit: the `.1` of a child task's id.
func childSuffix(s string) bool {
	return len(s) > 1 && s[0] == '.' && s[1] >= '0' && s[1] <= '9'
}
