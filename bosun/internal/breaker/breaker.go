// Package breaker keeps the triage pass's circuit breaker (docs/bosun.md, "Triage", "The circuit
// breaker") in one file, breaker.json, of bosun's state directory: per project, the triages the
// pass started that have not ended, how many ended in a row stalled with no comment, and whether
// the pass stopped triaging the project for it.
//
// The package reads neither the environment nor the cwd: the caller passes the file's path.
package breaker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// File is the name of the state file in bosun's state directory.
const File = "breaker.json"

// Limit is how many triages in a row, stalled with no comment, stop a project's triage.
const Limit = 2

// Triage is a triage the pass started.
type Triage struct {
	ID  string      `json:"id"`  // its record
	Ref tracker.Ref `json:"ref"` // its issue
	// Comments is how many triage comments the issue had when it started: more of them later means
	// the agent commented.
	Comments int `json:"comments"`
}

// Project is one project's state.
type Project struct {
	Running []Triage `json:"running,omitempty"`
	Stalls  int      `json:"stalls,omitempty"` // in a row
	// Event is the occurrence number of the event raised when the pass stopped triaging the
	// project, 0 while it has not stopped.
	Event int `json:"event,omitempty"`
	// Probe is set once the developer closed the event: one triage runs, and ends, before any
	// other.
	Probe bool `json:"probe,omitempty"`
}

// Holds reports whether no triage of the project may start now.
func (p Project) Holds() bool {
	return p.Event > 0 || p.Stalls >= Limit || p.Probe && len(p.Running) > 0
}

// Start keeps that t started, replacing an earlier one of the same record.
func (p *Project) Start(t Triage) {
	p.drop(t.ID)
	p.Running = append(p.Running, t)
}

// End keeps that the triage of record id ended, stalled with no comment or otherwise.
func (p *Project) End(id string, stalled bool) {
	p.drop(id)
	p.Probe = false
	if stalled {
		p.Stalls++
		return
	}
	p.Stalls, p.Event = 0, 0
}

// Forget drops the triage of record id, of which nothing is known any more.
func (p *Project) Forget(id string) { p.drop(id) }

// Retry lets the pass try one triage, and count anew: the triages started before are no longer
// followed, so that none of them stands for the one tried.
func (p *Project) Retry() { *p = Project{Probe: true} }

func (p *Project) drop(id string) {
	p.Running = slices.DeleteFunc(p.Running, func(t Triage) bool { return t.ID == id })
}

type file struct {
	Projects map[string]*Project `json:"projects"` // by owner/repo
}

// Store is the breaker's state. A nil *Store is the breaker turned off. It is not safe for
// concurrent use.
type Store struct {
	path     string
	projects map[string]*Project
}

// Open reads the state at path. A missing file, or one that is not JSON, is an empty state, which
// only counts anew. Any other read error is returned.
func Open(path string) (*Store, error) {
	s := &Store{path: path, projects: map[string]*Project{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var f file
	if json.Unmarshal(b, &f) == nil {
		for repo, p := range f.Projects {
			if p != nil {
				s.projects[repo] = p
			}
		}
	}
	return s, nil
}

// Project is the state of repo, which a caller changes in place; nil when the breaker is off.
func (s *Store) Project(repo string) *Project {
	if s == nil {
		return nil
	}
	p := s.projects[repo]
	if p == nil {
		p = &Project{}
		s.projects[repo] = p
	}
	return p
}

// Save writes the state, replacing the file whole.
func (s *Store) Save() error {
	if s == nil {
		return nil
	}
	b, err := json.MarshalIndent(file{Projects: s.projects}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return fmt.Errorf("breaker: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), File+".*")
	if err != nil {
		return fmt.Errorf("breaker: %w", err)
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
		return fmt.Errorf("breaker: %w", err)
	}
	return nil
}
