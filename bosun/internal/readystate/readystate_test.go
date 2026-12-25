package readystate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
)

var t0 = time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)

func ref(n int) tracker.Ref { return tracker.Ref{Repo: "o/r", N: n} }

// asks is a Listing over a fake tracker that records each since it was asked with.
type asks struct {
	fake   *trackertest.Fake
	sinces []time.Time
}

func (a *asks) list(since time.Time) ([]tracker.Issue, error) {
	a.sinces = append(a.sinces, since)
	return a.fake.Ready(context.Background(), "o/r", tracker.Filter{Since: since})
}

func refs(is []tracker.Issue) []int {
	var out []int
	for _, i := range is {
		out = append(out, i.Ref.N)
	}
	return out
}

func add(f *trackertest.Fake, n int, at time.Time, labels ...string) {
	f.Add(tracker.Issue{Ref: ref(n), Labels: labels})
	f.Touch(ref(n), at)
}

func TestSecondPassAsksWithWatermarkThenDailyFull(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), File)
	f := trackertest.New(t)
	a := &asks{fake: f}
	// Pass 1: nothing stored, a full list. The fake's full listing is Since zero: it lists open
	// ready issues, so it needs a Touch-free issue too.
	add(f, 1, t0.Add(-time.Hour), tracker.Label)
	full := func(since time.Time) ([]tracker.Issue, error) {
		if since.IsZero() {
			a.sinces = append(a.sinces, since)
			return f.Ready(context.Background(), "o/r", tracker.Filter{})
		}
		return a.list(since)
	}
	s := Open(path, t0)
	got, err := s.List("o/r", "", full)
	if err != nil || !slices.Equal(refs(got), []int{1}) {
		t.Fatalf("pass 1: %v %v", refs(got), err)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}

	// Pass 2, ten minutes later: asks for the changes since t0 - Overlap; #2 is new, #1 untouched
	// stays by the kept set.
	add(f, 2, t0.Add(time.Minute), tracker.Label)
	s = Open(path, t0.Add(10*time.Minute))
	got, err = s.List("o/r", "", full)
	if err != nil || !slices.Equal(refs(got), []int{2, 1}) {
		t.Fatalf("pass 2: %v %v", refs(got), err)
	}
	if want := t0.Add(-Overlap); !a.sinces[len(a.sinces)-1].Equal(want) {
		t.Errorf("pass 2 asked since %v, want %v", a.sinces[len(a.sinces)-1], want)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}

	// Pass 3: the listing fails. The watermark stays where pass 2 left it.
	failing := func(time.Time) ([]tracker.Issue, error) { return nil, errors.New("boom") }
	s = Open(path, t0.Add(20*time.Minute))
	if _, err := s.List("o/r", "", failing); err == nil {
		t.Fatal("failure swallowed")
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	// Pass 4: #1 closed, #2 lost its label; both come back changed and leave the set. The query
	// reaches back from pass 2's start, not pass 3's.
	f.Add(tracker.Issue{Ref: ref(1), State: tracker.Closed, Labels: []string{tracker.Label}})
	f.Touch(ref(1), t0.Add(25*time.Minute))
	f.Add(tracker.Issue{Ref: ref(2)})
	f.Touch(ref(2), t0.Add(26*time.Minute))
	s = Open(path, t0.Add(30*time.Minute))
	got, err = s.List("o/r", "", full)
	if err != nil || len(got) != 0 {
		t.Fatalf("pass 4: %v %v", refs(got), err)
	}
	if want := t0.Add(10*time.Minute - Overlap); !a.sinces[len(a.sinces)-1].Equal(want) {
		t.Errorf("pass 4 asked since %v, want %v", a.sinces[len(a.sinces)-1], want)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}

	// 24 h after the last full list: full again, and it replaces the kept set (an untouched
	// issue appears).
	f.Add(tracker.Issue{Ref: ref(9), Labels: []string{tracker.Label}}) // never touched: only a full list sees it
	s = Open(path, t0.Add(FullEvery))
	got, err = s.List("o/r", "", full)
	if err != nil || !slices.Equal(refs(got), []int{9}) || !a.sinces[len(a.sinces)-1].IsZero() {
		t.Fatalf("daily: %v %v last since %v", refs(got), err, a.sinces[len(a.sinces)-1])
	}
}

