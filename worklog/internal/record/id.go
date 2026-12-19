package record

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// maxID bounds an id, a file name in the vault.
const maxID = 100

// ErrBadID is wrapped by the errors for a string that is not a valid id.
var ErrBadID = errors.New("not a valid record id")

// ID is the id of the record of ref, the record's file name `items/<id>.md` and its lookup key
// (ADR 0021). It is lowercase letters, digits and `-`, and derived from the ref alone:
//
//   - GitHub, `owner/repo#N`: `<repo>-<N>`, the repo name only, lowercased, any run of other
//     characters turned into one `-`: `quartermaster-268`.
//   - Linear, `<workspace>/<TEAM>-<N>`: `<workspace>-<team>-<N>`, lowercased: `acme-eng-412`.
//   - beadwork, `beadwork:owner/repo/<task>`: `beadwork-<task>`, the task lowercased with any
//     other character turned into `-`: `beadwork-bw-a1b2`.
//
// Two GitHub repos of different owners with one name share an id, `web-12` for `a/web#12` and
// `b/web#12`. The first to be created keeps ID; the store gives the second QualifiedID. A ref
// that is not valid has no id: ID returns "".
func ID(ref tracker.Ref) string {
	if !ref.Valid() {
		return ""
	}
	switch {
	case ref.Beadwork():
		return "beadwork-" + tracker.TaskName(ref.Task)
	case ref.Linear():
		return slug(ref.Workspace + "-" + ref.Team + "-" + strconv.Itoa(ref.N))
	}
	_, name, _ := strings.Cut(ref.Repo, "/")
	return slug(name) + "-" + strconv.Itoa(ref.N)
}

// QualifiedID is the id a record takes when ID is another ref's: the owner joins the name,
// `<owner>-<repo>-<N>` (`b-web-12`), and a beadwork task's repo does too,
// `beadwork-<owner>-<repo>-<task>`. A Linear ref's id names its workspace already, so its
// QualifiedID is ID. "" for an invalid ref.
func QualifiedID(ref tracker.Ref) string {
	if !ref.Valid() {
		return ""
	}
	switch {
	case ref.Linear():
		return ID(ref)
	case ref.Beadwork():
		return "beadwork-" + slug(ref.Repo) + "-" + tracker.TaskName(ref.Task)
	}
	return slug(ref.Repo) + "-" + strconv.Itoa(ref.N)
}

// SlugID validates s as the id of a record with no ref: lowercase letters, digits and single
// `-`, starting and ending with a letter or digit, at most 100 long. It does not normalise.
func SlugID(s string) (string, error) {
	if err := CheckID(s); err != nil {
		return "", err
	}
	return s, nil
}

// Slug is s as an id of a record with no ref: lowercased, each run of characters outside letters
// and digits one `-`, the ends trimmed and at most 100 long (SlugID's rules), so `bosun-x--2`
// is `bosun-x-2`. It is "" when s holds no letter or digit.
func Slug(s string) string {
	s = slug(s)
	if len(s) > maxID {
		s = strings.TrimRight(s[:maxID], "-")
	}
	return s
}

// CheckID reports whether id is a valid id, of any origin.
func CheckID(id string) error {
	ok := id != "" && len(id) <= maxID && id[0] != '-' && id[len(id)-1] != '-' && !strings.Contains(id, "--") &&
		!strings.ContainsFunc(id, func(r rune) bool {
			return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-'
		})
	if !ok {
		return fmt.Errorf("%w: %q, want lowercase letters, digits and single -, at most %d", ErrBadID, id, maxID)
	}
	return nil
}

// slug lowercases s, turning each run of characters outside letters and digits into one `-`
// and trimming the ends.
func slug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
