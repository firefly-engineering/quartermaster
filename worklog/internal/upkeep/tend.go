package upkeep

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm"
)

// want is an image that work waits for.
type want struct {
	vocab.Unprepared
	name   string
	ready  bool
	noBase bool // a template whose base is not ready
}

// tending is one Tend.
type tending struct {
	Keeper
	in    vocab.Tend
	stock vm.Stock
	repos []string // every project known, sorted
	out   vocab.Tended
	mu    sync.Mutex // guards out while the machines are asked
}

// Tend looks at what work waits for (in.Demand) and starts what of it is missing, one at a time on each machine, a base
// before its templates. Nothing is prepared before work waits for it. Last, it removes the images that nothing can use, and starts the removal
// of such bases and volumes of containers. With
// [prepare] auto off it does nothing.
func (k Keeper) Tend(ctx context.Context, in vocab.Tend) (vocab.Tended, error) {
	if !k.Config.Prepare.Auto {
		return vocab.Tended{Off: true}, nil
	}
	if k.Dir == "" {
		return vocab.Tended{}, errors.New("no state directory: set HOME or XDG_STATE_HOME")
	}
	release, err := filelock.Lock(ctx, filepath.Join(k.Dir, "tend.lock"))
	if err != nil {
		return vocab.Tended{}, err
	}
	defer release()
	t := &tending{Keeper: k, in: in}
	t.repos = t.known()
	mine, looked := t.mine(ctx)
	wants := t.away(ctx)
	wants[""] = append(mine, t.contained(ctx)...)
	for _, machine := range slices.Sorted(maps.Keys(wants)) {
		if err := t.schedule(machine, wants[machine]); err != nil {
			return t.out, err
		}
	}
	if looked {
		t.prune(ctx)
	}
	t.pruneContainers(ctx)
	if err := t.sweepFailures(); err != nil {
		t.warn("%v", err)
	}
	slices.Sort(t.out.Warnings)
	return t.out, ctx.Err()
}

func (t *tending) warn(format string, args ...any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	line, _, _ := strings.Cut(fmt.Sprintf(format, args...), "\n")
	t.out.Warnings = append(t.out.Warnings, line)
}

// unknown is a warning that u could not be looked at, for err.
func (t *tending) unknown(u vocab.Unprepared, err error) {
	what := u.What()
	if u.Repo == "" && u.Machine != "" {
		what = "machine " + u.Machine
	}
	t.warn("%s: %v", what, err)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.out.Unknown = append(t.out.Unknown, u)
}

// known is every project that is configured, given by bosun, or has a checkout under the projects' root: prune takes a
// template of any other for one that nothing uses, as its name says no more of its project than a digest.
func (t *tending) known() []string {
	repos := slices.Concat(slices.Collect(maps.Keys(t.Config.Projects.Repos)), t.in.Projects)
	for _, u := range t.in.Demand {
		if u.Repo != "" {
			repos = append(repos, u.Repo)
		}
	}
	root := t.Config.Projects.Root
	for _, owner := range subdirectories(root) {
		if strings.HasPrefix(owner, ".") {
			continue // no owner's name does, though a repo's may, as .github
		}
		for _, name := range subdirectories(filepath.Join(root, owner)) {
			repos = append(repos, owner+"/"+name)
		}
	}
	slices.Sort(repos)
	return slices.Compact(repos)
}

func subdirectories(dir string) (names []string) {
	entries, _ := os.ReadDir(dir) // one that does not read has none
	for _, e := range entries {
		if fi, err := os.Stat(filepath.Join(dir, e.Name())); err == nil && fi.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names
}

// listed is why known may lack a project that has a checkout under the projects' root, nil when it lacks none: the root, an owner's
// directory or an entry of one does not read, as on a disk that is not mounted. It says which, and what to do.
func (t *tending) listed() error {
	root := t.Config.Projects.Root
	unread := func(at string, err error) error {
		return fmt.Errorf("%s in projects.root does not read, and may hold a project that uses it: have it read again, or remove it if it is stale: %w", at, err)
	}
	owners, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("projects.root does not read, so the projects there are not known: %w", err)
	}
	for _, e := range owners {
		at := filepath.Join(root, e.Name())
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		fi, err := os.Stat(at)
		var repos []os.DirEntry
		if err == nil && fi.IsDir() {
			repos, err = os.ReadDir(at)
		}
		if err != nil {
			return unread(at, err)
		}
		for _, r := range repos {
			checkout := filepath.Join(at, r.Name())
			if _, err := os.Stat(checkout); err != nil {
				return unread(checkout, err)
			}
		}
	}
	return nil
}

