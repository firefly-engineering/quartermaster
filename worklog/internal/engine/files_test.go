package engine

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// writeTwo is a Tx creating items/a.md and changing the journal.
func writeTwo(r Reader) (Plan, error) {
	if _, _, err := r.Read("items/a.md"); err != nil {
		return Plan{}, err
	}
	raw, _, err := r.Read(date + ".md")
	if err != nil {
		return Plan{}, err
	}
	out := strings.Replace(string(raw), "testing.", "created a.", 1)
	return Plan{Headline: "create a", Writes: []Write{
		{Rel: "items/a.md", Src: []byte("---\nstate: TODO\n---\n")},
		{Rel: date + ".md", Src: []byte(out), Journal: true},
	}}, nil
}

func TestMutateFilesCommitsOnceForTwoFiles(t *testing.T) {
	t.Parallel()
	v := newVault(t, fixture, true)
	res, err := v.MutateFiles(t.Context(), date, "item_upsert", writeTwo)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Committed || !res.Changed || len(res.Files) != 2 {
		t.Fatalf("result %+v", res)
	}
	if got := v.read(t); !strings.Contains(got, "created a.") {
		t.Errorf("journal:\n%s", got)
	}
	if b, err := os.ReadFile(filepath.Join(v.Repo, "worklog", "items", "a.md")); err != nil || !strings.Contains(string(b), "TODO") {
		t.Errorf("record: %q %v", b, err)
	}
	d := v.descriptions(t)
	if d[0] != "worklog("+date+"): item_upsert: create a" || d[1] != "chore(vault): ignore .quartermaster/" {
		t.Errorf("descriptions %q", d)
	}
	files := strings.Fields(v.jj(t, "diff", "-r", "@-", "--name-only"))
	slices.Sort(files)
	want := []string{"worklog/2026-10-18.md", "worklog/items/a.md"}
	if !slices.Equal(files, want) {
		t.Errorf("commit holds %q, want %q", files, want)
	}
}

func TestMutateFilesRestoresEveryFileWhenTheCommitFails(t *testing.T) {
	t.Parallel()
	v := failingJJ(t, "")
	_, err := v.MutateFiles(t.Context(), date, "t", writeTwo)
	if err == nil || !strings.Contains(err.Error(), "signing failed") {
		t.Fatalf("got %v, want the commit's error", err)
	}
	if got := v.read(t); got != fixture {
		t.Errorf("the journal was not restored:\n%s", got)
	}
	if _, serr := os.Stat(filepath.Join(v.Repo, "worklog", "items", "a.md")); !errors.Is(serr, os.ErrNotExist) {
		t.Errorf("the new record stayed: %v", serr)
	}
	ents, _ := os.ReadDir(filepath.Join(v.Repo, "worklog", "items"))
	for _, e := range ents {
		t.Errorf("stray in items/: %s", e.Name())
	}
}

