// Package environmenttest is a fake environment for the tests of the packages that take one: the
// runs prepared and removed are held in memory, and nothing is checked or locked. So is
// the work of a run, which a test has it hold: a run it holds none of is gone, and its checkout is
// never looked at. Only a fetch writes: the bundle git reads, to a file for as long as it runs.
package environmenttest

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
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
)

// Program is the first word of the launch line of every run the fake prepares.
const Program = "/fake/environment"

// refusal starts the line of a refused launch on the screen.
const refusal = "environment refused: "

// Fake is an environment.Environment in memory, safe for parallel use. An environment.Set
// with it as the Default is Environments of which every one is it.
type Fake struct {
	dir string // the reviewers' directories, and the bundles being fetched

	mu       sync.Mutex
	allows   environment.Allows
	lacks    map[string][]string
	warns    map[string][]string
	fail     error
	notReady map[string]string
	left     []string
	prepared []environment.Run
	removed  []environment.Checkout
	rested   []environment.Checkout
	restless error
	asleep   map[environment.Checkout]bool // rested once read, and not read since
	starting int
	work     map[environment.Checkout]Work
}

// Work is what a run left, in memory.
type Work struct {
	Store environment.Store
	// Branches are the names of the run's branches.
	Branches []string
	// Bundle is a git bundle of its commits, whose refs are the run's, which Git fetches from.
	Bundle []byte
	Git    hosttools.Exec
	// Files are the files its stages left; one not in it is not there yet.
	Files map[environment.File][]byte
	// Asleep is work that the environment would start something to read.
	Asleep bool
}

var _ environment.Environment = (*Fake)(nil)

// New is a fake that allows everything, lacks nothing and has prepared no run.
func New(t testing.TB) *Fake {
	t.Helper()
	return &Fake{dir: t.TempDir(), allows: environment.Allows{Nix: true, Network: environment.NetworkOpen, SharedStore: true},
		lacks: map[string][]string{}, warns: map[string][]string{}, notReady: map[string]string{}, asleep: map[environment.Checkout]bool{}, work: map[environment.Checkout]Work{}}
}

// Refusal is what the screen of a launch refused with why shows.
func Refusal(why string) string { return refusal + why }

// SetAllows makes a what the environment allows.
func (f *Fake) SetAllows(a environment.Allows) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allows = a
}

// Lack makes harness's preflight give these lines.
func (f *Fake) Lack(harness string, failures, warnings []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lacks[harness], f.warns[harness] = failures, warnings
}

// Fail makes every Prepare return err; nil lifts it.
func (f *Fake) Fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = err
}

// NotReady makes ReadyFor refuse project repo as the environment called name, which is not prepared
// for it; "" lifts it.
func (f *Fake) NotReady(repo, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notReady[repo] = name
}

// Leave makes every Remove return these lines.
func (f *Fake) Leave(left ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.left = left
}

// Restless makes every Rest return err; nil lifts it.
func (f *Fake) Restless(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restless = err
}

// Rested is the checkouts whose run was rested, in order.
func (f *Fake) Rested() []environment.Checkout {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.rested)
}

// Hold makes w the work of the run in c.
func (f *Fake) Hold(c environment.Checkout, w Work) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.work[c] = w
}

// Prepared is the runs prepared, in order.
func (f *Fake) Prepared() []environment.Run {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.prepared)
}

// Removed is the checkouts whose run was removed, in order.
func (f *Fake) Removed() []environment.Checkout {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.removed)
}

// Starting is how many launches prepared were never said to have started.
func (f *Fake) Starting() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starting
}

// Allows implements environment.Environment.
func (f *Fake) Allows() environment.Allows {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.allows
}

// Preflight implements environment.Environment.
func (f *Fake) Preflight(_ context.Context, harnesses ...string) []environment.Readiness {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]environment.Readiness, len(harnesses))
	for i, h := range harnesses {
		out[i] = environment.Readiness{Failures: slices.Clone(f.lacks[h]), Warnings: slices.Clone(f.warns[h])}
	}
	return out
}

