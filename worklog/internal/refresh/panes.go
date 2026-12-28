package refresh

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// What a change to a record's `blocked` key says, in Applied.Blocked.
const (
	paneBlocked   = "blocked"
	paneUnblocked = "unblocked"
)

// blockedPanesFile is the state file's name, in BlockedPanes.Dir.
const blockedPanesFile = "blocked-panes.json"

// BlockedPanes tracks since when each sandboxed, unattended record's pane has reported blocked,
// so self-expiring prompts do not mark the record blocked until they have lasted longer than
// After (spec §6, §9.2).
//
// The clock is sampled only when refresh runs: a pane seen blocked by two refreshes in a row
// counts as blocked since the first, whatever it did between them, as rex's status carries no
// time. Two separate prompts, each caught by one of two refreshes further apart than After,
// read as one long block and are reported (spec §4.5, `blocked`).
type BlockedPanes struct {
	// Dir holds the state file (blocked-panes.json); "" keeps nothing across refreshes, so no
	// time can be kept and a sandboxed, unattended pane is marked blocked at once, as an
	// attended one is.
	Dir string
	// After is how long a sandboxed, unattended pane must report blocked before it counts as
	// waiting on the developer; config.DefaultBlockedAfter when <= 0.
	After time.Duration
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// BlockedState is the snapshot of when refresh first saw each sandboxed, unattended pane
// blocked, read from blocked-panes.json.
type BlockedState struct {
	entries map[string]map[string]time.Time
	// kept is whether a state directory keeps the times; without one, nothing delays a pane.
	kept bool
}

// LoadBlockedPanes reads blocked-panes.json from dir. A missing, empty or unreadable file is an
// empty state; dir "" is a state that keeps no time, under which every blocked pane counts at
// once.
func LoadBlockedPanes(dir string) BlockedState {
	if dir == "" {
		return BlockedState{}
	}
	return BlockedState{entries: loadPaneTimes(filepath.Join(dir, blockedPanesFile)).Entries, kept: true}
}

// SandboxedUnattended reports whether r's current agent runs inside a sandbox and was started
// unattended: a fresh dispatch's, with Unattended true, whose run boxed says is published from outside
// (run.Settings.Published; nil is none).
func SandboxedUnattended(boxed func(*record.Record) bool, r *record.Record) bool {
	return r != nil && r.Unattended && boxed != nil && boxed(r)
}

// WaitsOnDeveloper reports whether r's currently blocked pane counts as waiting on the
// developer at now: immediately for an attended or unsandboxed agent (or nil record), or when s
// keeps no time, and for a sandboxed, unattended agent once r.Blocked is already set or refresh
// has seen the pane blocked longer than after (config.DefaultBlockedAfter when <= 0).
func (s BlockedState) WaitsOnDeveloper(r *record.Record, boxed func(*record.Record) bool, now time.Time, after time.Duration) bool {
	if !SandboxedUnattended(boxed, r) || !s.kept {
		return true
	}
	if r.Blocked {
		return true
	}
	since, ok := s.entries[r.ID][paneKey(r, r.Pane)]
	if !ok || since.After(now) {
		return false
	}
	if after <= 0 {
		after = config.DefaultBlockedAfter
	}
	return now.Sub(since) > after
}

// Untimed reports whether r's blocked pane is one WaitsOnDeveloper holds back with no time
// recorded for it: sandboxed and unattended, not yet blocked: true, and no refresh has seen it
// blocked. That is so until the next refresh, and for good while refresh is not running or
// cannot write blocked-panes.json.
func (s BlockedState) Untimed(r *record.Record, boxed func(*record.Record) bool) bool {
	if !s.kept || r == nil || r.Blocked || !SandboxedUnattended(boxed, r) {
		return false
	}
	_, ok := s.entries[r.ID][paneKey(r, r.Pane)]
	return !ok
}

// KeepBlockedPanes persists the blocked-pane timestamps gathered in p. The caller calls it once
// the plan's mutation is committed.
func (p Plan) KeepBlockedPanes() error {
	if err := p.blockedState.save(); err != nil {
		return fmt.Errorf("blocked-pane times could not be saved: %w", err)
	}
	return nil
}

// paneOp is a change to what a record says of its pane: `blocked`, and the pane itself when
// drop. pane is the one read, on machine on, which Apply checks again.
type paneOp struct {
	id, pane, on  string
	blocked, drop bool
}

// panes keeps each record's `blocked` key as rex reports its pane, so the dashboard's *Waiting on
// you* shows an agent at a prompt (the same fact attention lists as in_session). A sandboxed,
// unattended record's pane stays out of *Waiting on you* until it has been blocked past
// BlockedPanes.After; an attended or unsandboxed one is marked at once. It plans only a change.
// It also drops the pane of a refused publish whose tab is closed, which is nobody's any more.
// Each pane is looked for on its own machine's rex. One that fails leaves its records and their stored
// blocked timestamps as they are, with a warning, but for another machine that does not answer, which
// Plan.Unanswered says.
func (g *gatherer) panes(ctx context.Context, recs []*record.Record, p *Plan) {
	nowFn := time.Now
	after := config.DefaultBlockedAfter
	var path string
	var old paneTimes
	if g.BlockedPanes != nil {
		if g.BlockedPanes.Now != nil {
			nowFn = g.BlockedPanes.Now
		}
		if g.BlockedPanes.After > 0 {
			after = g.BlockedPanes.After
		}
		if g.BlockedPanes.Dir != "" {
			path = filepath.Join(g.BlockedPanes.Dir, blockedPanesFile)
			old = loadPaneTimes(path)
		}
	}
	now := nowFn().UTC()
	next := paneTimes{Entries: map[string]map[string]time.Time{}}

	var marked []*record.Record
	for _, rec := range recs {
		if rec.Pane != "" || rec.Blocked {
			marked = append(marked, rec)
		}
	}
	if len(marked) == 0 {
		p.blockedState = timeSnapshot{path: path, pattern: blockedPanesFile + ".*", write: path != "" && len(old.Entries) > 0, state: next}
		return
	}
	byPane := map[string]map[string]rex.Agent{} // by machine; nil for one whose agents could not be read
	for _, rec := range marked {
		at := g.server(rec)
		on, read := byPane[at.Machine]
		if !read {
			agents, err := at.Agents(ctx)
			switch {
			case err == nil:
				on = map[string]rex.Agent{}
				for _, a := range agents {
					on[a.Pane] = a
				}
			case at.Machine == "":
				p.warnings = append(p.warnings, "which panes are blocked was not read: rex: "+err.Error())
			case at.Why() == nil:
				p.warnings = append(p.warnings, "which panes of machine "+at.Machine+" are blocked was not read: rex: "+err.Error())
			}
			byPane[at.Machine] = on
		}
		key := paneKey(rec, rec.Pane)
		if on == nil || g.silent(rec) {
			if since, ok := old.Entries[rec.ID][key]; ok {
				next.set(rec.ID, key, since)
			}
			continue
		}
		a, found := on[rec.Pane]
		open := rec.Open() && !p.movesToFinished(rec.ID)
		isBlocked := open && found && a.IsBlocked()
		blocked := false
		if isBlocked {
			if SandboxedUnattended(g.Run.Published, rec) {
				since, ok := old.Entries[rec.ID][key]
				if !ok || since.After(now) {
					since = now
				}
				next.set(rec.ID, key, since)
			}
			blocked = (BlockedState{entries: next.Entries, kept: path != ""}).WaitsOnDeveloper(rec, g.Run.Published, now, after)
		}
		op := paneOp{id: rec.ID, pane: rec.Pane, on: rec.PaneMachine, blocked: blocked}
		if !found && rec.Pane != "" && rec.State == note.Waiting && rec.Phase == record.PhaseRefused {
			_, err := at.Rex.PaneGet(ctx, rec.Pane)
			op.drop = rex.Code(err) == rex.PaneNotFound
		}
		if op.blocked != rec.Blocked || op.drop {
			p.panes = append(p.panes, op)
		}
	}
	p.blockedState = timeSnapshot{
		path:    path,
		pattern: blockedPanesFile + ".*",
		write:   path != "" && (len(old.Entries) > 0 || len(next.Entries) > 0),
		state:   next,
	}
}

// applyPanes makes the planned pane changes, on the records as the moves left them: one whose
// pane changed meanwhile, by another writer or by a move, is left to the next refresh.
func (p Plan) applyPanes(tx *record.Tx) (applied []Applied, skipped []Skipped, err error) {
	for _, op := range p.panes {
		r, err := tx.Get(op.id)
		if errors.Is(err, record.ErrNotFound) {
			continue
		}
		if err != nil {
			skipped = append(skipped, Skipped{Item: op.id, Reason: err.Error()})
			continue
		}
		if r.Pane != op.pane || r.PaneMachine != op.on || op.blocked && !r.Open() {
			continue
		}
		a := Applied{Applied: run.Applied{Item: r.ID, From: r.State.String(), To: r.State.String()}}
		if r.Ref != (note.Ref{}) {
			a.Ref = r.Ref.String()
		}
		if r.Blocked != op.blocked {
			a.Blocked = paneUnblocked
			if op.blocked {
				a.Blocked = paneBlocked
			}
			r.Blocked = op.blocked
		}
		if op.drop {
			a.Pane, r.Pane = r.Pane, ""
		}
		if a.Blocked == "" && a.Pane == "" {
			continue
		}
		if err := tx.Update(r); err != nil {
			return applied, skipped, err
		}
		applied = append(applied, a)
	}
	return applied, skipped, nil
}
