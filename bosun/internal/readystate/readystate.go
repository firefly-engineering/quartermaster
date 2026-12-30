// Package readystate keeps what bosun last saw of a listing of ready issues or of an owner's
// triage candidates, so the next pass can ask the tracker for the changes since instead of the
// whole list (docs/bosun.md, "Ready issues since the last pass"). The state is one file,
// ready.json, in bosun's state directory.
//
// A listing is named by a key: a project, `owner/repo`, a whole owner's wildcard, `owner/*`, or
// that wildcard's triage candidates, `triage owner/*`. For each key the Store keeps the start of
// the last pass whose listing succeeded (the watermark), the start of the last full listing, and
// the kept ready issues (blocked ones too, with their blockers) or triage candidates as that pass
// left them. It also keeps the comments read of a triage candidate until it changes (Comments),
// the refs already announced as waiting, and the project the last round of triage candidates
// started with.
//
// The package reads neither the environment nor the cwd: the caller gives the path and the
// time.
package readystate

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

const (
	// File is the state file's name, in bosun's state directory.
	File = "ready.json"
	// Overlap is how far before the watermark a changes listing reaches.
	Overlap = tracker.ChangesOverlap
	// FullEvery is how old the last full listing may be before the next listing is full again.
	// It catches a change that does not bump the issue's update time.
	FullEvery = 24 * time.Hour
)

// entry is what is kept for one key.
type entry struct {
	// Sig names what was listed, such as the project's filter: a listing under another Sig is
	// full, since the kept issues answer another question.
	Sig       string          `json:"sig"`
	Watermark time.Time       `json:"watermark"` // the start of the last pass whose listing succeeded
	Full      time.Time       `json:"full"`      // the start of the last full listing
	Issues    []tracker.Issue `json:"issues"`    // the ready issues as that listing left them
}

// thread is the comments of one issue as last read.
type thread struct {
	Updated  time.Time         `json:"updated"` // the issue's update time when they were read
	Read     time.Time         `json:"read"`
	Comments []tracker.Comment `json:"comments"`
}

// Store is the state of one pass: loaded at its start, saved at its end. It is safe for parallel
// use.
type Store struct {
	path string
	now  time.Time

	mu      sync.Mutex
	entries map[string]entry
	waiting map[string]bool // the refs whose wait on a blocker the pass has announced
	seen    map[string][]string
	turns   map[string]string
	threads map[string]thread
}

// file is ready.json.
type file struct {
	Listings map[string]entry `json:"listings"`
	// Waiting is the refs of the issues held back by an open blocker that a pass has said so of, so
	// that it says it once (Announce).
	Waiting []string `json:"waiting,omitempty"`
	// Seen is, by listing, the refs that were ready when it was last made (New).
	Seen map[string][]string `json:"seen,omitempty"`
	// Turns is, by group, the project the last round of triage candidates started with (Turn).
	Turns map[string]string `json:"turns,omitempty"`
	// Comments is, by ref, the comments last read of a triage candidate (Comments).
	Comments map[string]thread `json:"comments,omitempty"`
}

// Open reads the state at path for a pass that started at now. A file that is missing or does
// not parse is no state: every listing is then full, and the pass goes on.
func Open(path string, now time.Time) *Store {
	s := &Store{path: path, now: now, entries: map[string]entry{}, waiting: map[string]bool{}, seen: map[string][]string{}, threads: map[string]thread{}, turns: map[string]string{}}
	b, err := os.ReadFile(path)
	if err != nil {
		return s
	}
	var f file
	if json.Unmarshal(b, &f) == nil && f.Listings != nil {
		s.entries = f.Listings
		for _, ref := range f.Waiting {
			s.waiting[ref] = true
		}
		if f.Seen != nil {
			s.seen = f.Seen
		}
		if f.Turns != nil {
			s.turns = f.Turns
		}
		if f.Comments != nil {
			s.threads = f.Comments
		}
	}
	return s
}

// Listing is one call of a tracker's list: since is the zero time for the full list, else the
// time from which the changes are wanted. A full list returns the open issues labelled ready; a
// changes list returns every issue updated since, in any state and labelled or not
// (tracker.Filter.Since), so that Store can tell what left the ready set.
type Listing func(since time.Time) ([]tracker.Issue, error)

// List returns the ready issues of key, newest first by number. It asks list for the changes
// since the watermark minus Overlap and merges them into the kept set: an issue that came back
// open and ready replaces its kept one, any other that came back is dropped. It asks for the
// full list instead, replacing the kept set, when there is no usable state for key, when sig
// differs from the kept one, when the last full list is FullEvery old, when the stored times
// lie in the future, or when the changes list fails with tracker.ErrTruncated (it filled its
// limit, so it may lack changes). A failing list is returned and leaves the key's state as it was, so the
// watermark does not move.
func (s *Store) List(key, sig string, list Listing) ([]tracker.Issue, error) {
	return s.ListWhere(key, sig, ready, list)
}