func TestFullWhenStateIsUnusable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	good := func(since time.Time) ([]tracker.Issue, error) { return nil, nil }
	var sinces []time.Time
	rec := func(since time.Time) ([]tracker.Issue, error) {
		sinces = append(sinces, since)
		return nil, nil
	}
	s := Open(filepath.Join(dir, File), t0)
	if _, err := s.List("k", "a", good); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, File)
	for name, tc := range map[string]struct {
		prep func()
		sig  string
		now  time.Time
	}{
		"corrupt":      {prep: func() { _ = os.WriteFile(path, []byte("{not json"), 0o644) }, sig: "a", now: t0.Add(time.Minute)},
		"empty":        {prep: func() { _ = os.WriteFile(path, nil, 0o644) }, sig: "a", now: t0.Add(time.Minute)},
		"missing":      {prep: func() { _ = os.Remove(path) }, sig: "a", now: t0.Add(time.Minute)},
		"other filter": {prep: func() {}, sig: "b", now: t0.Add(time.Minute)},
		"clock back":   {prep: func() {}, sig: "a", now: t0.Add(-time.Hour)},
	} {
		sinces = nil
		s := Open(path, t0)
		if _, err := s.List("k", "a", good); err != nil {
			t.Fatal(err)
		}
		if err := s.Save(); err != nil {
			t.Fatal(err)
		}
		tc.prep()
		s = Open(path, tc.now)
		if _, err := s.List("k", tc.sig, rec); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(sinces) != 1 || !sinces[0].IsZero() {
			t.Errorf("%s: asked %v, want one full list", name, sinces)
		}
	}
}

func TestNoPathKeepsNothing(t *testing.T) {
	t.Parallel()
	s := Open("", t0)
	if _, err := s.List("k", "", func(time.Time) ([]tracker.Issue, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
}

// TestTruncatedChangesListFallsBackToFull: a changes list that fills its limit (ErrTruncated) is
// followed, in the same List call, by the full list, which replaces the kept set and the
// full-listing time. A full list that fails with it is the caller's error, with no second ask.
func TestTruncatedChangesListFallsBackToFull(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), File)
	var sinces []time.Time
	list := func(since time.Time) ([]tracker.Issue, error) {
		sinces = append(sinces, since)
		if !since.IsZero() {
			return nil, fmt.Errorf("200 or more changes: %w", tracker.ErrTruncated)
		}
		return []tracker.Issue{{Ref: ref(7), State: tracker.Open, Labels: []string{tracker.Label}}}, nil
	}
	first := Open(path, t0)
	if _, err := first.List("o/*", "", list); err != nil {
		t.Fatal(err)
	}
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}
	sinces = nil
	s := Open(path, t0.Add(10*time.Minute))
	got, err := s.List("o/*", "", list)
	if err != nil || !slices.Equal(refs(got), []int{7}) {
		t.Fatalf("List = %v %v", refs(got), err)
	}
	if len(sinces) != 2 || sinces[0].IsZero() || !sinces[1].IsZero() {
		t.Errorf("asked since %v, want the changes, then the full list", sinces)
	}
	if e := s.entries["o/*"]; !e.Full.Equal(t0.Add(10 * time.Minute)) {
		t.Errorf("full listing time = %v, want this pass's", e.Full)
	}
	broken := func(since time.Time) ([]tracker.Issue, error) {
		return nil, fmt.Errorf("always: %w", tracker.ErrTruncated)
	}
	if _, err := Open(path, t0.Add(20*time.Minute)).List("o/*", "", broken); !errors.Is(err, tracker.ErrTruncated) {
		t.Errorf("a full list that fails keeps its error: %v", err)
	}
}

