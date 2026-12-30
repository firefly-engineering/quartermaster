package tick

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/identity"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// ProjectReader is what the worklog says about projects; *worklog.Client is one.
type ProjectReader interface {
	// Active is which of the projects in known, or that the vault has, the developer switched off.
	Active(ctx context.Context, known []string) (inactive []string, err error)
	// Projects is what the worklog's config declares of each project.
	Projects(ctx context.Context) (worklog.ProjectConfigs, error)
	// Profile is what the developer chose to have worked on.
	Profile(ctx context.Context) (worklog.Profile, error)
}

// Sources is what [Projects] asks, besides the config. Each is asked only when a project needs it.
type Sources struct {
	// Repos lists the repos of an <owner>/* table's owner, under the identity that as gives for the table.
	Repos       func(as identityOf) tracker.RepoLister
	HasCheckout func(dir string) bool         // whether a listed repo is checked out
	Git         private.Git                   // git, for the private remotes
	Worklog     func() (ProjectReader, error) // the worklog
}

// identityOf gives the GitHub identity the work of a project is done under: an owner/repo, or the
// `<owner>/*` of what is asked of all of an owner's repos.
type identityOf func(project string) identity.Identity

// Set is the projects one tick works on.
type Set struct {
	// Config is the loaded config with its projects made effective.
	Config config.Config
	// Off is every project that the developer switched off, whatever its tables, which Config no
	// longer holds.
	Off map[string]config.Project
	// Profile is what the developer chose to have worked on, none when no project has a pass.
	Profile worklog.Profile
	// Unlisted is the owners whose listing failed, whose repos Config lacks: the passes still run,
	// and the tick fails with it.
	Unlisted error
	// Identity is the identity of any project, those that Config lacks included; nil when no pass
	// needed the worklog's projects, and nothing asks GitHub for one.
	Identity identityOf
	// Known is every project that bosun's config or the worklog's names, whatever its tables, those
	// switched off included, sorted; nil when Identity is.
	Known []string
}

// Projects is the projects a tick works on, made from cfg, which is left as it was, in this
// order, each step reading what the one before made:
//
//  1. each <owner>/* table becomes one project per listed repo, listed under the owner's identity in
//     the worklog's config: with that unread, no owner is listed;
//  2. a private tracker whose remote the checkout lacks is turned off, and one with origin's URL
//     is refused;
//  3. the projects the developer switched off in Projects.md are left out, of every pass, the
//     refresh excepted (it reconciles records, whatever their project);
//  4. each gets its Linear team or Jira project and accounts perimeter from the worklog's config, so an expanded
//     project does too.
//
// Beside them it reads the profile in force, which leaves no project out.
//
// What it leaves out is said on out. A project's failure is raised on ev. The error is one that
// stops the tick before any pass, joined with the listing failures met before it.
func Projects(ctx context.Context, cfg config.Config, src Sources, out io.Writer, ev events.Sink) (Set, error) {
	cfg.Projects = maps.Clone(cfg.Projects) // verifyPrivate and resolve change it in place
	declared := sync.OnceValues(func() (worklog.ProjectConfigs, error) { return readProjects(ctx, src) })
	cfg, unlisted := expand(ctx, cfg, src, declared, out, ev)
	if err := verifyPrivate(ctx, &cfg, src, out); err != nil {
		return Set{}, errors.Join(unlisted, err)
	}
	// stop raises err as the failure of every pass of every project of c, and returns it.
	stop := func(c config.Config, err error) (Set, error) {
		err = fmt.Errorf("projects: %w", err)
		failAll(ev, "auto-merge", projectsWith(c.Projects, func(p config.Project) bool { return p.AutoMerge != nil }), err)
		failAll(ev, "dispatch", projectsWith(c.Projects, func(p config.Project) bool { return p.Dispatch != nil }), err)
		return Set{}, errors.Join(unlisted, err)
	}
	all := cfg // withoutInactive leaves its map as it is
	cfg, err := withoutInactive(ctx, cfg, src, out)
	if err != nil {
		return stop(all, err)
	}
	off := maps.Clone(all.Projects)
	maps.DeleteFunc(off, func(repo string, _ config.Project) bool { _, on := cfg.Projects[repo]; return on })
	set := Set{Config: cfg, Off: off, Unlisted: unlisted}
	if !hasPass(cfg) {
		return set, nil
	}
	pcs, err := declared()
	if err == nil {
		err = resolve(&set.Config, pcs)
	}
	if err != nil {
		return stop(cfg, err)
	}
	set.Identity = pcs.IdentityFor
	set.Known = slices.AppendSeq(slices.Collect(maps.Keys(all.Projects)), maps.Keys(pcs.Repos))
	slices.Sort(set.Known)
	set.Known = slices.Compact(set.Known)
	if set.Profile, err = chosenProfile(ctx, set.Config, src, out); err != nil {
		return stop(set.Config, err)
	}
	return set, nil
}

