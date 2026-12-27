// Package environmenttest is a fake environment for the tests of the packages that take one: the
// runs prepared and removed are held in memory, and nothing is written, checked or locked. A
// run's report is read from its checkout, where a test puts one; a reviewer's recommendations from
// a directory of the fake's own.
package environmenttest

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// Program is the first word of the launch line of every run the fake prepares.
const Program = "/fake/environment"

// refusal starts the line of a refused launch on the screen.
const refusal = "environment refused: "

// Fake is an environment.Environment in memory, safe for parallel use.
type Fake struct {
	dir string // the reviewers' directories

	mu       sync.Mutex
	allows   environment.Allows
	lacks    map[string][]string
	warns    map[string][]string
	fail     error
	left     []string
	prepared []environment.Run
	removed  []environment.Checkout
	starting int
}

var _ environment.Environment = (*Fake)(nil)

// New is a fake that allows everything, lacks nothing and has prepared no run.
func New(t testing.TB) *Fake {
	t.Helper()
	return &Fake{dir: t.TempDir(), allows: environment.Allows{Nix: true, Network: environment.NetworkOpen, SharedStore: true},
		lacks: map[string][]string{}, warns: map[string][]string{}}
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

// Leave makes every Remove return these lines.
func (f *Fake) Leave(left ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.left = left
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
func (f *Fake) Preflight(harness string) (failures, warnings []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.lacks[harness]), slices.Clone(f.warns[harness])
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
		dir = filepath.Dir(f.recommendations(r.Checkout))
	}
	return environment.Launch{Argv: append([]string{Program, r.Harness}, r.Args...), Dir: dir, Refused: refused,
		Started: sync.OnceFunc(func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.starting--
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
	return environment.Collected{Commits: c.Path, Report: filepath.Join(c.Path, publish.ReportFile), Recommendations: f.recommendations(c)}
}

func (f *Fake) recommendations(c environment.Checkout) string {
	return filepath.Join(f.dir, filepath.FromSlash(c.Repo), c.Name, publish.RecommendationsFile)
}

// Remove implements environment.Environment.
func (f *Fake) Remove(c environment.Checkout) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, c)
	return slices.Clone(f.left)
}
