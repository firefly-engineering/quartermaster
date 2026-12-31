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

	"github.com/firefly-engineering/quartermaster/internal/projects"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm"
)

// want is an image that runs start from, or will.
type want struct {
	vocab.Unprepared
	name     string
	ready    bool
	demanded bool // some work waits for it now
	noBase   bool // a template whose base is not ready
}

// tending is one Tend.
type tending struct {
	Keeper
	in    vocab.Tend
	stock vm.Stock
	repos []string // every project known, sorted
	out   vocab.Tended
	mu    sync.Mutex // guards out.Warnings while the machines are asked
}

// Tend looks at what the runs of the configuration, and of in's projects, start from. It starts what is missing, one
// at a time on each machine: what work waits for first, a base before its templates, then what is ahead of any work,
// unless the disk is too full. Last, it removes the images that nothing can use. With [prepare] auto off it does nothing.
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
	mine, looked := t.mine(ctx) // first: it finds the templates, by which ahead knows a project
	wants := t.away(ctx)
	wants[""] = mine
	for _, machine := range slices.Sorted(maps.Keys(wants)) {
		if err := t.schedule(machine, wants[machine]); err != nil {
			return t.out, err
		}
	}
	if looked {
		t.prune(ctx)
	}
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

// known is every project that is configured, given by bosun, or has a checkout under the projects' root.
func (t *tending) known() []string {
	repos := slices.Concat(slices.Collect(maps.Keys(t.Config.Projects.Repos)), t.in.Projects, t.in.Off)
	root := t.Config.Projects.Root
	for _, owner := range subdirectories(root) {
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
		if fi, err := os.Stat(filepath.Join(dir, e.Name())); err == nil && fi.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	return names
}

// ahead reports whether what repo's runs start from is prepared before any work waits for it: it is configured or
// bosun works on it, or a template of it was made once, and it is not switched off and has a checkout.
func (t *tending) ahead(repo string) bool {
	if slices.Contains(t.in.Off, repo) {
		return false
	}
	if _, configured := t.Config.Projects.Repos[repo]; !configured && !slices.Contains(t.in.Projects, repo) &&
		!slices.ContainsFunc(t.stock.Images(), func(name string) bool { return t.stock.Of(name, repo) }) {
		return false
	}
	fi, err := os.Stat(cmp.Or(t.Config.Projects.Project(repo).Path, projects.Checkout(t.Config.Projects.Root, repo)))
	return err == nil && fi.IsDir()
}

// serves is the vm environment that new runs of repo work in on this machine, "" for none.
func (t *tending) serves(repo string) string {
	name, env := t.Config.EnvironmentOf(repo)
	if env.Kind != config.KindVM || !slices.ContainsFunc(t.Config.Pool(repo), func(m string) bool { return !t.Config.Elsewhere(m) }) {
		return ""
	}
	return name
}

// mine is what is wanted of this machine's vms, bases included. looked is false when Tart was not asked, or could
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
	demanded := map[vocab.Unprepared]bool{}
	for _, u := range t.in.Demand {
		if u.Machine == "" && t.Config.Environment[u.Environment].Kind == config.KindVM {
			demanded[u] = true
		}
	}
	for _, repo := range t.repos {
		if env := t.serves(repo); env != "" && t.ahead(repo) {
			if u := (vocab.Unprepared{Environment: env, Repo: repo}); !demanded[u] {
				demanded[u] = false
			}
		}
	}
	bases := map[string]*want{}
	for u, d := range demanded {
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
		w := want{Unprepared: u, demanded: d, noBase: !b.ready}
		if w.name, w.ready, err = t.image(ctx, u, &t.stock); err != nil {
			t.unknown(u, err)
			continue
		}
		b.demanded = b.demanded || d && !w.ready
		wants = append(wants, w)
	}
	for _, b := range bases {
		if b.name != "" {
			wants = append(wants, *b)
		}
	}
	return wants, true
}

