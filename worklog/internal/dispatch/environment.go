package dispatch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// ErrFull is the error of a fresh dispatch into an environment at its cap, which is only read when no
// machine is configured to be this one (config.Config.Machined).
var ErrFull = errors.New(vocab.EnvironmentFull)

// fullError is ErrFull of the environment it names, which bosun reads in its text.
type fullError string

func (e fullError) Error() string        { return vocab.EnvironmentAtCap(string(e)) }
func (e fullError) Is(target error) bool { return target == ErrFull }

// Boxed reports whether the agent of r works inside a boundary: a fresh dispatch's, whose
// checkout says the project, by config.Config.Place. A session's never does. cfg is the whole
// configuration: a caller with a part of it is given this function over the whole instead.
func Boxed(cfg config.Config, r *record.Record) bool {
	return r.WS != "" && placeOf(cfg, r).Boxed(r.Harness)
}

// Published reports whether the run of r is one that reports, and is collected, reviewed and published
// from outside: a sandboxed one (Boxed), and one on another machine than this, however it is isolated
// there, as only this one publishes. The agent of any other publishes its own work.
func Published(cfg config.Config, r *record.Record) bool {
	return Boxed(cfg, r) || Away(cfg, r, r.WS)
}

// Away reports whether ws, the checkout of r's run or its spare one, is on another machine than this one:
// its path is then no path here. It is asked of the checkout, as either may be left without the other; ""
// is on none.
func Away(cfg config.Config, r *record.Record, ws string) bool {
	return ws != "" && cfg.Elsewhere(r.Machine)
}

// PaneAway reports whether r's pane is on another machine than this one, whose rex server alone knows it,
// as the launch that started its agent recorded.
func PaneAway(cfg config.Config, r *record.Record) bool {
	return r.Pane != "" && cfg.Elsewhere(r.PaneMachine)
}

// placeOf is where the run of r, a fresh dispatch's, works.
func placeOf(cfg config.Config, r *record.Record) config.Place {
	return cfg.Place(CheckoutAt(r.WS).Repo, r.Environment)
}

// configured refuses the environment called name when cfg has none.
func configured(cfg config.Config, name string) error {
	if _, ok := cfg.Environment[name]; !ok {
		return fmt.Errorf("the configuration has no [environment.%s]: %w", name, environment.ErrNone)
	}
	return nil
}

// Unfit is why a new run of repo on harness cannot work where it would, nil when it can: its
// environment, one of envs, is not configured, or does not allow what the project needs. The harness matters only for a project with no environment, named or by default.
func Unfit(cfg config.Config, envs environment.Environments, repo, harness string) error {
	if place := cfg.Place(repo, ""); place.Named() {
		if err := configured(cfg, place.Name); err != nil {
			return err
		}
	}
	return lacking(cfg, envs, repo, harness)
}

// lacking is what of a project's needs the place a run of repo on harness works in does not give, nil
// for none, on this machine with none configured.
func lacking(cfg config.Config, envs environment.Environments, repo, harness string) error {
	place := cfg.Place(repo, "")
	kind := place.Kind(harness)
	where := fmt.Sprintf("its environment %q, of kind %s,", place.Name, kind)
	if !place.Named() {
		where = "the sandbox of harness " + harness
	}
	allows, err := allowed(cfg, envs, repo, kind)
	if err != nil {
		return err
	}
	here := cfg.Candidate("").Capabilities
	needs := cfg.Projects.Project(repo).Needs
	if lacks := environment.Lacks(needs, here, "", allows); len(lacks) > 0 {
		return fmt.Errorf("projects.%s needs %s, which this machine is not known to have: declare it in the capabilities of a [machine.<name>]",
			strconv.Quote(repo), strings.Join(lacks, ", "))
	}
	if lacks := environment.Lacks(needs, here, kind, allows); len(lacks) > 0 {
		return fmt.Errorf("projects.%s needs %s, which %s does not allow: name an environment that does",
			strconv.Quote(repo), strings.Join(lacks, ", "), where)
	}
	return nil
}

// allowed is what an environment of kind lets a new run of repo do.
func allowed(cfg config.Config, envs environment.Environments, repo, kind string) (environment.Allows, error) {
	switch {
	case kind == config.KindHost:
		return environment.Host, nil
	case envs == nil:
		return environment.Allows{}, nil
	}
	e, err := envs.For(environment.Placed{Checkout: environment.Checkout{Repo: repo}, Claimed: cfg.ClaimOf(repo, kind)})
	if err != nil {
		return environment.Allows{}, err
	}
	return e.Allows(), nil
}

