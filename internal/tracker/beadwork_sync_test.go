package tracker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// syncBW is a fake bw whose sync fails when syncErr is set, and that logs every call.
type syncBW struct {
	syncErr error
	calls   []string
}

func (f *syncBW) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, args[0])
	switch args[0] {
	case "sync":
		return nil, f.syncErr
	case "show":
		return []byte(bwTaskJSON), nil
	case "ready":
		return []byte("[]"), nil
	case "history":
		return []byte(`[{"hash":"c","timestamp":"2026-05-22 07:05","author":"ann","intent":"reopen bw-a1b2"}]`), nil
	case "create":
		return []byte("bw-c3d4\n"), nil
	}
	return nil, nil
}

func (f *syncBW) tracker() *SyncedBeadwork {
	return NewSyncedBeadwork(NewBeadwork(f.run, func(p string) (string, error) { return "/c/" + p, nil }))
}

func TestSyncedAroundReadsAndWrites(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		do   func(*SyncedBeadwork) error
		want []string
	}{
		{"Issue", func(s *SyncedBeadwork) error { _, err := s.Issue(t.Context(), bwRef); return err }, []string{"sync", "show"}},
		{"Ready", func(s *SyncedBeadwork) error { _, err := s.Ready(t.Context(), "o/r", Filter{}); return err }, []string{"sync", "ready"}},
		{"ReopenedAt", func(s *SyncedBeadwork) error { _, err := s.ReopenedAt(t.Context(), bwRef); return err }, []string{"sync", "history"}},
		{"Comment", func(s *SyncedBeadwork) error { return s.Comment(t.Context(), bwRef, "hi") }, []string{"show", "comment", "sync"}},
		{"SetLabel", func(s *SyncedBeadwork) error { return s.SetLabel(t.Context(), bwRef, "x", true) }, []string{"show", "label", "sync"}},
		{"SetState", func(s *SyncedBeadwork) error { return s.SetState(t.Context(), bwRef, Closed, "") }, []string{"show", "close", "sync"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &syncBW{}
			s := f.tracker()
			if err := tc.do(s); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(f.calls, tc.want) {
				t.Errorf("calls %v, want %v", f.calls, tc.want)
			}
			if w := s.Warnings(); len(w) != 0 {
				t.Errorf("warnings %v", w)
			}
		})
	}
}

func TestSyncedFailingSyncWarns(t *testing.T) {
	t.Parallel()
	f := &syncBW{syncErr: errors.New("offline")}
	s := f.tracker()
	if is, err := s.Issue(t.Context(), bwRef); err != nil || is.Title != "T" {
		t.Fatalf("read with a failing sync: %+v, %v", is, err)
	}
	if at, err := s.ReopenedAt(t.Context(), bwRef); err != nil || at.IsZero() {
		t.Fatalf("ReopenedAt with a failing sync: %v, %v", at, err)
	}
	if err := s.Comment(t.Context(), bwRef, "hi"); err != nil {
		t.Fatalf("write with a failing sync: %v", err)
	}
	w := s.Warnings()
	if len(w) != 3 || !strings.Contains(w[0], "o/r: bw sync failed") || !strings.Contains(w[0], "offline") {
		t.Errorf("warnings %v", w)
	}
	if w := s.Warnings(); len(w) != 0 {
		t.Errorf("Warnings did not drain: %v", w)
	}
}

func TestSyncedFailedWriteDoesNotSync(t *testing.T) {
	t.Parallel()
	f := &syncBW{}
	s := f.tracker()
	if err := s.Comment(t.Context(), Ref{Repo: "o/r", Task: "bw-zzzz"}, "x"); err == nil {
		t.Fatal("want an error: the task shows another id")
	}
	if slices.Contains(f.calls, "sync") {
		t.Errorf("calls %v", f.calls)
	}
}

func TestSyncedRefusesOtherRefsUnsynced(t *testing.T) {
	t.Parallel()
	f := &syncBW{}
	if _, err := f.tracker().Issue(t.Context(), Ref{Repo: "o/r", N: 1}); err == nil || len(f.calls) != 0 {
		t.Errorf("err %v, calls %v", err, f.calls)
	}
	if _, err := f.tracker().ReopenedAt(t.Context(), Ref{Repo: "o/r", N: 1}); err == nil || len(f.calls) != 0 {
		t.Errorf("ReopenedAt err %v, calls %v", err, f.calls)
	}
}

func TestSyncedCreateSyncsAfter(t *testing.T) {
	t.Parallel()
	f := &syncBW{syncErr: errors.New("offline")}
	s := f.tracker()
	ref, err := s.Create(t.Context(), "o/r", NewTask{Title: "T"})
	if err != nil || ref.Task != "bw-c3d4" {
		t.Fatalf("ref %+v, err %v: a failed sync is a warning", ref, err)
	}
	if !slices.Equal(f.calls, []string{"create", "sync"}) {
		t.Errorf("calls %v", f.calls)
	}
	if w := s.Warnings(); len(w) != 1 || !strings.Contains(w[0], "offline") {
		t.Errorf("warnings %v", w)
	}
}

func TestSyncedCreateFailureSyncsNothing(t *testing.T) {
	t.Parallel()
	f := &syncBW{}
	if _, err := f.tracker().Create(t.Context(), "o/r", NewTask{Title: "--x"}); err == nil {
		t.Fatal("want an error")
	}
	if len(f.calls) != 0 {
		t.Errorf("calls %v", f.calls)
	}
}