// hasPass reports whether a project of cfg has a dispatch or an auto_merge table: with none, no
// pass runs, and the worklog is asked about projects only to list those of an <owner>/* table.
func hasPass(cfg config.Config) bool {
	return slices.ContainsFunc(slices.Collect(maps.Values(cfg.Projects)), func(p config.Project) bool { return p.Dispatch != nil || p.AutoMerge != nil })
}

// expand is cfg with its <owner>/* tables turned into projects, listed live
// (config.Config.Expand): the repos left out for want of a checkout are said on out, and an owner
// whose listing fails is raised as the failure of its `<owner>/*` project and is in the error
// returned beside the config, which has the other owners' repos.
func expand(ctx context.Context, cfg config.Config, src Sources, declared func() (worklog.ProjectConfigs, error), out io.Writer, ev events.Sink) (config.Config, error) {
	if len(cfg.Wildcards) == 0 {
		return cfg, nil
	}
	var lister tracker.RepoLister
	if pcs, err := declared(); err != nil {
		lister = unlistable{fmt.Errorf("whose GitHub identity lists it: %w", err)} // never the default one for want of knowing
	} else {
		lister = src.Repos(pcs.IdentityFor)
	}
	cfg, ex := cfg.Expand(ctx, lister, src.HasCheckout)
	var errs []error
	for _, line := range ex.Skipped {
		if _, err := fmt.Fprintf(out, "bosun: %s\n", line); err != nil {
			errs = append(errs, err)
		}
	}
	for _, f := range ex.Failed {
		ev.Raise(events.PassFailed("repo listing", f.Key(), f.Err))
		errs = append(errs, fmt.Errorf("projects.%q: %w", f.Key(), f.Err))
	}
	return cfg, errors.Join(errs...)
}

// unlistable is a lister that fails for every owner.
type unlistable struct{ err error }

func (u unlistable) ListRepos(context.Context, string) ([]string, error) { return nil, u.err }

// verifyPrivate refuses a project whose private remote has origin's URL (ADR 0017). Load checks
// the remote's name and reads no repo, so the URLs, which `git remote get-url` reads in the
// project's checkout, are compared here, once per pass and only for projects that have a private
// tracker. A remote that is not one of the checkout's is no failure: the project's private
// config is dropped from cfg before any tracker is built, so its tasks are neither picked, read
// nor written, and the pass says so on out, as it does its other per-project reports.
func verifyPrivate(ctx context.Context, cfg *config.Config, src Sources, out io.Writer) error {
	var errs []error
	for _, repo := range slices.Sorted(maps.Keys(cfg.Projects)) {
		p := cfg.Projects[repo].Private
		if p == nil {
			continue
		}
		err := private.Verify(ctx, src.Git, cfg.Checkout(repo), p.Remote)
		if private.Off(err) {
			pr := cfg.Projects[repo]
			pr.Private = nil
			cfg.Projects[repo] = pr
			if cfg.PrivateOff == nil {
				cfg.PrivateOff = map[string]string{}
			}
			cfg.PrivateOff[repo] = err.Error()
			if _, werr := fmt.Fprintf(out, "bosun: %s: %v\n", repo, err); werr != nil {
				errs = append(errs, werr)
			}
		} else if err != nil {
			errs = append(errs, fmt.Errorf("projects.%q.private: %w", repo, err))
		}
	}
	return errors.Join(errs...)
}

