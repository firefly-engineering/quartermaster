package vm

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Every machine of this kind is named under prefix, and no other machine is ever changed: the
// developer has VMs of their own in the same `tart list` (owned).
//
//	qm-vm-base-<base>                                          a base
//	qm-vm-template-<project>-<lock>-<base>-<repo>              a template
//	qm-vm-run-<run>-<project>-<lock>-<base>-<repo>-<checkout>  a run's guest, a clone of that template
//	qm-vm-new-<...>                                            a base or a template not finished yet
//
// The words in <> but the last ones are hashes, with no dash; the last ones are for a reader.
const (
	prefix         = "qm-vm-"
	basePrefix     = prefix + "base-"
	templatePrefix = prefix + "template-"
	guestPrefix    = prefix + "run-"
	newPrefix      = prefix + "new-"
)

// owned refuses the name of a machine that is not of this kind.
func owned(name string) error {
	if len(name) <= len(prefix) || !strings.HasPrefix(name, prefix) {
		return fmt.Errorf("%q is not a machine of the worklog's: its name does not start with %s", name, prefix)
	}
	return nil
}

// unfinished is the name that the base or template called name is made under.
func unfinished(name string) string { return newPrefix + strings.TrimPrefix(name, prefix) }

// template is what a template's name says of it.
type template struct {
	project, lock, base string // hashes
	repo                string // for a reader
}

// key is the part of a template's name that its guests' names hold too.
func (t template) key() string { return t.project + "-" + t.lock + "-" + t.base }

func (t template) name() string { return templatePrefix + t.key() + "-" + t.repo }

func parseTemplate(name string) (template, bool) {
	rest, ok := strings.CutPrefix(name, templatePrefix)
	parts := strings.SplitN(rest, "-", 4)
	if !ok || len(parts) != 4 {
		return template{}, false
	}
	return template{parts[0], parts[1], parts[2], parts[3]}, true
}

// guestRun is the part of a guest's name that is its run's alone, whatever template it came from.
func guestRun(repo, run string) string { return guestPrefix + digest(repo, run) + "-" }

// guestRunOf is what guestRun gave for the run of the guest called name, which tells it from another run's and
// says nothing of which it is.
func guestRunOf(name string) (string, bool) {
	rest, ok := strings.CutPrefix(name, guestPrefix)
	run, _, more := strings.Cut(rest, "-")
	return guestPrefix + run + "-", ok && more && run != ""
}

func (t template) guest(repo, run string) string {
	return guestRun(repo, run) + t.key() + "-" + t.repo + "-" + label(run)
}

// templateOf is the template that the guest of repo called name was cloned from.
func templateOf(name, repo string) (template, bool) {
	rest, ok := strings.CutPrefix(name, guestPrefix)
	parts := strings.SplitN(rest, "-", 5)
	if !ok || len(parts) != 5 {
		return template{}, false
	}
	return template{parts[1], parts[2], parts[3], repoLabel(repo)}, true
}

// repoLabel is repo's name with no owner, as the names of its machines have it.
func repoLabel(repo string) string {
	_, name, _ := strings.Cut(repo, "/")
	return label(name)
}

// cloneOf reports whether the machine called name is a guest cloned from t.
func (t template) cloneOf(name string) bool {
	rest, ok := strings.CutPrefix(name, guestPrefix)
	_, from, _ := strings.Cut(rest, "-")
	return ok && strings.HasPrefix(from, t.key()+"-")
}

// digest is a short hash of parts, each kept apart from the next.
func digest(parts ...string) string {
	quoted := slices.Clone(parts)
	for i, p := range quoted {
		quoted[i] = strconv.Quote(p)
	}
	sum := sha256.Sum256([]byte(strings.Join(quoted, " ")))
	return hex.EncodeToString(sum[:5])
}

// label is s as the readable end of a machine's name.
func label(s string) string {
	s = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
			return r
		}
		return '-'
	}, s)
	return s[:min(len(s), 24)]
}