// serves is the vm environment that new runs of repo work in on this machine, "" for none.
func (t *tending) serves(repo string) string {
	if !slices.ContainsFunc(t.Config.Pool(repo), func(m string) bool { return !t.Config.Elsewhere(m) }) {
		return ""
	}
	return t.Config.EnvironmentFor(repo, config.KindVM)
}

// mine is what is wanted of this machine's vms, with the bases it is made from. looked is false when Tart was not asked, or could
// not say.
func (t *tending) mine(ctx context.Context) (wants []want, looked bool) {
	var vms []string
	for _, name := range slices.Sorted(maps.Keys(t.Config.Environment)) {
		if t.Config.Environment[name].Kind == config.KindVM {
			vms = append(vms, name)
		}
	}
	if _, err := os.Stat(t.VM.Dir); len(vms) == 0 && (err != nil || t.VM.Tart == "") {
		return nil, false // there never was one
	}
	err := errors.New("no tart")
	if t.VM.Tart != "" {
		t.stock, err = vm.Look(ctx, t.VM)
	}
	if err != nil {
		for _, name := range vms {
			t.unknown(vocab.Unprepared{Environment: name}, err)
		}
		return nil, false
	}
	bases, needed := map[string]*want{}, map[string]bool{}
	for _, u := range t.in.Demand {
		if u.Machine != "" || t.Config.Environment[u.Environment].Kind != config.KindVM {
			continue
		}
		b := bases[u.Environment]
		if b == nil {
			b = &want{Unprepared: vocab.Unprepared{Environment: u.Environment}}
			if b.name, b.ready, err = t.image(ctx, b.Unprepared, &t.stock); err != nil {
				b.name = ""
				t.unknown(b.Unprepared, err)
			}
			bases[u.Environment] = b
		}
		if b.name == "" {
			continue
		}
		w := want{Unprepared: u, noBase: !b.ready}
		if w.name, w.ready, err = t.image(ctx, u, &t.stock); err != nil {
			t.unknown(u, err)
			continue
		}
		needed[u.Environment] = needed[u.Environment] || !w.ready
		wants = append(wants, w)
	}
	for env, b := range bases {
		if needed[env] {
			wants = append(wants, *b)
		}
	}
	return wants, true
}

// contained is what is wanted of this machine's containers. A volume's base is made with it.
func (t *tending) contained(ctx context.Context) (wants []want) {
	for _, u := range t.in.Demand {
		if u.Machine != "" || t.Config.Environment[u.Environment].Kind != config.KindContainer {
			continue
		}
		w := want{Unprepared: u}
		var err error
		if w.name, w.ready, err = t.image(ctx, u, nil); err != nil {
			t.unknown(u, err)
			continue
		}
		wants = append(wants, w)
	}
	return wants
}

// away is what is wanted of each other machine, asked at once. One that is not reachable is asked no more: the
// refresh says so.
func (t *tending) away(ctx context.Context) map[string][]want {
	asks := map[string][]want{}
	for _, u := range t.in.Demand {
		if _, ok := t.Config.Machine[u.Machine]; ok && t.Config.Elsewhere(u.Machine) {
			asks[u.Machine] = append(asks[u.Machine], want{Unprepared: u})
		}
	}
	out := map[string][]want{}
	var all sync.WaitGroup
	for m, wants := range asks {
		all.Go(func() {
			var found []want
			for _, w := range wants {
				var err error
				w.name, w.ready, err = t.image(ctx, w.Unprepared, nil)
				if errors.Is(err, machine.ErrNotReachable) {
					found = nil
					t.mu.Lock()
					t.out.Unknown = append(t.out.Unknown, vocab.Unprepared{Machine: m})
					t.mu.Unlock()
					break
				}
				if err != nil {
					t.unknown(w.Unprepared, err)
					continue
				}
				found = append(found, w)
			}
			t.mu.Lock()
			defer t.mu.Unlock()
			out[m] = found
		})
	}
	all.Wait()
	return out
}

