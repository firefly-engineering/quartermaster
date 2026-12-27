package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/placement"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// ErrBusy is the error of a fresh dispatch that waits for a machine: some of its project's pool could
// take the run, and each of those is at its cap or does not answer.
var ErrBusy = errors.New(vocab.MachinesBusy)

// ErrElsewhere is every run that would go to another machine than this one, until one can.
var ErrElsewhere = errors.New("runs on another machine are not built yet: a fresh dispatch there " +
	"comes next (https://github.com/firefly-engineering/quartermaster/issues/727)")

// answerWait bounds asking a machine whether it answers.
const answerWait = 10 * time.Second

// destination is where a fresh dispatch goes.
type destination struct {
	machine string // the configured machine; "" is this one, with none configured to be it
	claimed string // the environment, as launch.claimed
	// chosen is true when package placement chose it.
	chosen bool
	// fits refuses the harness the run is to start on, when it says how the run is isolated and that
	// does not give the project what it needs.
	fits func(harness string) error
}

// place picks the machine and the isolation of the run j starts anew (ADR 0033). It holds no place
// there: the destination's hold does. claimed is the environment of a run sent back, which goes on where
// it is: its machine's cap alone is asked. The machine of a project with no pool, when none is configured
// to be this one, is this one, and the project's environment alone says the rest.
//
// A record with a checkout left goes back to the machine that has it, in the pool still or not, or
// nowhere: its agent needs that checkout, and no run moves between machines.
func (d Dispatcher) place(ctx context.Context, j job, claimed string) (destination, error) {
	cfg, rec := d.Config, j.rec
	out := destination{claimed: claimed, fits: func(string) error { return nil }}
	refuse := func(err error) (destination, error) {
		return destination{}, fmt.Errorf("%s: not dispatched: %w", rec.ID, err)
	}
	home, left := machineOf(cfg, rec), rec.WS != "" || rec.SpareWS != ""
	pool, want := cfg.Pool(j.repo), placement.Want{}
	if left {
		if _, ok := cfg.Machine[home]; !ok && home != "" {
			return refuse(fmt.Errorf("its run is on machine %q, and the configuration has no [machine.%s]", home, home))
		}
		pool = []string{home}
	}
	configured := pool[0] != ""
	if !configured && (j.back != nil || !cfg.Placed(j.repo)) {
		return out, nil
	}
	if j.back == nil {
		var err error
		if want, err = wants(cfg, d.Environment, j.repo, cfg.Isolations(j.repo)); err != nil {
			return refuse(err)
		}
		want.Harnesses = startable(cfg, j.repo, rec.Tier, want.Isolations)
		if configured {
			if want.Labels, err = d.labelNeeds(ctx, rec); err != nil {
				return refuse(fmt.Errorf("what it needs of a machine is not known: %w", err))
			}
		}
	}

	machines := make([]placement.Machine, len(pool))
	for i, name := range pool {
		machines[i] = cfg.Candidate(name)
	}
	if err := d.ask(ctx, machines, want); err != nil {
		return refuse(err)
	}
	if err := d.count(machines, rec); err != nil {
		return refuse(err)
	}
	choice, err := placement.Choose(machines, want)
	if none := (*placement.None)(nil); errors.As(err, &none) && none.Waits() {
		err = fmt.Errorf("%w: %w", ErrBusy, err)
	} else if err != nil && left {
		err = fmt.Errorf("it goes on where its checkout is: %w", err)
	}
	if err == nil && cfg.Machine[choice.Machine].Rex != "" {
		err = fmt.Errorf("machine %q: %w", choice.Machine, ErrElsewhere)
	}
	if err != nil {
		return refuse(err)
	}
	out.machine = choice.Machine
	if j.back != nil {
		return out, nil
	}
	out.chosen = true
	if choice.Isolation != "" {
		out.claimed = cfg.ClaimOf(j.repo, choice.Isolation)
		return out, nil
	}
	out.fits = func(harness string) error {
		on, err := wants(cfg, d.Environment, j.repo, []string{kindOf(cfg, j.repo, harness)})
		if err != nil {
			return err
		}
		on.Labels = want.Labels
		if _, unfit := on.Fit(cfg.Candidate(choice.Machine)); unfit != "" {
			return fmt.Errorf("%s: not dispatched: on harness %s, %s", rec.ID, harness, unfit)
		}
		return nil
	}
	return out, nil
}