func TestMutateFilesRestoresAnUpdatedRecordWhenTheCommitFails(t *testing.T) {
	t.Parallel()
	v := failingJJ(t, "")
	rec := filepath.Join(v.Repo, "worklog", "items", "a.md")
	if err := os.MkdirAll(filepath.Dir(rec), 0o755); err != nil {
		t.Fatal(err)
	}
	const was = "---\nstate: TODO\nx: 1\n---\nbody\n"
	if err := os.WriteFile(rec, []byte(was), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := v.MutateFiles(t.Context(), date, "t", func(r Reader) (Plan, error) {
		raw, _, _ := r.Read("items/a.md")
		return Plan{Headline: "h", Writes: []Write{{Rel: "items/a.md", Src: []byte(strings.Replace(string(raw), "TODO", "DONE", 1))}}}, nil
	})
	if err == nil {
		t.Fatal("want the commit's error")
	}
	if b, _ := os.ReadFile(rec); string(b) != was {
		t.Errorf("record not restored: %q", b)
	}
}

func TestMutateFilesRetriesWhenAReadFileChanges(t *testing.T) {
	t.Parallel()
	v := newVault(t, fixture, false)
	rec := filepath.Join(v.Repo, "worklog", "items", "a.md")
	// Obsidian creates the record between the Tx's read and the rename.
	v.beforeCheck = func(attempt int) {
		if attempt == 0 {
			_ = os.MkdirAll(filepath.Dir(rec), 0o755)
			_ = os.WriteFile(rec, []byte("---\nstate: DONE\n---\n"), 0o644)
		}
	}
	calls := 0
	res, err := v.MutateFiles(t.Context(), date, "t", func(r Reader) (Plan, error) {
		calls++
		raw, existed, _ := r.Read("items/a.md")
		if existed {
			return Plan{Headline: "h"}, nil // someone made it: nothing to do
		}
		return Plan{Headline: "h", Writes: []Write{{Rel: "items/a.md", Src: raw}, {Rel: "items/b.md", Src: []byte("x")}}}, nil
	})
	if err == nil {
		// b.md was not read first
		t.Fatalf("a write of an unread file went through: %+v", res)
	}
	calls = 0
	res, err = v.MutateFiles(t.Context(), date, "t", func(r Reader) (Plan, error) {
		calls++
		_, existed, _ := r.Read("items/a.md")
		if existed {
			return Plan{Headline: "h"}, nil
		}
		return Plan{Headline: "h", Writes: []Write{{Rel: "items/a.md", Src: []byte("mine")}}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || res.Changed {
		t.Errorf("%d calls, result %+v", calls, res)
	}
	if b, _ := os.ReadFile(rec); !strings.Contains(string(b), "DONE") {
		t.Errorf("the developer's record was overwritten: %q", b)
	}
}

func TestMutateFilesWritesABaseFile(t *testing.T) {
	t.Parallel()
	v := newVault(t, fixture, true)
	res, err := v.MutateFiles(t.Context(), date, "dashboard", func(r Reader) (Plan, error) {
		if _, _, err := r.Read("Work items.base"); err != nil {
			return Plan{}, err
		}
		return Plan{Headline: "dashboard", Writes: []Write{{Rel: "Work items.base", Src: []byte("views: []\n")}}}, nil
	})
	if err != nil || !res.Committed || !res.Changed {
		t.Fatalf("result %+v, err %v", res, err)
	}
	if b, err := os.ReadFile(filepath.Join(v.Repo, "worklog", "Work items.base")); err != nil || string(b) != "views: []\n" {
		t.Errorf("base: %q %v", b, err)
	}
}

func TestMutateFilesRefusesBadPaths(t *testing.T) {
	t.Parallel()
	v := newVault(t, fixture, false)
	for _, rel := range []string{"../x.md", "/x.md", "items/../../x.md", ".quartermaster/x.md", "items/a.txt", ".obsidian/app.json", "x.base.tmp.1", ".obsidian/../x.css", "x.css.tmp.1", ".base", "items//a.md", "a.md.tmp.1", ""} {
		_, err := v.MutateFiles(t.Context(), date, "t", func(r Reader) (Plan, error) {
			_, _, err := r.Read(rel)
			return Plan{}, err
		})
		if !errors.Is(err, ErrBadPath) {
			t.Errorf("%q: got %v, want ErrBadPath", rel, err)
		}
	}
}

func TestMutateFilesRefusesAnUnparseableJournal(t *testing.T) {
	t.Parallel()
	v := newVault(t, fixture, false)
	_, err := v.MutateFiles(t.Context(), date, "t", func(r Reader) (Plan, error) {
		_, _, _ = r.Read(date + ".md")
		return Plan{Headline: "h", Writes: []Write{{Rel: date + ".md", Src: []byte("## Nope\n"), Journal: true}}}, nil
	})
	if !errors.Is(err, ErrUnparseable) {
		t.Errorf("got %v, want ErrUnparseable", err)
	}
	if v.read(t) != fixture {
		t.Error("the journal was written")
	}
}

func TestReadDirListsMarkdownFiles(t *testing.T) {
	t.Parallel()
	v := newVault(t, fixture, false)
	dir := filepath.Join(v.Repo, "worklog", "items")
	_ = os.MkdirAll(dir, 0o755)
	for _, n := range []string{"b.md", "a.md", "c.txt"} {
		_ = os.WriteFile(filepath.Join(dir, n), nil, 0o644)
	}
	var got, none []string
	_, err := v.MutateFiles(t.Context(), date, "t", func(r Reader) (Plan, error) {
		var err error
		if got, err = r.ReadDir("items"); err != nil {
			return Plan{}, err
		}
		none, err = r.ReadDir("nothing")
		return Plan{Headline: "h"}, err
	})
	if err != nil || !slices.Equal(got, []string{"a.md", "b.md"}) || len(none) != 0 {
		t.Errorf("%q %q %v", got, none, err)
	}
}

// TestMutatorsOfDifferentFilesSerialise: the lock is the vault's, so a record write and a note
// write never run at once.
func TestMutateFilesAndMutateShareOneLock(t *testing.T) {
	t.Parallel()
	v := newVault(t, fixture, true)
	v.LockTimeout = time.Minute // each mutation commits through jj: a loaded machine is slow
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 3 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := v.MutateFiles(t.Context(), date, "t", func(r Reader) (Plan, error) {
				rel := "items/r" + string(rune('a'+i)) + ".md"
				_, _, _ = r.Read(rel)
				return Plan{Headline: "h", Writes: []Write{{Rel: rel, Src: []byte("x")}}}, nil
			})
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, err := v.Mutate(t.Context(), date, "t", tick("renew"))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}
