package tools

import (
	"context"

	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// Reports is `worklog reports`: the hashes, by record id, of the sandboxed runs' report files
// that no record has applied, which bosun's probe asks for (docs/bosun.md, "Pace"). It reads
// the records and the checkouts, calls no network and writes nothing. Not a tool.
func (d Deps) Reports(ctx context.Context) (map[string]string, error) {
	if _, err := d.vault(); err != nil {
		return nil, err
	}
	// A record that does not parse is left out; refresh reports it.
	recs, err := d.records().List(nil)
	if len(recs) == 0 && err != nil {
		return nil, err
	}
	runs, out := d.runs(""), map[string]string{}
	for _, rec := range recs {
		res, err := runs.Settle(ctx, rec, nil, run.Ask{Probe: true})
		if err != nil {
			return nil, err
		}
		if res.Report != "" {
			out[rec.ID] = res.Report
		}
	}
	return out, nil
}
