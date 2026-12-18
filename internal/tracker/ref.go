package tracker

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// The ref forms, as an error names them.
const (
	githubForm   = "owner/repo#N"
	linearForm   = "<workspace>/<TEAM>-<N>"
	beadworkForm = "beadwork:owner/repo/<task>"
)

// beadworkScheme starts a beadwork ref's URL: `beadwork:owner/repo/bw-a1b2` (ADR 0017).
const beadworkScheme = "beadwork:"

// ParseRef reads `owner/repo#N`, `<workspace>/<TEAM>-<N>` or `beadwork:owner/repo/<task>`. A bare `#N` is read in project,
// the `owner/repo` in scope; project "" puts none in scope. A bare `ENG-412` is refused, naming
// the full Linear form.
//
// A GitHub owner and repo are letters, digits, `-`, `_` and `.`. A Linear workspace is its URL
// key: lowercase letters, digits and `-`. A team key is uppercase letters and digits starting
// with a letter. The number is a positive decimal with no sign or leading zero. A beadwork task
// id is a prefix, `-` and a suffix (see ValidTask).
func ParseRef(s, project string) (Ref, error) {
	if rest, ok := strings.CutPrefix(s, beadworkScheme); ok {
		if r, ok := beadworkRef(rest); ok {
			return r, nil
		}
		return Ref{}, fmt.Errorf("ref %q: want %s", s, beadworkForm)
	}
	if repo, num, ok := strings.Cut(s, "#"); ok {
		if repo == "" {
			if project == "" {
				return Ref{}, fmt.Errorf("ref %q: no project in scope, want %s", s, githubForm)
			}
			repo = project
		}
		n, ok := number(num)
		if !ok || !ValidRepo(repo) {
			return Ref{}, fmt.Errorf("ref %q: want %s, %s or %s", s, githubForm, linearForm, beadworkForm)
		}
		return Ref{Repo: repo, N: n}, nil
	}
	if workspace, key, ok := strings.Cut(s, "/"); ok {
		if r, ok := linearRef(workspace, key); ok {
			return r, nil
		}
	} else if _, ok := linearKey(s); ok {
		return Ref{}, fmt.Errorf("ref %q: a Linear ref needs its workspace, want %s, such as acme/%s", s, linearForm, s)
	}
	return Ref{}, fmt.Errorf("ref %q: want %s, %s or %s", s, githubForm, linearForm, beadworkForm)
}

// ParseTeam reads a Linear team as `<workspace>/<TEAM>`, such as acme/ENG, with the workspace
// and team key forms ParseRef accepts. It is the project form Tracker.Ready takes on Linear.
func ParseTeam(s string) (workspace, team string, err error) {
	w, t, ok := strings.Cut(s, "/")
	if !ok || !validWorkspace(w) || !validTeam(t) {
		return "", "", fmt.Errorf("team %q: want <workspace>/<TEAM>, such as acme/ENG", s)
	}
	return w, t, nil
}

