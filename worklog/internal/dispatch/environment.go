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
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm"
)

// ErrFull is the error of a fresh dispatch into an environment at its cap.
var ErrFull = errors.New(vocab.EnvironmentFull)

// Boxed reports whether the agent of r works inside a boundary: a fresh dispatch's, whose
// checkout says the project, by config.Config.Place. A session's never does. cfg is the whole
// configuration: a caller with a part of it is given this function over the whole instead.
func Boxed(cfg config.Config, r *record.Record) bool {
	return r.WS != "" && placeOf(cfg, r).Boxed(r.Harness)
}

// placeOf is where the run of r, a fresh dispatch's, works.
func placeOf(cfg config.Config, r *record.Record) config.Place {
	return cfg.Place(CheckoutAt(r.WS).Repo, r.Environment)
}

// buildable refuses the environment called name when cfg has none, or it is a vm, in which no agent
// runs yet.
func buildable(cfg config.Config, name string) error {
	e, ok := cfg.Environment[name]
	switch {
	case !ok:
		return fmt.Errorf("the configuration has no [environment.%s]: %w", name, environment.ErrNone)
	case e.Kind == config.KindVM:
		return fmt.Errorf("environment %q: %w", name, vm.ErrRuns)
	}
	return nil
}

// Unfit is why a new run of repo on harness cannot work where it would, nil when it can: its
// environment, one of envs, is a vm, in which no agent runs yet, or does not allow what the project
// needs. The harness matters only for a project that names no environment.
func Unfit(cfg config.Config, envs environment.Environments, repo, harness string) error {
	if name, _ := cfg.EnvironmentOf(repo); name != "" {
		if err := buildable(cfg, name); err != nil {
			return err
		}
	}
	return lacking(cfg, envs, repo, harness)
}

// lacking is what of a project's needs the place a run of repo on harness works in does not allow,
// nil for none.
func lacking(cfg config.Config, envs environment.Environments, repo, harness string) error {
	name, env := cfg.EnvironmentOf(repo)
	where := fmt.Sprintf("its environment %q, of kind %s,", name, env.Kind)
	if name == "" {
		where = "the sandbox of harness " + harness
	}
	allows := environment.Host
	if cfg.Boxed(repo, harness) {
		allows = environment.Allows{}
		if envs != nil {
			e, err := envs.For(environment.Placed{Checkout: environment.Checkout{Repo: repo}})
			if err != nil {
				return err
			}
			allows = e.Allows()
		}
	}
	if lacks := allows.Lacks(cfg.Projects.Project(repo).Needs); len(lacks) > 0 {
		return fmt.Errorf("projects.%s needs %s, which %s does not allow: name an environment that does",
			strconv.Quote(repo), strings.Join(lacks, ", "), where)
	}
	return nil
}

// CheckEnvironments is what cfg's environments lack: each one a key its kind needs, and each configured project or owner whose runs would lack a need, on any harness its work
// may use when it names no environment.
func CheckEnvironments(cfg config.Config, envs environment.Environments) []error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(cfg.Environment)) {
		if e := cfg.Environment[name]; len(e.Missing()) > 0 {
			errs = append(errs, fmt.Errorf("environment %q, of kind %s, lacks %s", name, e.Kind, strings.Join(e.Missing(), ", ")))
		}
	}
	for _, key := range cfg.Projects.Keys() {
		harnesses := []string{""}
		if name, _ := cfg.EnvironmentOf(key); name == "" {
			harnesses = harnessesOf(cfg, key)
		}
		for _, h := range harnesses {
			if err := lacking(cfg, envs, key, h); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errs
}

// harnessesOf is the harnesses with a channel inside the perimeter of repo, sorted.
func harnessesOf(cfg config.Config, repo string) []string {
	allowed := cfg.AllowedAccounts(repo)
	var out []string
	for _, m := range cfg.Models {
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
		return nil, fmt.Errorf("%s: not dispatched: %w: environment %q is at its cap (%d/%d): %s",
			id, ErrFull, name, len(running), env.Max, strings.Join(ids, ", "))
	}
	now, err := d.store().Get(id)
	if err != nil {
		return nil, err
	}
	if err := d.store().CheckClaim(now); err != nil {
		return nil, fmt.Errorf("not dispatched: %w", err)
	}
	if now.Pane != rec.Pane || now.WS != rec.WS {
		return nil, fmt.Errorf("%s: not dispatched: its agent or checkout changed meanwhile: dispatch it again", id)
	}
	return unlock, nil
}