// ReadyFor implements environment.Environment.
func (f *Fake) ReadyFor(_ context.Context, c environment.Checkout, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name := f.notReady[c.Repo]; name != "" {
		return &environment.NotReadyError{Environment: name, Repo: c.Repo, Lacks: "no template ready"}
	}
	return nil
}

// Prepare implements environment.Environment: the launch line is Program, the run's harness and
// its arguments.
func (f *Fake) Prepare(_ context.Context, r environment.Run) (environment.Launch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return environment.Launch{}, f.fail
	}
	f.prepared = append(f.prepared, r)
	f.starting++
	dir := r.Path
	if r.Review {
		dir = f.ReviewDir(r.Checkout)
	}
	return environment.Launch{Argv: append([]string{Program, r.Harness}, r.Args...), Dir: dir, Refused: refused,
		Started: sync.OnceValue(func() []string {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.starting--
			return nil
		})}, nil
}

func refused(screen []byte) error {
	for line := range strings.Lines(string(screen)) {
		if why, ok := strings.CutPrefix(strings.TrimSpace(line), refusal); ok {
			return fmt.Errorf("%w: %s", environment.ErrRefused, why)
		}
	}
	return nil
}

// Collect implements environment.Environment.
func (f *Fake) Collect(c environment.Checkout) environment.Collected {
	return collected{f, c}
}

// ReviewDir is the directory the reviewer of the run in c starts in.
func (f *Fake) ReviewDir(c environment.Checkout) string {
	return filepath.Join(f.dir, filepath.FromSlash(c.Repo), c.Name)
}

// collected is the work held of the run in c.
type collected struct {
	f *Fake
	c environment.Checkout
}

func (h collected) work() Work {
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	return h.f.work[h.c]
}

// Store implements environment.Collected.
func (h collected) Store(context.Context) (environment.Store, error) { return h.work().Store, nil }

// Awake implements environment.Collected.
func (h collected) Awake(context.Context) (bool, error) { return !h.work().Asleep, nil }

// Idle implements environment.Collected: no agent runs in a Fake.
func (h collected) Idle(context.Context) (bool, error) { return true, nil }

// Rested implements environment.Collected.
func (h collected) Rested(context.Context) (bool, error) {
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	return h.f.asleep[h.c], nil
}

// Branches implements environment.Collected.
func (h collected) Branches(context.Context) ([]string, error) {
	return slices.Clone(h.work().Branches), nil
}

// Fetch implements environment.Collected.
func (h collected) Fetch(ctx context.Context, gitDir string, refspecs ...string) (err error) {
	w := h.work()
	if w.Git == nil {
		return errors.New("the fake holds no commits of the run")
	}
	file, err := os.CreateTemp(h.f.dir, "*.bundle")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.Remove(file.Name())) }()
	_, err = file.Write(w.Bundle)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	_, err = w.Git(ctx, "", append([]string{"--git-dir", gitDir, "fetch", "--no-tags", file.Name()}, refspecs...)...)
	return err
}

// File implements environment.Collected.
func (h collected) File(_ context.Context, f environment.File, limit int) ([]byte, error) {
	h.f.mu.Lock()
	delete(h.f.asleep, h.c)
	h.f.mu.Unlock()
	data, ok := h.work().Files[f]
	switch {
	case !ok:
		return nil, fs.ErrNotExist
	case len(data) > limit:
		return nil, environment.TooLarge
	}
	return slices.Clone(data), nil
}

// Rest implements environment.Environment.
func (f *Fake) Rest(_ context.Context, c environment.Checkout, read environment.Reading) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rested = append(f.rested, c)
	if read == environment.AllRead && f.restless == nil {
		f.asleep[c] = true
	}
	return f.restless
}

// Remove implements environment.Environment.
func (f *Fake) Remove(c environment.Checkout) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, c)
	return slices.Clone(f.left)
}