// hold takes a place on the configured machine called name, which place chose for rec, until release is
// called. The runs there are counted again, under the machines' lock, as others may have come since:
// when they fill it rec waits (ErrBusy), whatever another machine has free, and chooses anew when it is
// dispatched again.
func (d Dispatcher) hold(ctx context.Context, name string, rec *record.Record) (release func(), err error) {
	at := []placement.Machine{d.Config.Candidate(name)}
	if at[0].Max <= 0 {
		return func() {}, nil
	}
	unlock, err := d.Engine.LockMachines(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: not dispatched: %w", rec.ID, err)
	}
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	if err := d.count(at, rec); err != nil {
		return nil, fmt.Errorf("%s: not dispatched: %w", rec.ID, err)
	}
	if _, err := placement.Choose(at, placement.Want{}); err != nil {
		return nil, fmt.Errorf("%s: not dispatched: %w: %w", rec.ID, ErrBusy, err)
	}
	if err := d.unchanged(rec); err != nil {
		return nil, err
	}
	return unlock, nil
}

// machineOf is the machine of rec's run: the one it was claimed on, or this one.
func machineOf(cfg config.Config, rec *record.Record) string {
	return cmp.Or(rec.Machine, cfg.MainMachine())
}

// wants is what a run of repo that accepts isolations asks of a machine by its project.
func wants(cfg config.Config, envs environment.Environments, repo string, isolations []string) (placement.Want, error) {
	w := placement.Want{Needs: cfg.Projects.Project(repo).Needs, Isolations: isolations, Allows: map[string]environment.Allows{}}
	for _, kind := range isolations {
		a, err := allowed(cfg, envs, repo, kind)
		if err != nil {
			return placement.Want{}, err
		}
		w.Allows[kind] = a
	}
	return w, nil
}

// startable is the harnesses a run of repo of tier may start on in each of isolations, by "" with none
// (placement.Want.Harnesses): those with a channel the tier may use inside the project's perimeter, and
// in a boundary only those that can run in one. A kind left with none has no entry: the channel's
// resolution says what is wrong.
func startable(cfg config.Config, repo, tier string, isolations []string) map[string][]string {
	from := slices.IndexFunc(cfg.Models, func(m config.Model) bool { return m.Name == cfg.MinimumFor(tier) })
	if from < 0 {
		return nil
	}
	if len(isolations) == 0 {
		isolations = []string{""}
	}
	all, out := harnessesOf(cfg, repo, cfg.Models[from:]), map[string][]string{}
	for _, kind := range isolations {
		can := slices.DeleteFunc(slices.Clone(all), func(h string) bool {
			return kind != "" && kind != config.KindHost && !cfg.Boxable(h)
		})
		if len(can) > 0 {
			out[kind] = can
		}
	}
	return out
}

// RunAccounts is the accounts a fresh dispatch of the project or owner table repo may draw on: those of
// its perimeter that can work in every isolation some machine of its pool would give its runs, so an
// account's quota is judged for the runs it can take, and that have a harness one of those machines
// starts runs on. An issue's own needs are not known here.
func RunAccounts(cfg config.Config, envs environment.Environments, repo string) []string {
	accepted := cfg.Isolations(repo)
	want, err := wants(cfg, envs, repo, accepted)
	if err != nil {
		return cfg.RunAccounts(repo, accepted)
	}
	var given []string
	on := map[string]bool{} // the accounts of the harnesses there
	for _, name := range cfg.Pool(repo) {
		m := cfg.Candidate(name)
		if isolation, unfit := want.Fit(m); unfit == "" {
			given = append(given, isolation)
			for _, h := range m.Harnesses {
				on[cfg.Harness[h].AccountName()] = true
			}
		}
	}
	if given == nil {
		return cfg.RunAccounts(repo, accepted)
	}
	return slices.DeleteFunc(cfg.RunAccounts(repo, given), func(a string) bool { return !on[a] })
}

// RunEnvironment is the environment a fresh dispatch of the project or owner table repo would be claimed
// in, as its record keeps it, when every machine of its pool that could take it gives the same; else the
// one the project names, "" for none. An issue's own needs are not known here.
func RunEnvironment(cfg config.Config, envs environment.Environments, repo string) string {
	named, _ := cfg.EnvironmentOf(repo)
	want, err := wants(cfg, envs, repo, cfg.Isolations(repo))
	if err != nil || len(want.Isolations) == 0 || !cfg.Placed(repo) {
		return named
	}
	claims := map[string]bool{}
	for _, name := range cfg.Pool(repo) {
		if isolation, unfit := want.Fit(cfg.Candidate(name)); unfit == "" {
			claims[cfg.ClaimOf(repo, isolation)] = true
		}
	}
	if len(claims) == 1 {
		for claim := range claims {
			return claim
		}
	}
	return named
}

