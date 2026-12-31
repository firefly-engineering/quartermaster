package tools

import (
	"slices"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// OpenRunIn reports whether an open run of project repo was claimed in the environment called name,
// where its later agents start whatever the project names now (spec §3). A record that does not read is
// an error only when no other is such a run. With no vault there is none. Not a tool.
func (d Deps) OpenRunIn(repo, name string) (bool, error) {
	return d.openRun(func(at environment.Placed) bool { return at.Claimed == name && at.Repo == repo })
}

// OpenRunOn is OpenRunIn for a run in a playpen on the machine called name, another than this one.
func (d Deps) OpenRunOn(repo, name string) (bool, error) {
	return d.openRun(func(at environment.Placed) bool {
		return at.Machine == name && at.Repo == repo && d.Config.Place(repo, at.Claimed).Boxed("")
	})
}

// OpenClaimsOn is the environments of kind container that an open run of project repo on the machine called name, another
// than this one, was claimed in, sorted: its later agents start there, whatever the project names now. A record that does
// not read is an error, beside what the others say. With no vault there is none. Not a tool.
func (d Deps) OpenClaimsOn(repo, name string) (claims []string, err error) {
	_, err = d.openRun(func(at environment.Placed) bool {
		if at.Machine == name && at.Repo == repo && d.Config.Environment[at.Claimed].Kind == config.KindContainer {
			claims = append(claims, at.Claimed)
		}
		return false
	})
	slices.Sort(claims)
	return slices.Compact(claims), err
}

func (d Deps) openRun(is func(environment.Placed) bool) (bool, error) {
	if _, err := d.vault(); err != nil {
		return false, nil
	}
	runs, err := d.records().List(func(r *record.Record) bool {
		return r.Open() && r.WS != "" && is(dispatch.PlacedOf(r, r.WS))
	})
	if len(runs) > 0 {
		return true, nil
	}
	return false, err
}
