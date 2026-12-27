package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

const date = "2026-10-18"

// vault is a vault of records, whose runs are settled as the reconciler has them settled: the
// follow-ups owed first, then every record in id order, a batch after its members.
type vault struct {
	t     *testing.T
	store *record.Store
}

func newVault(t *testing.T) *vault {
	t.Helper()
	return &vault{t: t, store: &record.Store{Engine: &engine.Engine{Repo: t.TempDir()}}}
}

// add writes record id with frontmatter fm.
func (v *vault) add(id, fm string) {
	v.t.Helper()
	path := v.store.Path(id)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		v.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("---\n"+fm+"---\n"), 0o644); err != nil {
		v.t.Fatal(err)
	}
}

func (v *vault) get(id string) *record.Record {
	v.t.Helper()
	r, err := v.store.Get(id)
	if err != nil {
		v.t.Fatal(err)
	}
	return r
}

func (v *vault) list() []*record.Record {
	v.t.Helper()
	rs, err := v.store.List(nil)
	if err != nil {
		v.t.Fatal(err)
	}
	return rs
}

// all is every record's file as one string, to compare for "nothing was written".
func (v *vault) all() string {
	v.t.Helper()
	var b strings.Builder
	for _, r := range v.list() {
		raw, err := r.Bytes()
		if err != nil {
			v.t.Fatal(err)
		}
		b.WriteString(r.ID + "\n" + string(raw))
	}
	return b.String()
}

// Skipped is a record whose run did not do all it was looked at for, with why.
type Skipped struct{ Item, Reason string }

// settled is what settling every record's run came to.
type settled struct {
	applied  []Applied
	skipped  []Skipped
	held     []Skipped
	waits    []environment.NotReadyError
	started  []string // the runs whose next agent was started
	warnings []string
	changed  bool // something was written
}

func (s *settled) add(res Result, id string) {
	if res.Applied != nil {
		s.applied = append(s.applied, *res.Applied)
	}
	if res.Why != "" {
		s.skipped = append(s.skipped, Skipped{id, res.Why})
	}
	if res.Held != "" {
		s.held = append(s.held, Skipped{id, res.Held})
	}
	if res.Waits != nil {
		s.waits = append(s.waits, *res.Waits)
	}
	if res.Started {
		s.started = append(s.started, id)
	}
	s.warnings = append(s.warnings, res.Warnings...)
	s.changed = s.changed || res.Files.Changed
}

// settleRead settles the runs of recs, as read before, with d.
func (v *vault) settleRead(ctx context.Context, d Deps, recs []*record.Record) (s settled, err error) {
	d.Store, d.Date = v.store, date
	recs, retried, err := d.RetryFollowups(ctx, recs)
	if err != nil {
		return s, err
	}
	members := map[string][]*record.Record{}
	var batches []*record.Record
	settle := func(rec *record.Record) error {
		res, err := d.Settle(ctx, rec, members[rec.ID], Ask{})
		s.add(res, rec.ID)
		return err
	}
	for _, rec := range recs {
		if rec.Kind == record.KindBatch {
			batches = append(batches, rec)
			continue
		}
		if rec.Batch != "" {
			members[rec.Batch] = append(members[rec.Batch], rec)
		}
		if err := settle(rec); err != nil {
			return s, err
		}
	}
	for _, rec := range batches {
		if err := settle(rec); err != nil {
			return s, err
		}
	}
	for _, res := range retried {
		s.add(res, res.Record.ID)
	}
	return s, nil
}

// settle settles every record's run with d.
func (v *vault) settle(d Deps) settled {
	v.t.Helper()
	s, err := v.settleRead(v.t.Context(), d, v.list())
	if err != nil {
		v.t.Fatal(err)
	}
	return s
}

// run is settle, for a test that only asks what was written and what was not.
func (v *vault) run(d Deps) ([]Applied, []Skipped) {
	v.t.Helper()
	s := v.settle(d)
	return s.applied, s.skipped
}

// publish is `worklog publish r-7`: what it wrote, and why it published nothing.
func (v *vault) publish(d Deps, force bool) ([]Applied, error) {
	v.t.Helper()
	d.Store, d.Date = v.store, date
	res, err := d.Settle(v.t.Context(), v.get("r-7"), nil, Ask{Publish: true, Force: force})
	if err != nil {
		v.t.Fatal(err)
	}
	var s settled
	s.add(res, "r-7")
	if res.Why != "" {
		return s.applied, errors.New(res.Why)
	}
	return s.applied, nil
}

// reports is what a probe finds of the records ids: the hash of each report not applied yet.
func (v *vault) reports(d Deps, ids ...string) map[string]string {
	v.t.Helper()
	out := map[string]string{}
	for _, id := range ids {
		res, err := d.Settle(v.t.Context(), v.get(id), nil, Ask{Probe: true})
		if err != nil {
			v.t.Fatal(err)
		}
		if res.Report != "" {
			out[id] = res.Report
		}
	}
	return out
}
