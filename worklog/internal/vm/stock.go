package vm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
// last fetched it, or v's base for "": its name, and whether s has it, ready. A template that is ready is marked as
// one that was current, for serving.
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
	return t.name(), true, v.markAccess(t.name())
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

// accessMark is the file that says how a guest of the template called name is reached (access). It is written
// each time the template is seen to be its project's current one, so its time tells the newest of those that were.
func (v VM) accessMark(name string) string { return filepath.Join(v.at.Dir, "access", name) }

// access is what a guest must have been made with for v to reach it, and to trust it as its base's recipe
// leaves it.
func (v VM) access() (string, error) {
	key, err := os.ReadFile(v.publicKey())
	return digest(v.env.SSHUser, strings.TrimSpace(string(key)), recipe), err
}

func (v VM) markAccess(name string) error {
	access, err := v.access()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(v.accessMark(name)), 0o755); err != nil {
		return err
	}
	file := v.accessMark(name)
	if had, err := os.ReadFile(file); err == nil && string(had) == access {
		now := time.Now()
		return os.Chtimes(file, now, now) // never written again, as a dispatch may read it
	}
	return os.WriteFile(file, []byte(access), 0o644)
}

// Serving is the name of the template in s that serves the runs of repo while its current one is not there, "" for
// none.
func (v VM) Serving(s Stock, repo string) (string, error) {
	old, ok, err := v.serving(s.all, digest(repo))
	if !ok || err != nil {
		return "", err
	}
	return old.name(), nil
}

// serving is the template that serves the runs of project, a repo's digest, until bosun has made its current one: the
// last one that was current, for another flake.lock or base, whose guests are reached as v's are. There is none when
// the developer prepares by hand, as nothing says that another is ever made.
func (v VM) serving(all []machine, project string) (old template, ok bool, err error) {
	if !v.cfg.Prepare.Auto {
		return template{}, false, nil
	}
	access, err := v.access()
	if err != nil {
		return template{}, false, err
	}
	var last time.Time
	for _, m := range all {
		o, is := parseTemplate(m.Name)
		if !is || o.project != project {
			continue
		}
		mark := v.accessMark(m.Name)
		had, err := os.ReadFile(mark)
		if err != nil || string(had) != access {
			continue
		}
		if fi, err := os.Stat(mark); err == nil && fi.ModTime().After(last) {
			old, ok, last = o, true, fi.ModTime()
		}
	}
	return old, ok, nil
}