// schedule says how each of wants, the machine's, stands, and starts the first that may be, when nothing runs there. It has the
// place from its look to its end, so that no preparation by hand writes there in between: one waits, as does the process started.
func (t *tending) schedule(machine string, wants []want) error {
	slices.SortFunc(wants, func(a, b want) int {
		return cmp.Or(cmp.Compare(min(len(a.Repo), 1), min(len(b.Repo), 1)), // the bases
			cmp.Compare(a.Environment, b.Environment), cmp.Compare(a.Repo, b.Repo))
	})
	at := t.place(machine)
	now, busy, release, err := t.underWay(at)
	if err != nil {
		return err
	}
	defer release()
	listed := false
	for _, w := range wants {
		if w.ready {
			t.out.Ready = append(t.out.Ready, w.Unprepared)
			if err := t.forget(w.name); err != nil {
				return err
			}
			continue
		}
		f := t.failure(w.name)
		img := vocab.Image{Unprepared: w.Unprepared, Failed: f.Reason}
		if f.Count > 0 {
			img.Retry = f.retry(t.in)
		}
		switch {
		case busy && (now.Name == w.name || now.Unprepared == w.Unprepared):
			listed = true
			img.State, img.Since = vocab.ImageRunning, now.Since
		case t.Now().Before(img.Retry):
			img.State = vocab.ImageFailed
		case w.noBase:
			img.State, img.Behind = vocab.ImageQueued, vocab.Unprepared{Environment: w.Environment}.What()
		case busy:
			img.State, img.Behind = vocab.ImageQueued, now.what()
		default:
			now = running{Unprepared: w.Unprepared, Name: w.name, Since: t.Now(), Auto: true, Starting: true}
			if err := t.start(at, now); err != nil {
				f := t.failure(w.name)
				img.State, img.Failed, img.Retry = vocab.ImageFailed, f.Reason, f.retry(t.in)
				break
			}
			busy, listed = true, true
			img.State, img.Since = vocab.ImageStarted, now.Since
		}
		t.out.Images = append(t.out.Images, img)
	}
	if busy && !listed && now.Unprepared != (vocab.Unprepared{}) { // the developer's, or for what is no longer wanted
		t.out.Images = append(t.out.Images, vocab.Image{Unprepared: now.Unprepared, State: vocab.ImageRunning, Since: now.Since})
	}
	return nil
}

// underWay is the preparation that has the place, busy false for none. One that Tend started and that is gone with
// no word was killed, by a restart perhaps: it failed. With no err, release gives up the place, which the caller has unless
// a preparation holds it.
func (t *tending) underWay(at place) (now running, busy bool, release func(), err error) {
	release, err = at.try()
	if errors.Is(err, filelock.ErrHeld) {
		now, _ = at.get()
		return now, true, func() {}, nil
	}
	if err != nil {
		return now, false, nil, err
	}
	now, ok := at.get()
	if !ok || t.awaited(now) {
		return now, ok, release, nil
	}
	if err = t.died(at); err == nil {
		err = at.clear()
	}
	if err != nil {
		release()
		return now, false, nil, err
	}
	return now, false, release, nil
}

// start starts the preparation now, keeping it as failed when it cannot. The caller has the place.
func (t *tending) start(at place, now running) error {
	err := at.set(now)
	if err == nil {
		log := filepath.Join(t.Dir, "logs", filepath.Base(at.at)+".log")
		if err = os.MkdirAll(filepath.Dir(log), 0o755); err == nil {
			err = t.Start(now.Unprepared, log)
		}
	}
	if err != nil {
		return errors.Join(err, at.clear(), t.fail(now.Name, err.Error()))
	}
	return nil
}

