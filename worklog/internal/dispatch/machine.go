package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/placement"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// ErrBusy is the error of a fresh dispatch that waits for a machine: some of its project's pool could
// take the run, and each of those is at its cap, does not answer or fails its preflight.
var ErrBusy = errors.New(vocab.MachinesBusy)

// ErrHomeBusy is ErrBusy of a run that goes on where its checkout is, and so waits for that machine alone.
var ErrHomeBusy = errors.New(vocab.CheckoutMachineBusy)

// ErrElsewhere is a run that would be isolated on another machine than this one as nothing there does.
var ErrElsewhere = errors.New("a run on another machine works in a playpen or on its bare host")

// destination is where a fresh dispatch goes.
type destination struct {
	machine string // the configured machine; "" is this one, with none configured to be it
	claimed string // the environment, as launch.claimed
	// without is what the machine declares and lacks, as launch.without.
	without map[string]string
	// chosen is true when package placement chose it.
	chosen bool
	// fits refuses the harness the run is to start on, when it says how the run is isolated and that
	// does not give the project what it needs, or is at its cap on the machine.
	fits func(harness string) error
	// release gives up the run's place on the machine, which place holds: at its claim, which counts
	// from then, or when the dispatch fails.
	release func()
}

// place picks the machine and the isolation of the run j starts anew (ADR 0033), and
// holds its place there: the runs are counted, and the choice made, under the locks of the machines that
// could take it, of which the chosen one's alone is kept, until the destination's release. Which machines
// answer, and what they lack, is asked before, as that may take long. claimed is the environment of a run sent back, which goes on where
// it is: its machine's Max alone is asked, not the cap of its isolation, and not even that when the publisher
// sends it back. The machine of a project with no pool, when none is configured
// to be this one, is this one, and the project's environment alone says the rest, unless it names several.
//
// A record with a checkout left goes back to the machine that has it, in the pool still or not, or
// nowhere: its agent needs that checkout, and no run moves between machines.
func (d Dispatcher) place(ctx context.Context, j job, claimed string) (_ destination, err error) {
	cfg, rec := d.Config, j.rec
	out := destination{claimed: claimed, fits: func(string) error { return nil }, release: func() {}}
	refuse := func(err error) (destination, error) {
		return destination{}, fmt.Errorf("%s: not dispatched: %w", rec.ID, err)
	}
	home, left := machineOf(cfg, rec.Machine), rec.WS != "" || rec.SpareWS != ""
	pool, want := cfg.Pool(j.repo), placement.Want{}
	if left {
		if _, ok := cfg.Machine[home]; !ok && home != "" {
			return refuse(notConfigured(home))
		}
		if j.back.byPublisher() {
			// Under the run lock, which no machine's lock is taken under, and not refused at the cap (spec §7).
			out.machine = home
			return out, nil
		}
		pool = []string{home}
	}
	configured := pool[0] != ""
	runs := cfg.NewRuns(j.repo)
	unsandboxed := func() error { return refuseUnsandboxed(cfg, j.repo, left, home) }
	if j.back == nil && refusesAll(cfg, runs, rec.Tier) {
		return refuse(unsandboxed())
	}
	if !configured && (j.back != nil || !cfg.Placed(j.repo)) {
		return out, nil
	}
	if j.back == nil {
		if want, err = wants(cfg, d.Environment, j.repo, runs.Isolations); err != nil {
			return refuse(err)
		}
		want.Harnesses = startable(cfg, runs, rec.Tier)
		if configured {
			if want.Labels, err = d.labelNeeds(ctx, rec); err != nil {
				return refuse(fmt.Errorf("what it needs of a machine is not known: %w", err))
			}
		}
	}

	busy := ErrBusy
	if left {
		busy = ErrHomeBusy
	}
	machines := candidates(cfg, pool)
	if j.back != nil { // no kind's cap is asked of it, so none has it wait for a lock or count the runs
		for i := range machines {
			machines[i].MaxBy = nil
		}
	}
	if err := d.ask(ctx, j, claimed, machines, want); err != nil {
		return refuse(err)
	}
	held, err := d.lock(ctx, machines, want, rec)
	if err != nil {
		return destination{}, err
	}
	defer func() {
		if err != nil {
			held.release("")
		}
	}()
	if err := d.count(machines, rec); err != nil {
		return refuse(err)
	}
	choice, err := placement.Choose(machines, want)
	if none := (*placement.None)(nil); errors.As(err, &none) && none.Waits() {
		err = fmt.Errorf("%w: %w", busy, err)
	} else if err != nil {
		if left {
			err = fmt.Errorf("it goes on where its checkout is: %w", err)
		}
		err = errors.Join(err, unhanded(cfg, machines, want))
		if j.back == nil && runs.Bounded {
			// Said only when the run would have fitted unsandboxed.
			accepted := runs.Accepted()
			bare, berr := wants(cfg, d.Environment, j.repo, accepted.Isolations)
			bare.Harnesses, bare.Labels = startable(cfg, accepted, rec.Tier), want.Labels
			if berr == nil && slices.ContainsFunc(machines, func(m placement.Machine) bool { _, unfit := bare.Fit(m); return unfit == "" }) {
				err = errors.Join(err, unsandboxed())
			}
		}
	} else if j.back == nil { // a run that goes on is isolated there already
		err = builtOn(cfg, choice.Machine, choice.Isolation)
	}
	if err != nil {
		return refuse(err)
	}
	held.release(choice.Machine)
	out.machine, out.release = choice.Machine, func() { held.release("") }
	chosen := machines[slices.IndexFunc(machines, func(m placement.Machine) bool { return m.Name == choice.Machine })]
	out.without = chosen.Missing
	if j.back != nil {
		return out, nil
	}
	out.chosen = true
	if choice.Isolation != "" {
		out.claimed = cfg.ClaimOf(j.repo, choice.Isolation)
		return out, nil
	}
	out.fits = func(harness string) error {
		kind := cfg.Place(j.repo, "").Kind(harness)
		on, err := wants(cfg, d.Environment, j.repo, []string{kind})
		if err != nil {
			return err
		}
		on.Labels = want.Labels
		if _, unfit := on.Fit(cfg.Candidate(choice.Machine)); unfit != "" {
			return fmt.Errorf("%s: not dispatched: on harness %s, %s", rec.ID, harness, unfit)
		}
		// The choice knew no kind to ask the cap of. The machine is held since, so its runs are as counted.
		if _, full := chosen.Room(kind); full != "" {
			return fmt.Errorf("%s: not dispatched: %w: on harness %s, %s", rec.ID, busy, harness, full)
		}
		return nil
	}
	return out, nil
}

