package refresh

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// Watch keeps what refresh read of each GitHub issue and PR, so that a refresh reads only what
// changed (spec §7.2). For each owner that open records name, one search asks what was updated
// since the owner's watermark; those refs, and those it keeps nothing of, are read in batches,
// and every other one is judged from what was last read of it. The search is made as the owner's GitHub
// identity: the refs of a repo that has another are read every time, and an owner with none but those is
// not searched. What another identity read is never used: an owner whose identity changed is read in full.
// So the evidence, and what is decided from it, is that of a read of each.
//
// A skipped record is not read. When an owner is not searched, its watermark stays, and so does what is kept
// of its skipped records: a refresh that no longer skips them asks what changed since.

const (
	// watchFile is the state file's name, in Watch.Dir.
	watchFile = "gh-watch.json"
	// fullEvery is how old an owner's last full read may be before the next refresh reads every
	// open record again. It catches a change the search does not show.
	fullEvery = time.Hour
)

// Watch is how a Reconciler reads GitHub issues by what changed.
type Watch struct {
	GitHub tracker.ChangeReader
	// Dir holds the state file; "" keeps none, so every refresh reads every open record.
	Dir string
	Now func() time.Time // nil is time.Now
}

type watchedOwner struct {
	Watermark time.Time `json:"watermark"`          // the start of the last refresh that read the changes
	Full      time.Time `json:"full"`               // the start of the last full read
	Identity  string    `json:"identity,omitempty"` // the GitHub identity it was read as, by name; "" is the default one
}

// watchState is the state file.
type watchState struct {
	Owners map[string]watchedOwner  `json:"owners"`
	Issues map[string]tracker.Issue `json:"issues"` // by lowercased ref, as last read
}

// answer is what a refresh knows of one ref without asking again.
type answer struct {
	is  tracker.Issue
	err error
}

// watched is one Gather's reading: the answers it holds, and the state to keep once the
// refresh's mutation is committed.
type watched struct {
	answers map[string]answer
	path    string // "" saves nothing
	state   watchState
}

func refKey(r tracker.Ref) string { return strings.ToLower(r.String()) }

// openRefs is the GitHub refs of the open records of recs that Gather reads, by lowercased owner
// then refKey.
func openRefs(recs []*record.Record) map[string]map[string]tracker.Ref {
	byOwner := map[string]map[string]tracker.Ref{}
	for _, rec := range recs {
		switch rec.Kind {
		case record.KindAction, record.KindRitual, record.KindEvent, record.KindDecision:
			continue // never read (Gather)
		}
		ref := rec.Ref
		if !rec.Open() || !ref.GitHub() {
			continue
		}
		owner, _, _ := strings.Cut(strings.ToLower(ref.Repo), "/")
		if byOwner[owner] == nil {
			byOwner[owner] = map[string]tracker.Ref{}
		}
		byOwner[owner][refKey(ref)] = ref
	}
	return byOwner
}

// load is the state at path. One that is missing or does not read is none.
func load(path string) watchState {
	var s watchState
	if b, err := os.ReadFile(path); err != nil || json.Unmarshal(b, &s) != nil {
		return watchState{}
	}
	return s
}