// unplaceable is why no machine of the pool of the project or owner table repo could ever take its
// runs on harness, which matters only when nothing else says how they are isolated, or would give them a
// vm, in which none runs yet; nil when neither.
func unplaceable(cfg config.Config, envs environment.Environments, repo, harness string) error {
	isolations, on := cfg.Isolations(repo), ""
	if isolations == nil {
		isolations, on = []string{kindOf(cfg, repo, harness)}, "on harness "+harness+", "
	}
	want, err := wants(cfg, envs, repo, isolations)
	if err != nil {
		return err
	}
	var machines []placement.Machine
	for _, name := range cfg.Pool(repo) {
		machines = append(machines, cfg.Candidate(name))
	}
	if _, err := placement.Choose(machines, want); err != nil {
		return fmt.Errorf("projects.%s: %s%w", strconv.Quote(repo), on, err)
	}
	for _, m := range machines {
		if isolation, _ := want.Fit(m); isolation == config.KindVM {
			return fmt.Errorf("projects.%s: %s would isolate its runs by %s: %w", strconv.Quote(repo), m, isolation, environment.ErrNoRuns)
		}
	}
	return nil
}

// unstartable is why no machine of the pool of the project or owner table repo could ever take its runs
// of some tier, for want of a harness; nil when each tier has one.
func unstartable(cfg config.Config, envs environment.Environments, repo string) error {
	want, err := wants(cfg, envs, repo, cfg.Isolations(repo))
	if err != nil {
		return err
	}
	var machines []placement.Machine
	for _, name := range cfg.Pool(repo) {
		machines = append(machines, cfg.Candidate(name))
	}
	for _, tier := range slices.Sorted(maps.Keys(cfg.TierMinimum)) {
		want.Harnesses = startable(cfg, repo, tier, want.Isolations)
		if _, err := placement.Choose(machines, want); err != nil {
			return fmt.Errorf("projects.%s: at tier %s, %w", strconv.Quote(repo), tier, err)
		}
	}
	return nil
}

// labelNeeds is what the labels of rec's issue add to its project's needs, those of every member's for
// a batch, which one agent works on one machine, but the finished ones'.
func (d Dispatcher) labelNeeds(ctx context.Context, rec *record.Record) ([]string, error) {
	prefix := d.Config.Dispatch.NeedsLabelPrefix
	if prefix == "" {
		return nil, nil
	}
	of := []*record.Record{rec}
	if rec.Kind == record.KindBatch {
		members, err := d.store().List(record.InBatch(rec.ID))
		if err != nil {
			return nil, err
		}
		for _, m := range members {
			if m.Open() {
				of = append(of, m)
			}
		}
	}
	var labels []string
	for _, r := range of {
		l, err := labelsOf(ctx, d.Tracker, r)
		if err != nil {
			return nil, err
		}
		labels = append(labels, l...)
	}
	return vocab.Needs(labels, prefix), nil
}

// ask sets which of machines answer, all at once: this one does, and one that could not take a run
// that wants want is not asked. The error is ctx's.
func (d Dispatcher) ask(ctx context.Context, machines []placement.Machine, want placement.Want) error {
	var wg sync.WaitGroup
	for i := range machines {
		m := &machines[i]
		host := d.Config.Machine[m.Name].Rex
		if _, unfit := want.Fit(*m); host == "" || unfit != "" {
			continue
		}
		wg.Go(func() {
			asking, cancel := context.WithTimeout(ctx, answerWait)
			defer cancel()
			_, err := d.client().On(host).WorkspaceList(asking)
			m.Answers = err == nil
		})
	}
	wg.Wait()
	return ctx.Err()
}

// count sets the runs with an agent running on each of machines, but for rec's own. With no cap on any
// it reads nothing.
func (d Dispatcher) count(machines []placement.Machine, rec *record.Record) error {
	if !slices.ContainsFunc(machines, func(m placement.Machine) bool { return m.Max > 0 }) {
		return nil
	}
	running, err := d.store().List(func(r *record.Record) bool { return r.ID != rec.ID && r.AgentRunning() })
	if err != nil {
		return fmt.Errorf("the runs of its machines could not be counted: %w", err)
	}
	for i := range machines {
		for _, r := range running {
			if worksOn(d.Config, r) == machines[i].Name {
				machines[i].Running = append(machines[i].Running, r.ID)
			}
		}
	}
	return nil
}

// worksOn is the name of the machine the agent of r, a fresh dispatch's, works on: its run's, or this
// one for a reviewer, which never leaves it, and for a run whose machine is configured no longer, as by
// that name: it holds a place somewhere, and is not to be forgotten.
func worksOn(cfg config.Config, r *record.Record) string {
	name := machineOf(cfg, r)
	if _, ok := cfg.Machine[name]; !ok || r.Phase == record.PhaseReview {
		return cfg.MainMachine()
	}
	return name
}
