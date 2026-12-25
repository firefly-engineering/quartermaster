package tracker

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// SyncedBeadwork is a [Beadwork] that runs `bw sync` before each of its reads and after each of
// its writes (ADR 0017), in the project's main checkout, so a read sees the other machine's
// tasks and a write reaches the private remote. A sync that fails is a warning, never an error:
// a read goes on with local data and a write has already landed locally. Warnings collects
// them, for the caller to show.
//
// Ready, Triage, Issue and ReopenedAt sync before they read; Comment, SetLabel, SetState and
// Create sync after the write succeeds. A write that fails syncs nothing.
type SyncedBeadwork struct {
	bw *Beadwork

	mu       sync.Mutex
	warnings []string
}

// NewSyncedBeadwork is bw with its sync around reads and writes.
func NewSyncedBeadwork(bw *Beadwork) *SyncedBeadwork { return &SyncedBeadwork{bw: bw} }

var _ Tracker = (*SyncedBeadwork)(nil)

// Warnings returns the failed syncs since the last call, one line each, and forgets them.
func (s *SyncedBeadwork) Warnings() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.warnings
	s.warnings = nil
	return w
}

// sync runs `bw sync` for project, and records a failure as a warning.
func (s *SyncedBeadwork) sync(ctx context.Context, project string) {
	if _, err := s.bw.bw(ctx, project, "sync"); err != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.warnings = append(s.warnings, fmt.Sprintf("%s: bw sync failed, so its private tracker may be stale or unpushed: %v", project, err))
	}
}

// Issue syncs, then reads ref.
func (s *SyncedBeadwork) Issue(ctx context.Context, ref Ref) (Issue, error) {
	if err := beadwork(ref); err != nil {
		return Issue{}, err
	}
	s.sync(ctx, ref.Repo)
	return s.bw.Issue(ctx, ref)
}

// Ready syncs, then lists project's ready tasks.
func (s *SyncedBeadwork) Ready(ctx context.Context, project string, filter Filter) ([]Issue, error) {
	if !ValidRepo(project) {
		return s.bw.Ready(ctx, project, filter) // refuses it
	}
	s.sync(ctx, project)
	return s.bw.Ready(ctx, project, filter)
}

// Triage syncs, then lists project's tasks awaiting triage.
func (s *SyncedBeadwork) Triage(ctx context.Context, project string) ([]Issue, error) {
	if !ValidRepo(project) {
		return s.bw.Triage(ctx, project) // refuses it
	}
	s.sync(ctx, project)
	return s.bw.Triage(ctx, project)
}

// ReopenedAt syncs, then reads when ref was last reopened.
func (s *SyncedBeadwork) ReopenedAt(ctx context.Context, ref Ref) (time.Time, error) {
	if err := beadwork(ref); err != nil {
		return time.Time{}, err
	}
	s.sync(ctx, ref.Repo)
	return s.bw.ReopenedAt(ctx, ref)
}

// write runs do, then syncs the project if it succeeded.
func (s *SyncedBeadwork) write(ctx context.Context, ref Ref, do func() error) error {
	if err := do(); err != nil {
		return err
	}
	s.sync(ctx, ref.Repo)
	return nil
}

// Comment comments on ref, then syncs.
func (s *SyncedBeadwork) Comment(ctx context.Context, ref Ref, body string) error {
	return s.write(ctx, ref, func() error { return s.bw.Comment(ctx, ref, body) })
}

// SetLabel sets a label on ref, then syncs.
func (s *SyncedBeadwork) SetLabel(ctx context.Context, ref Ref, label string, on bool) error {
	return s.write(ctx, ref, func() error { return s.bw.SetLabel(ctx, ref, label, on) })
}

// SetState sets ref's state, then syncs.
func (s *SyncedBeadwork) SetState(ctx context.Context, ref Ref, state State, reason Reason) error {
	return s.write(ctx, ref, func() error { return s.bw.SetState(ctx, ref, state, reason) })
}

// Create creates a task of project, then syncs.
func (s *SyncedBeadwork) Create(ctx context.Context, project string, t NewTask) (Ref, error) {
	ref, err := s.bw.Create(ctx, project, t)
	if err != nil {
		return Ref{}, err
	}
	s.sync(ctx, project)
	return ref, nil
}