// away is what is wanted of each other machine, asked at once. One that is not reachable is asked no more: the
// refresh says so.
func (t *tending) away(ctx context.Context) map[string][]want {
	asks := map[string][]want{}
	for _, u := range t.in.Demand {
		if _, ok := t.Config.Machine[u.Machine]; ok && t.Config.Elsewhere(u.Machine) {
			asks[u.Machine] = append(asks[u.Machine], want{Unprepared: u, demanded: true})
		}
	}
	for _, repo := range t.repos {
		if !t.ahead(repo) || !t.playpened(repo) {
			continue
		}
		for _, m := range t.Config.Pool(repo) {
			u := vocab.Unprepared{Machine: m, Repo: repo}
			if t.Config.Elsewhere(m) && !slices.ContainsFunc(asks[m], func(w want) bool { return w.Unprepared == u }) {
				asks[m] = append(asks[m], want{Unprepared: u})
			}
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

// playpened reports whether new runs of repo may work in a playpen.
func (t *tending) playpened(repo string) bool {
	if kinds := t.Config.Isolations(repo); kinds != nil {
		return slices.Contains(kinds, environment.KindPlaypen)
	}
	return slices.ContainsFunc(slices.Collect(maps.Keys(t.Config.Harness)), func(h string) bool { return t.Config.Boxed(repo, h) })
}

// schedule says how each of wants, the machine's, stands, and starts the first that may be, when nothing runs there.
func (t *tending) schedule(machine string, wants []want) error {
	slices.SortFunc(wants, func(a, b want) int {
		first := func(x, y bool) int { // a true one
			switch {
			case x == y:
				return 0
			case x:
				return -1
			}
			return 1
		}
		return cmp.Or(first(a.demanded, b.demanded), first(a.Repo == "", b.Repo == ""),
			cmp.Compare(a.Environment, b.Environment), cmp.Compare(a.Repo, b.Repo))
	})
	at := t.place(machine)
	now, busy, err := t.underWay(at)
	if err != nil {
		return err
	}
	full := ""
	if machine == "" {
		full = t.full()
	}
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
		case !w.demanded && full != "":
			img.State, t.out.Disk = vocab.ImageHeld, full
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
// no word was killed, by a restart perhaps: it failed.
func (t *tending) underWay(at place) (now running, busy bool, err error) {
	release, err := at.try()
	if errors.Is(err, filelock.ErrHeld) {
		now, _ = at.get()
		return now, true, nil
	}
	if err != nil {
		return now, false, err
	}
	defer release()
	now, ok := at.get()
	if !ok {
		return now, false, nil
	}
	if t.awaited(now) {
		return now, true, nil
	}
	if err := t.died(at); err != nil {
		return now, false, err
	}
	return now, false, at.clear()
}

// start starts the preparation now, keeping it as failed when it cannot.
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

// full is why the disk has no room to prepare ahead, "" when it has.
func (t *tending) full() string {
	floor := t.Config.Prepare.MinFreeGB
	if floor == 0 {
		return ""
	}
	free, err := t.Free()
	if err != nil {
		return fmt.Sprintf("the free disk space is not known: %v", err)
	}
	if free >= uint64(floor)*gb {
		return ""
	}
	return fmt.Sprintf("%d GB of disk are free, prepare.min_free_gb is %d", free/gb, floor)
}

// prune removes the images that have been of no use for [prepare] keep_unused, and keeps since when the others are.
func (t *tending) prune(ctx context.Context) {
	file := filepath.Join(t.Dir, "unused.json")
	since := map[string]time.Time{}
	read(file, &since)
	unused, err := t.unused(ctx)
	if err != nil {
		t.warn("no image is removed: %v", err)
		return
	}
	kept := map[string]time.Time{}
	for _, name := range unused {
		from, ok := since[name]
		if !ok {
			from = t.Now()
		}
		kept[name] = from
		if t.Now().Sub(from) < time.Duration(t.Config.Prepare.KeepUnused) {
			continue
		}
		before, freeErr := t.Free()
		removed, err := t.stock.Remove(ctx, name)
		if err != nil {
			t.warn("%s, unused, is not removed: %v", name, err)
			continue
		}
		if !removed {
			continue
		}
		delete(kept, name)
		line := fmt.Sprintf("removed %s, unused since %s", name, from.UTC().Format("2006-01-02 15:04 UTC"))
		if after, err := t.Free(); err == nil && freeErr == nil {
			line += fmt.Sprintf(": %.1f GB freed, %.1f GB free", float64(max(after, before)-before)/gb, float64(after)/gb)
		}
		t.out.Removed = append(t.out.Removed, line)
	}
	if err := write(file, kept); err != nil {
		t.warn("%v", err)
	}
}

// unused is the images that no run can start from any more, with no guest: a base that no environment has, and a template
// whose project no longer works in a vm here, or has its current one made. An err is that this cannot be told.
func (t *tending) unused(ctx context.Context) ([]string, error) {
	bases := map[string]bool{}
	var vms []string
	for _, name := range slices.Sorted(maps.Keys(t.Config.Environment)) {
		if t.Config.Environment[name].Kind != config.KindVM {
			continue
		}
		base, _, err := t.image(ctx, vocab.Unprepared{Environment: name}, &t.stock)
		if err != nil {
			return nil, err // it may be the environment of any image
		}
		bases[base], vms = true, append(vms, name)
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
		if _, err := os.ReadDir(t.Config.Projects.Root); err != nil {
			return nil, err // the project of any image may have its checkout there
		}
	}
	return out, nil
}

// used reports whether a run of repo in one of the environments vms may start from the template called name: it is the
// current one, or the one that serves until that is there. An older one is of no use meanwhile either, so its time
// goes on. What cannot be told is used.
func (t *tending) used(ctx context.Context, name, repo string, vms []string) bool {
	for _, env := range vms {
		if t.serves(repo) != env {
			if open, err := t.OpenRunIn(repo, env); err == nil && !open {
				continue
			}
		}
		current, ready, err := t.image(ctx, vocab.Unprepared{Environment: env, Repo: repo}, &t.stock)
		if err != nil || current == name {
			return true
		}
		if ready {
			continue
		}
		if serving, err := t.serving(env, repo, t.stock); err != nil || serving == name {
			return true
		}
	}
	return false
}
