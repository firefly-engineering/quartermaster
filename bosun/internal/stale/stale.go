// Package stale keeps since when each ready issue has been skipped for the same unexpected
// reason (docs/bosun.md, "Stale skips"), in one file, stale.json, of bosun's state directory. The
// dispatch pass says why it skipped each one; a reason held longer than `[dispatch] stale_after` is
// overdue, and the pass raises an event for it.
//
// The package reads neither the environment nor the cwd: the caller passes the file's path.
package stale

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// File is the name of the state file in bosun's state directory.
const File = "stale.json"

// Skip is a ready issue that a pass skipped for an unexpected reason.
type Skip struct {
	Ref  string // the issue's ref, which names it here
	ID   string // the id a record of the issue has (vocab.RecordID), which names its event
	Repo string // the project that skipped it
	// Reason says why, in one line. It is also the reason's identity: another text is another
	// reason, so it holds nothing that changes from one tick to the next.
	Reason string
}

// Overdue is a skip that has held longer than the Store's time, since Since.
type Overdue struct {
	Skip
	Since time.Time
}

type entry struct {
	Repo   string    `json:"repo"`
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

type file struct {
	Entries map[string]entry `json:"entries"` // by ref
}

// Store is the state of the skips. A nil *Store is the check turned off: it keeps nothing and
// nothing is overdue. It is not safe for concurrent use.
type Store struct {
	path  string
	after time.Duration
	// Now is the clock, replaced by tests.
	Now     func() time.Time
	entries map[string]entry
}

// Open reads the state at path, for skips overdue after after. A missing file, or one that is
// not JSON, is an empty state, which only restarts the clocks. Any other read error is returned.
func Open(path string, after time.Duration) (*Store, error) {
	s := &Store{path: path, after: after, Now: time.Now, entries: map[string]entry{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var f file
	if json.Unmarshal(b, &f) == nil && f.Entries != nil {
		s.entries = f.Entries
	}
	return s, nil
}

// Update takes what one pass saw: skips, the ready issues it skipped for an unexpected reason,
// and looked, which says of a project whether the pass saw all of its ready issues (or knows it
// has none to see). An issue of such a project that is not in skips is forgotten: it was
// dispatched, is skipped for an expected reason or is no longer ready. The one of another project
// keeps its clock. A new reason starts the clock over. It returns those of skips that are
// overdue, in the order of their refs; of two skips of one ref, the first counts.
func (s *Store) Update(skips []Skip, looked func(repo string) bool) []Overdue {
	if s == nil {
		return nil
	}
	now := s.Now()
	seen := map[string]bool{}
	var out []Overdue
	for _, k := range skips {
		if seen[k.Ref] {
			continue
		}
		seen[k.Ref] = true
		e, ok := s.entries[k.Ref]
		if !ok || e.Reason != k.Reason || e.Repo != k.Repo {
			e = entry{Repo: k.Repo, Reason: k.Reason, Since: now}
			s.entries[k.Ref] = e
		}
		if now.Sub(e.Since) > s.after {
			out = append(out, Overdue{Skip: k, Since: e.Since})
		}
	}
	for ref, e := range s.entries {
		if !seen[ref] && looked(e.Repo) {
			delete(s.entries, ref)
		}
	}
	slices.SortFunc(out, func(a, b Overdue) int { return cmp.Compare(a.Ref, b.Ref) })
	return out
}

// Save writes the state, replacing the file whole.
func (s *Store) Save() error {
	if s == nil {
		return nil
	}
	b, err := json.MarshalIndent(file{Entries: s.entries}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return fmt.Errorf("stale: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), File+".*")
	if err != nil {
		return fmt.Errorf("stale: %w", err)
	}
	_, err = tmp.Write(append(b, '\n'))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), s.path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("stale: %w", err)
	}
	return nil
}