// TestIncompleteChangesListKeepsWatermarkAndIssues: a changes listing whose GitHub search reports
// incomplete_results fails without falling back to a full listing, leaving the watermark, last
// full-list time and kept issues unchanged.
func TestIncompleteChangesListKeepsWatermarkAndIssues(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), File)
	var out string
	g := tracker.NewGitHub(func(context.Context, ...string) ([]byte, error) {
		return []byte(out), nil
	})
	var sinces []time.Time
	list := func(since time.Time) ([]tracker.Issue, error) {
		sinces = append(sinces, since)
		return g.ReadyInOwner(t.Context(), tracker.OwnerReadyQuery{Owner: "o", Since: since})
	}

	// Pass 1: full listing keeps #1.
	out = `{"total_count":1,"items":[{"number":1,"title":"a","html_url":"https://github.com/o/r/issues/1","state":"open","labels":[{"name":"ready-for-agent"}],"repository_url":"https://api.github.com/repos/o/r"}]}`
	s := Open(path, t0)
	got, err := s.List("o/*", "", list)
	if err != nil || !slices.Equal(refs(got), []int{1}) {
		t.Fatalf("pass 1: %v %v", refs(got), err)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}

	// Pass 2: incomplete changes listing fails and does not fall back to a full list.
	sinces = nil
	out = `{"total_count":1,"incomplete_results":true,"items":[{"number":1,"title":"a","html_url":"https://github.com/o/r/issues/1","state":"closed","labels":[],"repository_url":"https://api.github.com/repos/o/r"}]}`
	s = Open(path, t0.Add(10*time.Minute))
	if _, err := s.List("o/*", "", list); err == nil {
		t.Fatal("pass 2: incomplete changes listing succeeded")
	}
	if len(sinces) != 1 || sinces[0].IsZero() {
		t.Errorf("pass 2 asked since %v, want one changes listing only", sinces)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}

	// Pass 3: next pass asks from pass 1's watermark and still holds #1, with pass 1's full time.
	sinces = nil
	out = `{"total_count":0,"items":[]}`
	s = Open(path, t0.Add(20*time.Minute))
	got, err = s.List("o/*", "", list)
	if err != nil || !slices.Equal(refs(got), []int{1}) {
		t.Fatalf("pass 3: %v %v, want kept [#1]", refs(got), err)
	}
	if want := t0.Add(-Overlap); len(sinces) != 1 || !sinces[0].Equal(want) {
		t.Errorf("pass 3 asked since %v, want [%v]", sinces, want)
	}
	if e := s.entries["o/*"]; !e.Full.Equal(t0) {
		t.Errorf("full listing time = %v, want %v", e.Full, t0)
	}
}

// TestAnnounce: a ref is announced once until it is released, and the record survives Save and Open.
func TestAnnounce(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), File)
	now := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	s := Open(path, now)
	if !s.Announce("o/r#1") || s.Announce("o/r#1") {
		t.Fatal("the first Announce must say true, the second false")
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s = Open(path, now)
	if s.Announce("o/r#1") {
		t.Error("an announced ref was announced again after a reload")
	}
	s.Release("o/r#1")
	if !s.Announce("o/r#1") {
		t.Error("a released ref is not announced again")
	}
}

func TestNew(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), File)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	s := Open(path, now)
	if s.New("o/r", []string{"o/r#1"}) {
		t.Error("the first listing reported a new issue")
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s = Open(path, now)
	if s.New("o/r", []string{"o/r#1"}) || s.New("o/r", nil) {
		t.Error("nothing was added")
	}
	if !s.New("o/r", []string{"o/r#1"}) {
		t.Error("an issue ready again is not reported")
	}
}

func TestListWhereKeepsWhatKeepPasses(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), File)
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	open := func(n int, labels ...string) tracker.Issue {
		return tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: n}, State: tracker.Open, Labels: labels}
	}
	s := Open(path, at)
	if _, err := s.ListWhere("triage o/*", "candidates", tracker.ListedForTriage, func(time.Time) ([]tracker.Issue, error) {
		return []tracker.Issue{open(1), open(2)}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	got, err := Open(path, at.Add(time.Minute)).ListWhere("triage o/*", "candidates", tracker.ListedForTriage, func(time.Time) ([]tracker.Issue, error) {
		return []tracker.Issue{open(2, tracker.Label), open(3, tracker.LabelNeedsInfo)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var ns []int
	for _, is := range got {
		ns = append(ns, is.Ref.N)
	}
	if !slices.Equal(ns, []int{3, 1}) {
		t.Errorf("kept %v, want 3 and 1", ns)
	}
}