// withoutInactive is cfg without the projects the developer switched off in the vault's
// Projects.md (docs/bosun.md, Active projects), so no pass dispatches, unblocks or merges
// for them. It asks the worklog, through `worklog note active`, which also adds the projects
// cfg declares that Projects.md lacks, ticked. Each project it leaves out is said once on out.
// bosun.toml stays the allow-list: a project cfg does not declare is never added.
func withoutInactive(ctx context.Context, cfg config.Config, src Sources, out io.Writer) (config.Config, error) {
	if !hasPass(cfg) {
		return cfg, nil
	}
	wl, err := src.Worklog()
	if err != nil {
		return cfg, err
	}
	inactive, err := wl.Active(ctx, slices.Sorted(maps.Keys(cfg.Projects)))
	if err != nil {
		return cfg, err
	}
	cfg, dropped := cfg.Without(inactive)
	for _, repo := range dropped {
		if _, err := fmt.Fprintf(out, "bosun: %s is inactive in Projects.md: skipped\n", repo); err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}

// chosenProfile reads, through `worklog note profile`, what the developer chose to have worked on
// (docs/bosun.md, Profiles), and says it on out, but for none. With no pass, it asks nothing.
func chosenProfile(ctx context.Context, cfg config.Config, src Sources, out io.Writer) (worklog.Profile, error) {
	if !hasPass(cfg) {
		return worklog.Profile{}, nil
	}
	wl, err := src.Worklog()
	if err != nil {
		return worklog.Profile{}, err
	}
	p, err := wl.Profile(ctx)
	if err != nil {
		return worklog.Profile{}, err
	}
	switch {
	case p.Unknown != "":
		_, err = fmt.Fprintf(out, "bosun: warning: the profile chosen, %q, is not in the worklog's config: read as none\n", p.Unknown)
	case p.Off():
		_, err = fmt.Fprintln(out, "bosun: switched off: starting nothing new")
	case p.InForce():
		_, err = fmt.Fprintf(out, "bosun: profile %s is in force: its projects go first\n", p.Name)
	}
	return p, err
}

// readProjects is what the worklog's config declares of each project, through `worklog note projects`.
func readProjects(ctx context.Context, src Sources) (worklog.ProjectConfigs, error) {
	wl, err := src.Worklog()
	if err != nil {
		return worklog.ProjectConfigs{}, err
	}
	return wl.Projects(ctx)
}

// resolve sets each project's Linear or Jira source, accounts perimeter and environment in cfg from pcs, the worklog's
// config (spec §3, ADR 0024).
func resolve(cfg *config.Config, pcs worklog.ProjectConfigs) error {
	cfg.ResolveAccounts(pcs.AccountsFor)
	cfg.ResolveEnvironments(pcs.EnvironmentFor, pcs.ElsewhereFor)
	cfg.Triage.FollowupLabel = pcs.FollowupLabel
	cfg.NeedsLabelPrefix = pcs.NeedsLabelPrefix
	byRepo := map[string]config.LinearSource{}
	for repo := range cfg.Projects {
		if l, ok := pcs.LinearFor(repo); ok {
			byRepo[repo] = config.LinearSource{Team: l.Team, Project: l.Project}
		}
	}
	jira := map[string]config.JiraSource{}
	for repo := range cfg.Projects {
		if j, ok := pcs.JiraFor(repo); ok {
			jira[repo] = config.JiraSource{Project: j.Project, TrustedAuthors: j.TrustedAuthors}
		}
	}
	return errors.Join(cfg.ResolveLinear(byRepo), cfg.ResolveJira(jira), cfg.ResolveAccountKinds(pcs.AccountKinds))
}