// RefFromURL reads the ref a tracker URL names: `https://github.com/<owner>/<repo>/issues/<N>`
// (or `/pull/<N>`), `https://linear.app/<workspace>/issue/<TEAM>-<N>`, which may carry a
// trailing slug segment, or `beadwork:<owner>/<repo>/<task>`. ok is false for any other URL.
func RefFromURL(raw string) (ref Ref, ok bool) {
	if rest, ok := strings.CutPrefix(raw, beadworkScheme); ok {
		return beadworkRef(rest)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return Ref{}, false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	switch u.Host {
	case "github.com":
		if len(parts) != 4 || parts[2] != "issues" && parts[2] != "pull" {
			return Ref{}, false
		}
		n, ok := number(parts[3])
		if repo := parts[0] + "/" + parts[1]; ok && ValidRepo(repo) {
			return Ref{Repo: repo, N: n}, true
		}
	case "linear.app":
		if len(parts) != 3 && len(parts) != 4 || parts[1] != "issue" || len(parts) == 4 && parts[3] == "" {
			return Ref{}, false
		}
		return linearRef(parts[0], parts[2])
	}
	return Ref{}, false
}

// URL is the ref's issue page: on GitHub, which redirects to a PR's; on Linear, without a slug;
// on beadwork, which has no page, its `beadwork:owner/repo/<task>` link.
func (r Ref) URL() string {
	if r.Beadwork() {
		return beadworkScheme + r.Repo + "/" + r.Task
	}
	if r.Linear() {
		return "https://linear.app/" + r.Workspace + "/issue/" + r.Team + "-" + strconv.Itoa(r.N)
	}
	return "https://github.com/" + r.Repo + "/issues/" + strconv.Itoa(r.N)
}

// Valid reports whether r is a well-formed ref of one form.
func (r Ref) Valid() bool {
	switch {
	case r.Beadwork():
		return r.Workspace == "" && r.Team == "" && r.N == 0 && ValidRepo(r.Repo) && ValidTask(r.Task)
	case r.Linear():
		return r.Repo == "" && validWorkspace(r.Workspace) && validTeam(r.Team) && r.N >= 1
	}
	return r.Team == "" && ValidRepo(r.Repo) && r.N >= 1
}

// ValidTask reports whether s is a beadwork task id as beadwork generates one: a prefix, `-` and
// a suffix, optionally followed by `.<N>` for each level of child task. The prefix is letters,
// digits, `-` and `_`, starting with a letter or digit and at most 16 long (beadwork's own
// rule); the suffix, after the last `-` of the base id, is letters and digits.
func ValidTask(s string) bool {
	base, children, _ := strings.Cut(s, ".")
	for children != "" {
		var n string
		n, children, _ = strings.Cut(children, ".")
		if _, ok := number(n); !ok {
			return false
		}
	}
	if strings.HasSuffix(s, ".") {
		return false
	}
	i := strings.LastIndex(base, "-")
	if i < 1 {
		return false
	}
	prefix, suffix := base[:i], base[i+1:]
	return len(prefix) <= 16 && prefix[0] != '-' && prefix[0] != '_' &&
		chars(prefix, "-_", true, true) && chars(suffix, "", true, true)
}

// beadworkRef reads `owner/repo/<task>`.
func beadworkRef(s string) (Ref, bool) {
	i := strings.LastIndex(s, "/")
	if i < 0 {
		return Ref{}, false
	}
	r := Ref{Repo: s[:i], Task: s[i+1:]}
	if !r.Valid() {
		return Ref{}, false
	}
	return r, true
}

// ValidRepo reports whether s is a GitHub owner/repo.
func ValidRepo(s string) bool {
	owner, repo, ok := strings.Cut(s, "/")
	return ok && chars(owner, "-_.", true, true) && chars(repo, "-_.", true, true)
}

func linearRef(workspace, key string) (Ref, bool) {
	r, ok := linearKey(key)
	if !ok || !validWorkspace(workspace) {
		return Ref{}, false
	}
	r.Workspace = workspace
	return r, true
}

// linearKey reads `<TEAM>-<N>` into a Ref with no workspace.
func linearKey(s string) (Ref, bool) {
	team, num, ok := strings.Cut(s, "-")
	if !ok || !validTeam(team) {
		return Ref{}, false
	}
	n, ok := number(num)
	if !ok {
		return Ref{}, false
	}
	return Ref{Team: team, N: n}, true
}

func validWorkspace(s string) bool { return chars(s, "-", false, true) }

func validTeam(s string) bool {
	return chars(s, "", true, false) && (s[0] < '0' || s[0] > '9')
}

// number reads a positive decimal with no sign, space or leading zero.
func number(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= 1 && strconv.Itoa(n) == s
}

// chars reports whether s is non-empty and made of digits, extra, and the letters wanted.
func chars(s, extra string, upper, lower bool) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		ok := r >= '0' && r <= '9' || upper && r >= 'A' && r <= 'Z' || lower && r >= 'a' && r <= 'z'
		return !ok && !strings.ContainsRune(extra, r)
	})
}

// TaskName is the name a beadwork task's work goes by: its id lowercased, with every character
// outside letters, digits and `-` (a child task's `.`, a prefix's `_`) turned into `-`. It is
// what the work item's id, the fresh checkout, the jj workspace and the git branch of a task are
// called, `bw-a1b2` (ADR 0017), and a valid work item id (spec §4.1).
func TaskName(task string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		}
		return '-'
	}, task)
}

// ItemID is the id of the work item for ref: a GitHub ref's repo name and number, `web-12`, a
// Linear ref's lowercased identifier, `eng-412`, or a beadwork ref's task id, lowercased,
// `bw-a1b2` (TaskName); a fresh dispatch names its checkout by the last two too. Ids are lowercase
// letters, digits and `-` (spec §4.1).
func ItemID(ref Ref) string {
	if ref.Beadwork() {
		return TaskName(ref.Task)
	}
	if ref.Linear() {
		return strings.ToLower(ref.Team) + "-" + strconv.Itoa(ref.N)
	}
	_, name, _ := strings.Cut(ref.Repo, "/")
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		slug = "issue"
	}
	return slug + "-" + strconv.Itoa(ref.N)
}
