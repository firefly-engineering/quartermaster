package refresh

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// keptTabsFile is the state file's name, in KeptTabs.Dir.
const keptTabsFile = "kept-tabs.json"

// KeptTab is a DONE or DROPPED record whose tab refresh could not close because its agent is
// working or blocked, once that has lasted longer than the configured time (spec §9.2).
type KeptTab struct {
	Item   string    `json:"item" jsonschema:"the record's id"`
	Ref    string    `json:"ref,omitempty" jsonschema:"its issue or PR, owner/repo#N or <workspace>/<TEAM>-<N>"`
	Reason string    `json:"reason" jsonschema:"why the tab stayed open: the guard's own line"`
	Since  time.Time `json:"since" jsonschema:"when refresh first saw this tab kept open, RFC 3339 UTC"`
}

// KeptTabs tracks since when each DONE or DROPPED record's tab has stayed open because its agent
// is working or blocked (spec §9.2).
type KeptTabs struct {
	// Dir holds the state file (kept-tabs.json); "" keeps nothing across refreshes.
	Dir string
	// After is how long a tab must stay open before it is reported; config.DefaultKeptTabAfter
	// when <= 0.
	After time.Duration
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

type keptObservation struct {
	item, ref, pane, reason string
}

// paneKey is rec's pane as the state files name it: with its machine when that is another one, as its id
// may be another pane's elsewhere. An old pane, always this machine's, is named by its id.
func paneKey(rec *record.Record) string {
	if rec.PaneMachine != "" {
		return rec.PaneMachine + ":" + rec.Pane
	}
	return rec.Pane
}

type keptKey struct {
	item, pane string
}

// paneTimes is a per-(item, pane) timestamp store persisted as JSON in the state directory
// (kept-tabs.json, blocked-panes.json).
type paneTimes struct {
	Entries map[string]map[string]time.Time `json:"entries"`
}

func (f *paneTimes) set(item, pane string, since time.Time) {
	if f.Entries == nil {
		f.Entries = map[string]map[string]time.Time{}
	}
	m := f.Entries[item]
	if m == nil {
		m = map[string]time.Time{}
		f.Entries[item] = m
	}
	m[pane] = since
}

type timeSnapshot struct {
	path    string
	pattern string
	write   bool
	state   paneTimes
}

// noteKeptTab records the outcome of a tab close attempt on a DONE or DROPPED record: a running
// agent (working or blocked) starts or continues its clock; a rex error (unknown) preserves any
// existing clock without reporting; any other guard (renamed agent, multi-pane tab) clears it.
// pane is the pane's paneKey.
func (g *gatherer) noteKeptTab(rec *record.Record, pane string, kept *dispatch.Kept, unknown bool, reason string) {
	if kept != nil {
		if !kept.Running() {
			return
		}
		ref := ""
		if rec.Ref != (note.Ref{}) {
			ref = rec.Ref.String()
		}
		g.keptRunning = append(g.keptRunning, keptObservation{
			item: rec.ID, ref: ref, pane: pane, reason: reason,
		})
		return
	}
	if !unknown {
		return
	}
	if g.keptUnknown == nil {
		g.keptUnknown = map[keptKey]bool{}
	}
	g.keptUnknown[keptKey{item: rec.ID, pane: pane}] = true
}

func loadPaneTimes(path string) paneTimes {
	var f paneTimes
	if b, err := os.ReadFile(path); err != nil || json.Unmarshal(b, &f) != nil {
		return paneTimes{}
	}
	return f
}

// settleKeptTabs reconciles the kept-tab observations against the stored state, populates
// p.keptTabs for those past the threshold (at most one per record, picking the oldest kept pane),
// and prepares the snapshot for Plan.KeepKeptTabs to save.
func (g *gatherer) settleKeptTabs(p *Plan) {
	if g.KeptTabs == nil {
		return
	}
	nowFn := time.Now
	if g.KeptTabs.Now != nil {
		nowFn = g.KeptTabs.Now
	}
	now := nowFn().UTC()
	after := g.KeptTabs.After
	if after <= 0 {
		after = config.DefaultKeptTabAfter
	}
	var path string
	var old paneTimes
	if g.KeptTabs.Dir != "" {
		path = filepath.Join(g.KeptTabs.Dir, keptTabsFile)
		old = loadPaneTimes(path)
	}
	next := paneTimes{Entries: map[string]map[string]time.Time{}}
	type keptReport struct {
		KeptTab
		pane string
	}
	byItem := map[string]keptReport{}
	seen := map[keptKey]bool{}
	for _, k := range g.keptRunning {
		key := keptKey{item: k.item, pane: k.pane}
		if seen[key] {
			continue
		}
		seen[key] = true
		since, ok := old.Entries[k.item][k.pane]
		if !ok || since.After(now) {
			since = now
		}
		next.set(k.item, k.pane, since)
		if now.Sub(since) > after {
			cur, has := byItem[k.item]
			if !has || since.Before(cur.Since) || (since.Equal(cur.Since) && k.pane < cur.pane) {
				byItem[k.item] = keptReport{
					KeptTab: KeptTab{
						Item:   k.item,
						Ref:    k.ref,
						Reason: k.reason,
						Since:  since,
					},
					pane: k.pane,
				}
			}
		}
	}
	for key := range g.keptUnknown {
		if !seen[key] {
			if since, ok := old.Entries[key.item][key.pane]; ok {
				next.set(key.item, key.pane, since)
			}
		}
	}
	for _, r := range byItem {
		p.keptTabs = append(p.keptTabs, r.KeptTab)
	}
	slices.SortFunc(p.keptTabs, func(a, b KeptTab) int { return cmp.Compare(a.Item, b.Item) })
	p.keptState = timeSnapshot{
		path:    path,
		pattern: keptTabsFile + ".*",
		write:   path != "" && (len(old.Entries) > 0 || len(next.Entries) > 0),
		state:   next,
	}
}

// KeepKeptTabs persists the kept-tab timestamps gathered in p. The caller calls it once the
// plan's mutation is committed.
func (p Plan) KeepKeptTabs() error {
	if err := p.keptState.save(); err != nil {
		return fmt.Errorf("kept-tab times could not be saved: %w", err)
	}
	return nil
}

// save writes the timestamp state atomically when it needs persisting.
func (s timeSnapshot) save() error {
	if !s.write {
		return nil
	}
	b, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(s.path, s.pattern, append(b, '\n'))
}

// WriteFileAtomic writes data to path via a temp file in the same directory and an atomic rename.
func WriteFileAtomic(path, pattern string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), pattern)
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	err = errors.Join(werr, tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}
