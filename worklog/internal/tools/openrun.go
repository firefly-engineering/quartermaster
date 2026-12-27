package tools

import (
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// OpenRunIn reports whether an open run of project repo was claimed in the environment called name,
// where its later agents start whatever the project names now (spec §3). A record that does not read is
// an error only when no other is such a run. With no vault there is none. Not a tool.
func (d Deps) OpenRunIn(repo, name string) (bool, error) {
	if _, err := d.vault(); err != nil {
		return false, nil
	}
	runs, err := d.records().List(func(r *record.Record) bool {
		if !r.Open() || r.WS == "" {
			return false
		}
		at := dispatch.PlacedOf(r, r.WS)
		return at.Claimed == name && at.Repo == repo
	})
	if len(runs) > 0 {
		return true, nil
	}
	return false, err
}