// read answers every GitHub ref of an open record of recs, but for those that skips has, and returns a
// warning when a search failed.
func (w *Watch) read(ctx context.Context, recs []*record.Record, skips func(*record.Record) bool) (watched, []string) {
	now := time.Now
	if w.Now != nil {
		now = w.Now
	}
	start := now().UTC()
	out := watched{answers: map[string]answer{}, state: watchState{Owners: map[string]watchedOwner{}, Issues: map[string]tracker.Issue{}}}
	var old watchState
	if w.Dir != "" {
		out.path = filepath.Join(w.Dir, watchFile)
		old = load(out.path)
	}

	byOwner := openRefs(slices.DeleteFunc(slices.Clone(recs), skips))
	skipped := openRefs(slices.DeleteFunc(slices.Clone(recs), func(rec *record.Record) bool { return !skips(rec) }))
	for owner := range skipped {
		if byOwner[owner] == nil {
			byOwner[owner] = map[string]tracker.Ref{} // for its state to be kept
		}
	}
	var ask []tracker.Ref
	var failed []string
	for _, owner := range slices.Sorted(maps.Keys(byOwner)) {
		refs := byOwner[owner]
		was := old.Owners[owner]
		who := tracker.OwnerIdentity(w.GitHub, owner)
		full := was.Identity != who || was.Watermark.IsZero() || was.Full.IsZero() || start.Sub(was.Full) >= fullEvery ||
			was.Watermark.After(start) || was.Full.After(start)
		next := watchedOwner{Watermark: start, Full: was.Full, Identity: who}
		updated := map[string]bool{}
		// The search is one identity's: the refs of a repo read as another are read every time.
		seen := func(key string) bool { return tracker.AsOwner(w.GitHub, refs[key].Repo, owner) }
		if !slices.ContainsFunc(slices.Collect(maps.Keys(refs)), seen) {
			// Nothing to search for. Once the watermark moves, what is kept of a skipped ref may be out of
			// date, so it is kept here alone.
			next = was
			for key := range skipped[owner] {
				if is, kept := old.Issues[key]; kept {
					out.state.Issues[key] = is
				}
			}
		} else if !full {
			changed, err := w.GitHub.UpdatedInOwner(ctx, owner, was.Watermark.Add(-tracker.ChangesOverlap))
			if err != nil {
				failed = append(failed, err.Error())
				full, next = true, was // the watermark stays; the identity is the same, or there was no search
			}
			for _, r := range changed {
				updated[refKey(r)] = true
			}
		} else {
			next.Full = start
		}
		out.state.Owners[owner] = next
		for _, key := range slices.Sorted(maps.Keys(refs)) {
			is, kept := old.Issues[key]
			if full || updated[key] || !kept || !seen(key) {
				ask = append(ask, refs[key])
				continue
			}
			is.Ref = refs[key]
			out.answers[key] = answer{is: is}
			out.state.Issues[key] = is
		}
	}
	if len(ask) > 0 {
		issues, errs := w.GitHub.Issues(ctx, ask)
		for _, ref := range ask {
			key := refKey(ref)
			if err := errs[ref]; err != nil {
				out.answers[key] = answer{err: err} // not kept: read again next time
				continue
			}
			out.answers[key] = answer{is: issues[ref]}
			// Kept only as the owner's identity read it: a repo's own may be dropped later.
			if owner, _, _ := strings.Cut(strings.ToLower(ref.Repo), "/"); tracker.AsOwner(w.GitHub, ref.Repo, owner) {
				out.state.Issues[key] = issues[ref]
			}
		}
	}
	if len(failed) == 0 {
		return out, nil
	}
	return out, []string{"could not ask GitHub what changed, so every open record was read: " + strings.Join(failed, "; ")}
}

// save writes the state, by a rename so a crash leaves the old file whole.
func (w watched) save() error {
	if w.path == "" {
		return nil
	}
	b, err := json.Marshal(w.state)
	if err != nil {
		return err
	}
	return WriteFileAtomic(w.path, watchFile+".*", b)
}

// KeepRead keeps what Gather read of GitHub, moving its watermarks. The caller calls it once the
// plan's mutation is committed, so an update seen by a refresh that failed is read again.
func (p Plan) KeepRead() error {
	if err := p.watch.save(); err != nil {
		return fmt.Errorf("what was read of GitHub could not be kept, so the next refresh reads it again: %w", err)
	}
	return nil
}

// issue reads ref, from what Watch answered when it did.
func (g *gatherer) issue(ctx context.Context, ref tracker.Ref) (tracker.Issue, error) {
	if a, ok := g.watched.answers[refKey(ref)]; ok {
		return a.is, a.err
	}
	return g.Tracker.Issue(ctx, ref)
}
