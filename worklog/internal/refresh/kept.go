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

type keptEntry struct {
	Pane  string    `json:"pane"`
	Since time.Time `json:"since"`
}

type keptFile struct {
	Entries map[string]keptEntry `json:"entries"`
}

type keptSnapshot struct {
	path  string
	write bool
	state keptFile
}

// noteKeptTab records the outcome of a tab close attempt on a DONE or DROPPED record: a running
// agent (working or blocked) starts or continues its clock; a rex error (unknown) preserves any
// existing clock without reporting; any other guard (renamed agent, multi-pane tab) clears it.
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
		g.keptUnknown = map[string]bool{}
	}
	g.keptUnknown[rec.ID] = true
}

func loadKeptFile(path string) keptFile {
	var f keptFile
	if b, err := os.ReadFile(path); err != nil || json.Unmarshal(b, &f) != nil {
		return keptFile{}
	}
	return f
}

// settleKeptTabs reconciles the kept-tab observations against the stored state, populates
// p.keptTabs for those past the threshold, and prepares the snapshot for Plan.KeepRead to save.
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
	var old keptFile
	if g.KeptTabs.Dir != "" {
		path = filepath.Join(g.KeptTabs.Dir, keptTabsFile)
		old = loadKeptFile(path)
	}
	next := keptFile{Entries: map[string]keptEntry{}}
	seen := map[string]bool{}
	for _, k := range g.keptRunning {
		if seen[k.item] {
			continue
		}
		seen[k.item] = true
		e, ok := old.Entries[k.item]
		if !ok || e.Pane != k.pane || e.Since.After(now) {
			e = keptEntry{Pane: k.pane, Since: now}
		}
		next.Entries[k.item] = e
		if now.Sub(e.Since) > after {
			p.keptTabs = append(p.keptTabs, KeptTab{
				Item:   k.item,
				Ref:    k.ref,
				Reason: k.reason,
				Since:  e.Since,
			})
		}
	}
	for id := range g.keptUnknown {
		if !seen[id] {
			if e, ok := old.Entries[id]; ok {
				next.Entries[id] = e
			}
		}
	}
	slices.SortFunc(p.keptTabs, func(a, b KeptTab) int { return cmp.Compare(a.Item, b.Item) })
	p.keptState = keptSnapshot{
		path:  path,
		write: path != "" && (len(old.Entries) > 0 || len(next.Entries) > 0),
		state: next,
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

// save writes the kept-tab state atomically when it needs persisting.
func (s keptSnapshot) save() error {
	if !s.write {
		return nil
	}
	b, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, keptTabsFile+".*", append(b, '\n'))
}

// writeFileAtomic writes data to path via a temp file in the same directory and an atomic rename.
func writeFileAtomic(path, pattern string, data []byte) error {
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