// builtOn refuses a run that would be isolated as isolation, "" for as its harness says, on the machine
// called name, when that is another one and the isolation is not built there, or not one the project accepts by
// name: the developer's own files and logins are within the reach of an agent on the bare host.
func builtOn(cfg config.Config, name, isolation string) error {
	if !cfg.Elsewhere(name) || slices.Contains(config.BuiltElsewhere(), isolation) {
		return nil
	}
	if isolation == "" {
		return fmt.Errorf("machine %q: %w: say which with isolation = [%q] or [%q] on the project", name, ErrElsewhere, config.KindPlaypen, config.KindHost)
	}
	return fmt.Errorf("machine %q would isolate it by %s: %w", name, isolation, ErrElsewhere)
}

// unhanded says of each harness that a run which wants want could start on, but for its being one that
// cannot be handed its tokens on another machine, why, when one of machines is; nil for none.
func unhanded(cfg config.Config, machines []placement.Machine, want placement.Want) error {
	if !slices.ContainsFunc(machines, func(m placement.Machine) bool { return cfg.Elsewhere(m.Name) }) {
		return nil
	}
	var why []error
	said := map[string]bool{}
	for _, kind := range config.BuiltElsewhere() {
		for _, h := range want.Harnesses[kind] {
			if err := cfg.CanGoElsewhere(h, kind); err != nil && !said[err.Error()] {
				why, said[err.Error()] = append(why, err), true
			}
		}
	}
	return errors.Join(why...)
}