const gb = 1e9

// prune removes the images of vm environments that have been of no use for [prepare] keep_unused, and keeps since when the others are.
func (t *tending) prune(ctx context.Context) {
	unused, err := t.unused(ctx)
	if err != nil {
		t.warn("no image is removed: %v", err)
		return
	}
	file := filepath.Join(t.Dir, "unused.json")
	since, due := t.expired(file, unused)
	for _, name := range due {
		before, freeErr := t.Free()
		removed, err := t.stock.Remove(ctx, name)
		if err != nil {
			t.warn("%s, unused, is not removed: %v", name, err)
		}
		if err != nil || !removed {
			continue
		}
		line := removedLine(name, since[name])
		if after, err := t.Free(); err == nil && freeErr == nil {
			line += fmt.Sprintf(": %.1f GB freed, %.1f GB free", float64(max(after, before)-before)/gb, float64(after)/gb)
		}
		t.out.Removed = append(t.out.Removed, line)
		delete(since, name)
	}
	if err := write(file, since); err != nil {
		t.warn("%v", err)
	}
}

// expired is since when each of unused is so, by the times in file, or now, and those that have been for [prepare] keep_unused.
func (t *tending) expired(file string, unused []string) (since map[string]time.Time, due []string) {
	was := map[string]time.Time{}
	read(file, &was)
	since = map[string]time.Time{}
	for _, name := range unused {
		from, ok := was[name]
		if !ok {
			from = t.Now()
		}
		since[name] = from
		if t.Now().Sub(from) >= time.Duration(t.Config.Prepare.KeepUnused) {
			due = append(due, name)
		}
	}
	return since, due
}

func removedLine(name string, since time.Time) string {
	return fmt.Sprintf("removed %s, unused since %s", name, since.UTC().Format("2006-01-02 15:04 UTC"))
}

// unused is the images that no run can start from any more, with no guest: a base that no environment has, nor makes its next one from, and a template
// whose project no longer works in a vm here, or has its current one made, or a later one. An err is that this cannot be told.
func (t *tending) unused(ctx context.Context) ([]string, error) {
	bases := map[string]bool{}
	var vms []string
	for _, name := range slices.Sorted(maps.Keys(t.Config.Environment)) {
		if t.Config.Environment[name].Kind != config.KindVM {
			continue
		}
		u := vocab.Unprepared{Environment: name}
		base, ready, err := t.image(ctx, u, &t.stock)
		if err != nil {
			return nil, err // it may be the environment of any image
		}
		bases[base], vms = true, append(vms, name)
		if !ready {
			from, err := t.before(u, t.stock)
			if err != nil {
				return nil, err
			}
			bases[from] = true
		}
	}
	var out []string
	for _, name := range t.stock.Images() {
		if bases[name] || t.stock.Guest(name) != "" {
			continue
		}
		i := slices.IndexFunc(t.repos, func(repo string) bool { return t.stock.Of(name, repo) })
		if i >= 0 && t.used(ctx, name, t.repos[i], vms) {
			continue
		}
		out = append(out, name)
	}
	if len(out) > 0 {
		if err := t.listed(); err != nil {
			return nil, err // the project of any image may have its checkout there
		}
	}
	return out, nil
}

// used reports whether the template called name is kept for the runs of repo in one of the environments vms: it is the
// current one, or, until that is there, the last one made or the one it is made from, however long no work asks for it. An older one is of
// no use meanwhile either, so its time goes on. What cannot be told is used.
func (t *tending) used(ctx context.Context, name, repo string, vms []string) bool {
	for _, env := range vms {
		if t.serves(repo) != env {
			if open, err := t.OpenRunIn(repo, env); err == nil && !open {
				continue
			}
		}
		u := vocab.Unprepared{Environment: env, Repo: repo}
		current, ready, err := t.image(ctx, u, &t.stock)
		if err != nil || current == name {
			return true
		}
		if ready {
			continue
		}
		if from, err := t.before(u, t.stock); err != nil || from == name || t.stock.Last(repo) == name {
			return true
		}
	}
	return false
}
