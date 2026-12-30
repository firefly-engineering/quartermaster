package dispatch

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/readystate"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
)

// TestReadyWatermark drives the pass over a fake tracker and a fake clock: the second pass asks
// with the watermark and still dispatches the issue it did not get back, a failing pass keeps
// the watermark, and 24 hours after the full list the list is full again.
func TestReadyWatermark(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), readystate.File)
	t0 := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	f := trackertest.New(t)
	f.Add(ready("o/r", 1))
	cfg := ghCfg(9, "o/r")
	pass := func(now time.Time) (*notes, error) {
		n := &notes{}
		st := readystate.Open(path, now)
		var out bytes.Buffer
		err := Pass{Notes: n, GitHub: f, Out: &out, Ready: st}.Run(t.Context(), cfg)
		if serr := st.Save(); serr != nil {
			t.Fatal(serr)
		}
		return n, err
	}
	sinces := func() []time.Time {
		var s []time.Time
		for _, fl := range f.Filters() {
			s = append(s, fl.Since)
		}
		return s
	}

	if _, err := pass(t0); err != nil {
		t.Fatal(err)
	}
	f.Add(ready("o/r", 2))
	f.Touch(tracker.Ref{Repo: "o/r", N: 2}, t0.Add(time.Minute))
	n, err := pass(t0.Add(10 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(n.log, "\n"); !strings.Contains(got, "dispatch r-1 fresh") || !strings.Contains(got, "dispatch r-2 fresh") {
		t.Errorf("the second pass lost an issue the changes did not return:\n%s", got)
	}
	want := []time.Time{{}, t0.Add(-readystate.Overlap)}
	if got := sinces(); !slices.EqualFunc(got, want, time.Time.Equal) {
		t.Fatalf("asked since %v, want %v", got, want)
	}

	f.FailReady("o/r", errors.New("boom"))
	if _, err := pass(t0.Add(20 * time.Minute)); err == nil {
		t.Fatal("a failing listing is no error")
	}
	f.FailReady("o/r", nil)
	if _, err := pass(t0.Add(30 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	want = append(want, t0.Add(10*time.Minute-readystate.Overlap), t0.Add(10*time.Minute-readystate.Overlap))
	if got := sinces(); !slices.EqualFunc(got, want, time.Time.Equal) {
		t.Fatalf("after a failure asked since %v, want %v", got, want)
	}

	if _, err := pass(t0.Add(readystate.FullEvery)); err != nil {
		t.Fatal(err)
	}
	if got := sinces(); !got[len(got)-1].IsZero() {
		t.Errorf("24 h later asked since %v, want the full list", got[len(got)-1])
	}
}

// TestReadyStateCorruptListsInFull is the acceptance of a corrupt state file: a full list, no error.
func TestReadyStateCorruptListsInFull(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/r", 1))
	n := &notes{day: worklog.Day{}}
	st := readystate.Open(writeJunk(t), time.Now())
	if err := (Pass{Notes: n, GitHub: f, Ready: st}).Run(t.Context(), ghCfg(9, "o/r")); err != nil {
		t.Fatal(err)
	}
	if got := f.Filters(); len(got) != 1 || !got[0].Since.IsZero() {
		t.Errorf("filters %+v", got)
	}
}

func writeJunk(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), readystate.File)
	if err := os.WriteFile(p, []byte("{\"listings\": 3"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestWildcardOwnerWatermark: the owner's one search goes through the watermark too, under the
// key `<owner>/*`. The second pass asks it with since, and gets an issue that came in since, while
// one that closed leaves the set; no per-repo list runs.
func TestWildcardOwnerWatermark(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), readystate.File)
	t0 := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	f := trackertest.New(t)
	f.Add(ready("acme/web", 1))
	f.Add(ready("acme/api", 2))
	cfg := wildcardCfg(t, nil, nil)
	pass := func(now time.Time) *notes {
		n := &notes{}
		st := readystate.Open(path, now)
		var out bytes.Buffer
		if err := (Pass{Notes: n, GitHub: f, Out: &out, Ready: st}).Run(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		if err := st.Save(); err != nil {
			t.Fatal(err)
		}
		return n
	}
	pass(t0)
	f.Add(ready("acme/docs", 3))
	f.Touch(tracker.Ref{Repo: "acme/docs", N: 3}, t0.Add(time.Minute))
	f.Add(tracker.Issue{Ref: tracker.Ref{Repo: "acme/api", N: 2}, State: tracker.Closed, Labels: []string{tracker.Label}})
	f.Touch(tracker.Ref{Repo: "acme/api", N: 2}, t0.Add(2*time.Minute))
	got := strings.Join(pass(t0.Add(10*time.Minute)).log, "\n")
	for _, want := range []string{"dispatch web-1 fresh", "dispatch docs-3 fresh"} {
		if !strings.Contains(got, want) {
			t.Errorf("second pass log lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "api-2") {
		t.Errorf("a closed issue was dispatched:\n%s", got)
	}
	qs := f.OwnerQueries()
	if len(qs) != 2 || !qs[0].Since.IsZero() || !qs[1].Since.Equal(t0.Add(-readystate.Overlap)) {
		t.Errorf("owner searches %+v, want a full one, then one since the watermark", qs)
	}
	if got := f.Filters(); len(got) != 0 {
		t.Errorf("per-repo lists ran %d times, want none", len(got))
	}
}

// asIdentity reads GitHub as the identity named.
type asIdentity struct {
	tracker.Tracker
	name string
}

func (a asIdentity) Identity(string) string { return a.name }

// A listing kept as one identity is not built on as another, and the default one's signature is what it was.
func TestReadyListingIsOfItsIdentity(t *testing.T) {
	t.Parallel()
	sig := func(gh tracker.Tracker) string {
		return (&run{Pass: Pass{GitHub: gh}}).filterSig("o/r", tracker.Filter{GitHub: "q"})
	}
	def := sig(asIdentity{})
	if plain := sig(nil); def != plain || def == sig(asIdentity{name: "work"}) {
		t.Errorf("signatures: default %q, plain %q, work %q", def, plain, sig(asIdentity{name: "work"}))
	}
}