// machineLocks are the locks held of the configured machines, by their names.
type machineLocks map[string]func()

// release lets go of every lock but the one of the machine called but.
func (l machineLocks) release(but string) {
	for name, unlock := range l {
		if name != but {
			unlock()
			delete(l, name)
		}
	}
}

// lock takes the lock of each of machines that could take a run that wants want and has a cap on it, for the
// count of its runs to stand. They are taken in the order of their names, so two dispatches never wait
// for each other. The wait may be long, so rec is read again after it (unchanged).
func (d Dispatcher) lock(ctx context.Context, machines []placement.Machine, want placement.Want, rec *record.Record) (_ machineLocks, err error) {
	var names []string
	for _, m := range machines {
		if isolation, unfit := want.Fit(m); unfit == "" && m.Capped(isolation) {
			names = append(names, m.Name)
		}
	}
	slices.Sort(names)
	held := machineLocks{}
	defer func() {
		if err != nil {
			held.release("")
		}
	}()
	for _, name := range names {
		if held[name], err = d.Engine.LockMachine(ctx, name); err != nil {
			delete(held, name)
			return nil, fmt.Errorf("%s: not dispatched: %w", rec.ID, err)
		}
	}
	if len(names) > 0 {
		if err := d.unchanged(rec); err != nil {
			return nil, err
		}
	}
	return held, nil
}

// machineOf is the machine of a run whose record keeps recorded: that one, or this one for none.
func machineOf(cfg config.Config, recorded string) string {
	return cmp.Or(recorded, cfg.MainMachine())
}

// candidates is the machines called names, as they are with nothing running (config.Config.Candidate).
func candidates(cfg config.Config, names []string) []placement.Machine {
	out := make([]placement.Machine, len(names))
	for i, name := range names {
		out[i] = cfg.Candidate(name)
	}
	return out
}

// taker is a machine that could take a run, and the isolation the run would get there.
type taker struct {
	placement.Machine
	isolation string
}

