package vm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
)

// Stock is the images there are, the bases and the templates of every environment, looked at once.
type Stock struct {
	v   VM // of no environment: it lists and deletes
	all []machine
}

// Look asks Tart for them.
func Look(ctx context.Context, at Paths) (Stock, error) {
	v := VM{at: at.filled(), started: &sync.Map{}}
	all, err := v.list(ctx)
	return Stock{v, all}, err
}

// Images are the names of the bases and templates, sorted. A name that only looks like one is none.
func (s Stock) Images() []string {
	var out []string
	for _, m := range s.all {
		if isImage(m.Name) {
			out = append(out, m.Name)
		}
	}
	slices.Sort(out)
	return out
}

// Of reports whether name is a template of repo.
func (s Stock) Of(name, repo string) bool {
	t, ok := parseTemplate(name)
	return ok && t.project == digest(repo)
}

// Guest is a guest that was cloned from the image called name, or from a template of it, "" for none.
func (s Stock) Guest(name string) string { return guestOf(s.all, name) }

func guestOf(all []machine, name string) string {
	t, isTemplate := parseTemplate(name)
	for _, m := range all {
		if isTemplate && t.cloneOf(m.Name) {
			return m.Name
		}
		if from, ok := templateOf(m.Name, ""); ok && !isTemplate && basePrefix+from.base == name {
			return m.Name
		}
	}
	return ""
}

// Remove deletes the image called name, unless a guest is cloned from it or it is being made: removed is then
// false, and so it is when there is none.
func (s Stock) Remove(ctx context.Context, name string) (removed bool, err error) {
	if !isImage(name) {
		return false, fmt.Errorf("%q is no image of the worklog's", name)
	}
	release, err := s.v.tryLock(name)
	if errors.Is(err, filelock.ErrHeld) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer release()
	all, err := s.v.list(ctx) // anew: a run may have started since
	if err != nil || !has(all, name) || guestOf(all, name) != "" {
		return false, err
	}
	return true, s.v.discard(ctx, name)
}

// isImage reports whether name is of the form that the worklog gives a base or a template.
func isImage(name string) bool {
	if t, ok := parseTemplate(name); ok {
		return isDigest(t.project) && isDigest(t.lock) && isDigest(t.base) && t.repo != ""
	}
	base, ok := strings.CutPrefix(name, basePrefix)
	return ok && isDigest(base)
}

// isDigest reports whether s is as digest, and the hash of a flake.lock in a name, are.
func isDigest(s string) bool { return len(s) == 10 && strings.Trim(s, "0123456789abcdef") == "" }

// Image is what the runs of repo start from in v, its template for the flake.lock of trunk as its checkout
// last fetched it, or v's base for "": its name, and whether s has it, ready.
func (v VM) Image(ctx context.Context, s Stock, repo string) (name string, ready bool, err error) {
	if err := v.ready(); err != nil {
		return "", false, err
	}
	if repo == "" {
		name, err = v.base()
		return name, err == nil && has(s.all, name), err
	}
	_, _, t, err := v.trunk(ctx, repo)
	if err != nil || !has(s.all, t.name()) {
		return t.name(), false, err
	}
	// One made before its programs were listed must be made again (unlisted).
	if _, err := os.Stat(v.programs(t.name())); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		return t.name(), false, err
	}
	return t.name(), true, nil
}

// Make makes what Image names, unless it is there, and removes nothing but what a killed preparation left. A
// template's base must be there.
func (v VM) Make(ctx context.Context, repo string, say func(line string)) error {
	if err := v.able(builds...); err != nil {
		return err
	}
	base, err := v.base()
	if err != nil {
		return err
	}
	if err := v.sweepUnfinished(ctx, say); err != nil {
		return err
	}
	if repo == "" {
		return v.makeBase(ctx, base, say)
	}
	_, err = v.makeTemplate(ctx, repo, say)
	return err
}

// Before is the image that the one Image names would be made from while s has it not, "" for none: the one before it.
func (v VM) Before(s Stock, repo string) (string, error) {
	name, _, err := v.before(s.all, func(name string, _ image) bool {
		return repo == "" && strings.HasPrefix(name, basePrefix) || repo != "" && s.Of(name, repo)
	})
	return name, err
}

// Last is the template of repo in s that was made last, "" for none. Once trunk's flake.lock or the base has changed no
// run starts from it (templateReady), but it stays until the one for them is made.
func (s Stock) Last(repo string) (name string) {
	var best image
	var last time.Time
	for _, m := range s.all {
		if !s.Of(m.Name, repo) {
			continue
		}
		// Its programs are listed as it is made.
		fi, err := os.Stat(s.v.programs(m.Name))
		if err != nil {
			continue
		}
		// A missing or unreadable record leaves Seq 0, falling back to the programs file's time.
		of, _ := s.v.recall(m.Name)
		if name == "" || newer(of, fi.ModTime(), best, last) {
			name, best, last = m.Name, of, fi.ModTime()
		}
	}
	return name
}