// CheckEnvironments is what cfg's environments and machines lack: each environment a key its kind needs,
// and each configured project or owner whose runs would lack a need, on any harness its work
// may use when nothing says how they are isolated. With a default environment, a repo that no table covers is
// checked as one that is.
func CheckEnvironments(cfg config.Config, envs environment.Environments) []error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(cfg.Environment)) {
		if e := cfg.Environment[name]; len(e.Missing()) > 0 {
			errs = append(errs, fmt.Errorf("environment %q, of kind %s, lacks %s", name, e.Kind, strings.Join(e.Missing(), ", ")))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Machine)) {
		if m := cfg.Machine[name]; m.Rex != "" && m.WorkspaceRoot == "" {
			errs = append(errs, noRoot(name))
		}
	}
	keys := cfg.Projects.Keys()
	if cfg.Projects.Environment != nil {
		keys = append(keys, config.AnyRepo)
	}
	for _, key := range keys {
		harnesses := []string{""}
		if cfg.Isolations(key) == nil {
			harnesses = harnessesOf(cfg, key, cfg.Models)
		}
		before := len(errs)
		for _, h := range harnesses {
			check := lacking
			if cfg.Placed(key) {
				check = unplaceable
			}
			if err := check(cfg, envs, key, h); err != nil {
				errs = append(errs, err)
			}
		}
		if cfg.Placed(key) && len(errs) == before {
			if err := unstartable(cfg, envs, key); err != nil {
				errs = append(errs, err)
			}
		}
		if key == config.AnyRepo {
			for i, err := range errs[before:] {
				errs[before+i] = fmt.Errorf("a repo that no [projects] table covers (\"*/*\" here), in the default environment %s: %w", quoted(cfg.Projects.Environment), err)
			}
		}
	}
	return errs
}

// quoted is names, for a reader.
func quoted(names []string) string {
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = strconv.Quote(name)
	}
	return strings.Join(out, " or ")
}

// harnessesOf is the harnesses with a channel of models inside the perimeter of repo, sorted.
func harnessesOf(cfg config.Config, repo string, models []config.Model) []string {
	allowed := cfg.AllowedAccounts(repo)
	var out []string
	for _, m := range models {
		for _, ch := range m.Channels {
			if allowed[cfg.Harness[ch.Harness].AccountName()] {
				out = append(out, ch.Harness)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// worksIn is the name of the environment the agent of r, a fresh dispatch's, works in: its run's
// (config.Place), or, for a reviewer, the one that reviews it.
func worksIn(cfg config.Config, r *record.Record) string {
	name := placeOf(cfg, r).Name
	if r.Phase == record.PhaseReview {
		return cfg.ReviewEnvironment(name)
	}
	return name
}

// admit refuses a fresh dispatch of rec, as the dispatch read it, into the environment called name
// when it has as many runs with an agent running in it as its cap (ErrFull). The count holds until release is called: a
// capped environment's dispatches are made one at a time, under a lock of the environment's own
// (spec §7), so two never take the last place. Nothing else takes that lock, as nothing else is
// refused at the cap. The wait for it may be long, so rec is read again: one that can no longer be
// claimed, or whose agent or checkout is another by now, is refused.
func (d Dispatcher) admit(ctx context.Context, name string, rec *record.Record) (release func(), err error) {
	id := rec.ID
	env := d.Config.Environment[name]
	if env.Max <= 0 {
		return func() {}, nil
	}
	unlock, err := d.Engine.LockEnvironment(ctx, name)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	running, err := d.store().List(func(r *record.Record) bool {
		return r.ID != id && r.AgentRunning() && worksIn(d.Config, r) == name
	})
	if err != nil {
		return nil, fmt.Errorf("%s: not dispatched: the runs of environment %q could not be counted: %w", id, name, err)
	}
	if len(running) >= env.Max {
		ids := make([]string, len(running))
		for i, r := range running {
			ids[i] = "^" + r.ID
		}
		return nil, fmt.Errorf("%s: not dispatched: %w (%d/%d): %s",
			id, fullError(name), len(running), env.Max, strings.Join(ids, ", "))
	}
	if err := d.unchanged(rec); err != nil {
		return nil, err
	}
	return unlock, nil
}

// unchanged refuses rec, as a dispatch read it before it waited for a lock, when it can no longer be
// claimed or its agent or checkout is another by now.
func (d Dispatcher) unchanged(rec *record.Record) error {
	now, err := d.store().Get(rec.ID)
	if err != nil {
		return err
	}
	if err := d.store().CheckClaim(now); err != nil {
		return fmt.Errorf("not dispatched: %w", err)
	}
	if now.Pane != rec.Pane || now.PaneMachine != rec.PaneMachine || now.WS != rec.WS {
		return fmt.Errorf("%s: not dispatched: its agent or checkout changed meanwhile: dispatch it again", rec.ID)
	}
	return nil
}