// takers is the machines of the pool of the project or owner table repo that could take a run that
// wants want, whatever runs there, in the pool's order.
func takers(cfg config.Config, repo string, want placement.Want) []taker {
	var out []taker
	for _, m := range candidates(cfg, cfg.Pool(repo)) {
		if isolation, unfit := want.Fit(m); unfit == "" {
			out = append(out, taker{m, isolation})
		}
	}
	return out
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

// refusesAll reports whether the identity of the project runs is of has each new run of tier refused: every
// isolation, or else every harness, that it could have would leave the agent unsandboxed.
func refusesAll(cfg config.Config, runs config.NewRuns, tier string) bool {
	if !runs.Bounded || len(runs.Isolations) > 0 {
		return false
	}
	// With no harness the run may start on at all, the channel's resolution says what is wrong.
	return runs.None() || len(startable(cfg, runs, tier)) == 0 && len(startable(cfg, runs.Accepted(), tier)) > 0
}

// refuseUnsandboxed is the refusal of a new run of repo, a project with an identity, whose agent would be unsandboxed: it
// works in the shell of its machine's user, whose GitHub login is the default one. left is a record with a
// checkout on the machine called home, which no session here can use when that is another one.
func refuseUnsandboxed(cfg config.Config, repo string, left bool, home string) error {
	out := fmt.Sprintf("have its runs sandboxed, or dispatch it in %s mode", Session)
	if left && cfg.Elsewhere(home) {
		out = fmt.Sprintf("have its runs sandboxed: its checkout is on machine %q, and it goes on there once that machine offers %[2]q and the project's isolation accepts it. "+
			"To start over without that work, drop the record, and reopen it once refresh has removed the checkout", home, config.KindPlaypen)
	}
	return fmt.Errorf("the work of %s is identity %s's, and an unsandboxed agent would do it as the default GitHub login of its machine: %s",
		repo, cfg.Projects.Project(repo).IdentityName(), out)
}

// startable is the harnesses a run of tier of the project runs is of may start on in each of its isolations,
// by "" with none (placement.Want.Harnesses): those with a channel the tier may use inside the project's
// perimeter, and that runs lets start there. A kind left with none has no entry: the channel's
// resolution says what is wrong.
func startable(cfg config.Config, runs config.NewRuns, tier string) map[string][]string {
	from := slices.IndexFunc(cfg.Models, func(m config.Model) bool { return m.Name == cfg.MinimumFor(tier) })
	if from < 0 {
		return nil
	}
	isolations := runs.Isolations
	if len(isolations) == 0 {
		isolations = []string{""}
	}
	all, out := harnessesOf(cfg, runs.Repo, cfg.Models[from:]), map[string][]string{}
	for _, kind := range isolations {
		can := slices.DeleteFunc(slices.Clone(all), func(h string) bool { return !runs.On(kind, h) })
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
	runs := cfg.NewRuns(repo)
	want, err := wants(cfg, envs, repo, runs.Isolations)
	if err != nil {
		return cfg.RunAccounts(repo, runs.Isolations)
	}
	var given []string
	on := map[string]bool{} // the accounts of the harnesses there
	for _, m := range takers(cfg, repo, want) {
		given = append(given, m.isolation)
		for _, h := range m.HarnessesIn(m.isolation) {
			if m.isolation != "" || runs.On("", h) {
				on[cfg.Harness[h].AccountName()] = true
			}
		}
	}
	if given == nil || len(on) == 0 && len(runs.Isolations) == 0 {
		// With none its dispatch is refused, which says why, as an empty list would not.
		return cfg.RunAccounts(repo, runs.Isolations)
	}
	return slices.DeleteFunc(cfg.RunAccounts(repo, given), func(a string) bool { return !on[a] })
}

// RunEnvironment is the environment a fresh dispatch of the project or owner table repo would be claimed
// in, as its record keeps it, when every machine of its pool that could take it gives the same. Else it is the
// one the project names, "" for none, or, of several, the one a run on this machine would get: what bosun
// learns of environments is of this machine. An issue's own needs are not known here (EnvironmentPerRun).
func RunEnvironment(cfg config.Config, envs environment.Environments, repo string) string {
	names, named := cfg.EnvironmentsOf(repo), ""
	if len(names) > 0 {
		named = names[0]
	}
	want, err := wants(cfg, envs, repo, cfg.NewRuns(repo).Isolations)
	if err != nil || len(want.Isolations) == 0 || !cfg.Placed(repo) {
		return named
	}
	var claims []string
	here := named
	for _, m := range takers(cfg, repo, want) {
		claim := cfg.ClaimOf(repo, m.isolation)
		if !slices.Contains(claims, claim) {
			claims = append(claims, claim)
		}
		if len(names) > 1 && !cfg.Elsewhere(m.Name) {
			here = claim
		}
	}
	if len(claims) == 1 {
		return claims[0]
	}
	return here
}

// EnvironmentPerRun reports whether the fresh dispatches of the project or owner table repo may be claimed in different
// environments, by the machine, the issue's labels and the tier: RunEnvironment then speaks for no one run. That takes no
// list of environments: beside a named vm, `isolation` may accept the default playpen. The dispatch looks at the
// environment that it chooses, and waits when that fails its preflight. With no machine configured it does not, so this is false.
func EnvironmentPerRun(cfg config.Config, envs environment.Environments, repo string) bool {
	want, err := wants(cfg, envs, repo, cfg.NewRuns(repo).Isolations)
	if err != nil || !cfg.Machined(repo) {
		return false
	}
	claims := map[string]bool{}
	for _, m := range candidates(cfg, cfg.Pool(repo)) {
		for _, kind := range want.Could(m) {
			claims[cfg.ClaimOf(repo, kind)] = true
		}
	}
	return len(claims) > 1
}

// unplaceable is why no machine of the pool of the project or owner table repo could ever take its
// runs on harness, which matters only when nothing else says how they are isolated; nil when one could.
func unplaceable(cfg config.Config, envs environment.Environments, repo, harness string) error {
	isolations, on := cfg.Isolations(repo), ""
	if isolations == nil {
		isolations, on = []string{cfg.Place(repo, "").Kind(harness)}, "on harness "+harness+", "
	}
	want, err := wants(cfg, envs, repo, isolations)
	if err != nil {
		return err
	}
	if _, err := placement.Choose(candidates(cfg, cfg.Pool(repo)), want); err != nil {
		return fmt.Errorf("projects.%s: %s%w", strconv.Quote(repo), on, err)
	}
	for _, m := range takers(cfg, repo, want) {
		isolation := m.isolation
		if cfg.Isolations(repo) == nil {
			isolation = ""
		}
		if err := builtOn(cfg, m.Name, isolation); err != nil {
			return fmt.Errorf("projects.%s: %w", strconv.Quote(repo), err)
		}
	}
	return nil
}

// Bare is a warning for each machine that a configured project's or owner's own needs leave to run its
// work on the bare host, though the project prefers a boundary the machine offers.
func Bare(cfg config.Config, envs environment.Environments) []string {
	var out []string
	for _, key := range cfg.Projects.Keys() {
		accepted := cfg.NewRuns(key).Isolations
		want, err := wants(cfg, envs, key, accepted)
		if err != nil {
			continue // CheckEnvironments says it
		}
		for _, m := range takers(cfg, key, want) {
			if m.isolation != config.KindHost {
				continue
			}
			for _, kind := range accepted[:slices.Index(accepted, config.KindHost)] {
				if slices.Contains(m.Capabilities, kind) {
					out = append(out, fmt.Sprintf("projects.%s: its runs on %s have no boundary: its isolation prefers %s to host, but %s there lacks %s, which it needs",
						strconv.Quote(key), m, kind, kind, strings.Join(environment.Lacks(want.Needs, m.Capabilities, kind, want.Allows[kind]), ", ")))
				}
			}
		}
	}
	return out
}

// unstartable is why no machine of the pool of the project or owner table repo could ever take its runs
// of some tier, for want of a harness; nil when each tier has one. As unplaceable, it takes what the project
// accepts: what its identity then refuses is a warning (Refused), as its sessions work.
func unstartable(cfg config.Config, envs environment.Environments, repo string) error {
	runs := cfg.NewRuns(repo).Accepted()
	want, err := wants(cfg, envs, repo, runs.Isolations)
	if err != nil {
		return err
	}
	machines := candidates(cfg, cfg.Pool(repo))
	for _, tier := range slices.Sorted(maps.Keys(cfg.TierMinimum)) {
		want.Harnesses = startable(cfg, runs, tier)
		if _, err := placement.Choose(machines, want); err != nil {
			return fmt.Errorf("projects.%s: at tier %s, %w", strconv.Quote(repo), tier, errors.Join(err, unhanded(cfg, machines, want)))
		}
	}
	return nil
}

// Refused is a warning for each configured project or owner whose identity has every fresh dispatch of some
// tier refused: nothing it accepts would sandbox the run, though it could work unsandboxed.
func Refused(cfg config.Config, envs environment.Environments) []string {
	var out []string
	for _, key := range cfg.Projects.Keys() {
		runs := cfg.NewRuns(key)
		if !runs.Bounded {
			continue
		}
		want, err := wants(cfg, envs, key, runs.Isolations)
		if err != nil {
			continue // CheckEnvironments says it
		}
		var tiers []string
		for _, tier := range slices.Sorted(maps.Keys(cfg.TierMinimum)) {
			refused := refusesAll(cfg, runs, tier)
			if !refused && cfg.Placed(key) {
				want.Harnesses = startable(cfg, runs, tier)
				_, err := placement.Choose(candidates(cfg, cfg.Pool(key)), want)
				refused = err != nil
			}
			if refused {
				tiers = append(tiers, tier)
			}
		}
		if len(tiers) > 0 {
			out = append(out, fmt.Sprintf("projects.%s: its fresh dispatches at tier %s are refused: its work is identity %s's, whose runs are never unsandboxed, and no machine and harness it accepts would sandbox them",
				strconv.Quote(key), strings.Join(tiers, ", "), cfg.Projects.Project(key).IdentityName()))
		}
	}
	return out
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

// ask sets which of machines answer and what each lacks (PreflightMachine), all at once, for the run j
// starts, which wants want, or goes on with claimed as: one that could not take it, or that it would be refused on, is not asked. This one always
// answers, and with no name nothing is declared of it: the launch says what it lacks. The error is ctx's.
func (d Dispatcher) ask(ctx context.Context, j job, claimed string, machines []placement.Machine, want placement.Want) error {
	var wg sync.WaitGroup
	for i := range machines {
		m := &machines[i]
		isolation, unfit := want.Fit(*m)
		if unfit != "" || m.Name == "" {
			continue
		}
		if away := d.Config.Elsewhere(m.Name); away && (d.Config.Machine[m.Name].WorkspaceRoot == "" || j.back == nil && builtOn(d.Config, m.Name, isolation) != nil) {
			continue // the configuration is at fault, and no wait mends it: the choice is refused
		}
		wg.Go(func() {
			in := ""
			switch away := d.Config.Elsewhere(m.Name); {
			case isolation != "" && (away || isolation != config.KindHost):
				in = d.Config.ClaimOf(j.repo, isolation)
			case away && j.back != nil:
				in = claimed
			}
			found := d.probe(ctx, m.Name, j.repo, in)
			m.Answers, m.Missing = found.Silent == nil, found.Missing
			if found.Broken != nil {
				m.Broken = found.Broken.Error()
			}
		})
	}
	wg.Wait()
	return ctx.Err()
}

// probe is PreflightMachine of the configured machine called name, for a run of repo claimed in claimed, where each
// harness must start too. "" is not known, or, on this machine, none.
func (d Dispatcher) probe(ctx context.Context, name, repo, claimed string) MachinePreflight {
	if d.Config.Elsewhere(name) {
		var claims []string
		if claimed != "" {
			claims = []string{claimed}
		}
		return preflightAway(ctx, d.Config, d.Environment, d.Host, name, d.Machines[name], repo, claims, false)
	}
	found := PreflightMachine(ctx, d.Config, d.Environment, d.Host, name, nil)
	if claimed != "" {
		found.start(ctx, d.Environment, environment.Placed{Checkout: environment.Checkout{Repo: repo}, Claimed: claimed},
			d.Config.Candidate(name).Harnesses, false)
	}
	return found
}

// count sets the runs with an agent running on each of machines, but for rec's own. With no cap on any
// it reads nothing.
func (d Dispatcher) count(machines []placement.Machine, rec *record.Record) error {
	if !slices.ContainsFunc(machines, func(m placement.Machine) bool { return m.Capped("") }) {
		return nil
	}
	running, err := d.store().List(func(r *record.Record) bool { return r.ID != rec.ID && r.AgentRunning() })
	if err != nil {
		return fmt.Errorf("the runs of its machines could not be counted: %w", err)
	}
	for i := range machines {
		for _, r := range running {
			if worksOn(d.Config, r) == machines[i].Name {
				machines[i].Running = append(machines[i].Running, placement.Run{ID: r.ID, Isolation: isolatedAs(d.Config, r)})
			}
		}
	}
	return nil
}

// worksOn is the name of the machine the agent of r, a fresh dispatch's, works on: its run's, or this
// one for a reviewer, which never leaves it, and for a run whose machine is configured no longer, as by
// that name: it holds a place somewhere, and is not to be forgotten.
func worksOn(cfg config.Config, r *record.Record) string {
	name := machineOf(cfg, r.Machine)
	if _, ok := cfg.Machine[name]; !ok || r.Phase == record.PhaseReview {
		return cfg.MainMachine()
	}
	return name
}

// isolatedAs is the kind of environment the agent of r, a fresh dispatch's, works in, whatever named it:
// playpen for a reviewer, and "" when its environment is no longer configured.
func isolatedAs(cfg config.Config, r *record.Record) string {
	if r.Phase == record.PhaseReview {
		return config.KindPlaypen
	}
	return placeOf(cfg, r).Kind(r.Harness)
}