// ListWhere is List for another set than the ready issues: a changed issue stays while keep
// passes it, and is dropped otherwise. keep is asked of the changes only.
func (s *Store) ListWhere(key, sig string, keep func(tracker.Issue) bool, list Listing) ([]tracker.Issue, error) {
	s.mu.Lock()
	e, ok := s.entries[key]
	s.mu.Unlock()
	full := !ok || e.Sig != sig || e.Full.IsZero() || e.Watermark.IsZero() ||
		s.now.Sub(e.Full) >= FullEvery || e.Watermark.After(s.now) || e.Full.After(s.now)
	if !full {
		changes, err := list(e.Watermark.Add(-Overlap))
		if err == nil {
			return s.merge(key, sig, e, keep, changes), nil
		}
		// A changes list that filled its limit may have missed some: take the full list, in this
		// same pass, rather than keep a set that silently lacks them.
		if !errors.Is(err, tracker.ErrTruncated) {
			return nil, err
		}
	}
	issues, err := list(time.Time{})
	if err != nil {
		return nil, err
	}
	s.set(key, entry{Sig: sig, Watermark: s.now, Full: s.now, Issues: issues})
	return slices.Clone(issues), nil
}

// merge folds changes into e's kept issues and keeps the result under key.
func (s *Store) merge(key, sig string, e entry, keep func(tracker.Issue) bool, changes []tracker.Issue) []tracker.Issue {
	kept := map[tracker.Ref]tracker.Issue{}
	for _, is := range e.Issues {
		kept[is.Ref] = is
	}
	for _, is := range changes {
		if keep(is) {
			kept[is.Ref] = is
		} else {
			delete(kept, is.Ref)
		}
	}
	issues := make([]tracker.Issue, 0, len(kept))
	for _, is := range kept {
		issues = append(issues, is)
	}
	slices.SortFunc(issues, func(a, b tracker.Issue) int {
		return cmp.Or(cmp.Compare(a.Ref.Repo, b.Ref.Repo), cmp.Compare(b.Ref.N, a.Ref.N))
	})
	s.set(key, entry{Sig: sig, Watermark: s.now, Full: e.Full, Issues: issues})
	return slices.Clone(issues)
}

func ready(is tracker.Issue) bool {
	return is.State == tracker.Open && !is.PullRequest && slices.ContainsFunc(is.Labels, func(l string) bool { return strings.EqualFold(l, tracker.Label) })
}

// Comments returns the comments of ref, an issue last updated at updated: those last read, while
// the issue's update time is the same and the read is not FullEvery old, else what read gives,
// which is kept. An edit of a comment need not change that time, which is why they age out. A
// nil Store, or a zero updated, reads.
func (s *Store) Comments(ref string, updated time.Time, read func() ([]tracker.Comment, error)) ([]tracker.Comment, error) {
	if s == nil || updated.IsZero() {
		return read()
	}
	s.mu.Lock()
	t, ok := s.threads[ref]
	s.mu.Unlock()
	if ok && t.Updated.Equal(updated) && !s.expired(t) {
		return slices.Clone(t.Comments), nil
	}
	comments, err := read()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.threads[ref] = thread{Updated: updated, Read: s.now, Comments: comments}
	s.mu.Unlock()
	return slices.Clone(comments), nil
}

func (s *Store) expired(t thread) bool { return s.now.Sub(t.Read) >= FullEvery || t.Read.After(s.now) }

// New reports whether refs, what the listing key found ready, holds one its last call did not.
// The first call of a key reports none: there is nothing to compare with.
func (s *Store) New(key string, refs []string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.seen[key]
	s.seen[key] = slices.Clone(refs)
	return ok && slices.ContainsFunc(refs, func(r string) bool { return !slices.Contains(old, r) })
}

// Announce reports whether ref has not been announced as waiting on a blocker since it was last
// released, and records that it now is: the first pass that holds an issue back says so, the
// passes after it do not. The record is kept by Save.
func (s *Store) Announce(ref string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiting[ref] {
		return false
	}
	s.waiting[ref] = true
	return true
}

// Release forgets that ref was announced, as it waits no longer, so the next wait is said again.
func (s *Store) Release(ref string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.waiting, ref)
}

// Turn is the project of repos, sorted and not empty, that this pass's round of group starts with: the
// one after the group's last, wrapping round, so that none is always first. A nil Store keeps no turn,
// and starts with the first.
func (s *Store) Turn(group string, repos []string) string {
	if s == nil {
		return repos[0]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(repos, func(r string) bool { return r > s.turns[group] })
	s.turns[group] = repos[max(i, 0)]
	return s.turns[group]
}

func (s *Store) set(key string, e entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[key] = e
}

// Save writes the state, by a rename so a crash leaves the old file whole. A nil Store writes
// nothing.
func (s *Store) Save() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	maps.DeleteFunc(s.threads, func(_ string, t thread) bool { return s.expired(t) })
	f := file{Listings: s.entries, Waiting: slices.Sorted(maps.Keys(s.waiting)), Seen: s.seen, Turns: s.turns, Comments: s.threads}
	b, err := json.MarshalIndent(f, "", "  ")
	s.mu.Unlock()
	if err != nil {
		return fmt.Errorf("ready state: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return fmt.Errorf("ready state: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), File+".*")
	if err != nil {
		return fmt.Errorf("ready state: %w", err)
	}
	_, werr := tmp.Write(append(b, '\n'))
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("ready state: %w", err)
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("ready state: %w", err)
	}
	return nil
}
