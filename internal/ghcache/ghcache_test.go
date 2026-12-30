package ghcache_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/ghcache"
	"github.com/firefly-engineering/quartermaster/internal/ghcache/ghcachetest"
)

const etag = `W/"abc"`

// TestSecondReadIsNotModified: the second identical read sends the kept ETag, gets a 304 and
// returns the same bytes, and the fake counts one full answer and one 304.
func TestSecondReadIsNotModified(t *testing.T) {
	t.Parallel()
	gh := ghcachetest.New()
	gh.Set("repos/o/r/issues/1", etag, `{"title":"T"}`)
	run := ghcache.Open(t.TempDir(), ghcache.DefaultMaxAge, nil).Wrap(gh.Run)

	first, err := run(t.Context(), "api", "repos/o/r/issues/1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := run(t.Context(), "api", "repos/o/r/issues/1")
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) || strings.TrimSpace(string(first)) != `{"title":"T"}` {
		t.Errorf("first %q, second %q", first, second)
	}
	if full, nm := gh.Answers(); full != 1 || nm != 1 {
		t.Errorf("full %d, not modified %d; want 1 and 1", full, nm)
	}
	want := []string{"api", "-i", "-H", "If-None-Match: " + etag, "repos/o/r/issues/1"}
	if calls := gh.Calls(); !slices.Equal(calls[1], want) {
		t.Errorf("second call %q, want %q", calls[1], want)
	}
}

// TestChangedBodyIsServed: a changed answer is a 200 with the new body, which the next read
// then gets as a 304.
func TestChangedBodyIsServed(t *testing.T) {
	t.Parallel()
	gh := ghcachetest.New()
	gh.Set("e", `"1"`, `{"v":1}`)
	run := ghcache.Open("", ghcache.DefaultMaxAge, nil).Wrap(gh.Run)
	_, _ = run(t.Context(), "api", "e")
	gh.Set("e", `"2"`, `{"v":2}`)
	for range 2 {
		out, err := run(t.Context(), "api", "e")
		if err != nil || strings.TrimSpace(string(out)) != `{"v":2}` {
			t.Fatalf("out %q, err %v", out, err)
		}
	}
	if full, nm := gh.Answers(); full != 2 || nm != 1 {
		t.Errorf("full %d, not modified %d; want 2 and 1", full, nm)
	}
}

// TestPersistsAcrossOpens: a cache opened again on the same directory still has the ETag.
func TestPersistsAcrossOpens(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gh := ghcachetest.New()
	gh.Set("e", etag, `[1]`)
	_, _ = ghcache.Open(dir, ghcache.DefaultMaxAge, nil).Wrap(gh.Run)(t.Context(), "api", "e")
	out, err := ghcache.Open(dir, ghcache.DefaultMaxAge, nil).Wrap(gh.Run)(t.Context(), "api", "e")
	if err != nil || strings.TrimSpace(string(out)) != `[1]` {
		t.Fatalf("out %q, err %v", out, err)
	}
	if _, nm := gh.Answers(); nm != 1 {
		t.Errorf("not modified %d, want 1", nm)
	}
}

// TestCorruptCacheIsIgnored: a garbled file is an empty cache, and the next store replaces it.
func TestCorruptCacheIsIgnored(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ghcache.File), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	gh := ghcachetest.New()
	gh.Set("e", etag, `{}`)
	c := ghcache.Open(dir, ghcache.DefaultMaxAge, nil)
	if c.Len() != 0 {
		t.Fatalf("len %d", c.Len())
	}
	if _, err := c.Wrap(gh.Run)(t.Context(), "api", "e"); err != nil {
		t.Fatal(err)
	}
	if ghcache.Open(dir, ghcache.DefaultMaxAge, nil).Len() != 1 {
		t.Error("the corrupt file was not replaced")
	}
}

// TestEntriesExpireByAge: an entry not stored or served within maxAge is dropped on open, and
// a store drops the others that have expired.
func TestEntriesExpireByAge(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	gh := ghcachetest.New()
	gh.Set("old", etag, `{}`)
	gh.Set("new", etag, `{}`)
	run := ghcache.Open(dir, time.Hour, clock).Wrap(gh.Run)
	_, _ = run(t.Context(), "api", "old")

	now = now.Add(2 * time.Hour)
	if n := ghcache.Open(dir, time.Hour, clock).Len(); n != 0 {
		t.Errorf("an expired entry survived open: %d", n)
	}
	_, _ = run(t.Context(), "api", "new") // the store prunes "old" from the same cache
	if n := ghcache.Open(dir, time.Hour, clock).Len(); n != 1 {
		t.Errorf("len %d, want 1", n)
	}
}

// TestUncacheableCallsPassThrough: a mutation, a graphql call or a read with a header goes to
// gh as it came.
func TestUncacheableCallsPassThrough(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"api", "--method", "PUT", "repos/o/r/pulls/1/merge-async"},
		{"api", "graphql", "-f", "query=x"},
		{"api", "-H", "Accept: x", "e"},
		{"issue", "list"},
	} {
		gh := ghcachetest.New()
		gh.Set("e", etag, `{}`)
		_, _ = ghcache.Open("", ghcache.DefaultMaxAge, nil).Wrap(gh.Run)(t.Context(), args...)
		if calls := gh.Calls(); len(calls) != 1 || !slices.Equal(calls[0], args) {
			t.Errorf("%q went as %q", args, calls)
		}
	}
}

// TestPaginatedReads: a one-page paginated read is cached, a multi-page one is read in full
// every time.
func TestPaginatedReads(t *testing.T) {
	t.Parallel()
	gh := ghcachetest.New()
	gh.Set("one", etag, `[1]`)
	gh.Set("many", etag, `[1]`, `[2]`)
	run := ghcache.Open("", ghcache.DefaultMaxAge, nil).Wrap(gh.Run)
	for range 2 {
		out, err := run(t.Context(), "api", "--paginate", "one")
		if err != nil || strings.TrimSpace(string(out)) != `[1]` {
			t.Fatalf("one: %q %v", out, err)
		}
	}
	if full, nm := gh.Answers(); full != 1 || nm != 1 {
		t.Errorf("one page: full %d, not modified %d", full, nm)
	}
	for range 2 {
		out, err := run(t.Context(), "api", "--paginate", "many")
		if err != nil || strings.Join(strings.Fields(string(out)), " ") != `[1] [2]` {
			t.Fatalf("many: %q %v", out, err)
		}
	}
	if full, nm := gh.Answers(); full != 3 || nm != 1 {
		t.Errorf("many pages: full %d, not modified %d; want 3 and 1", full, nm)
	}
}

// TestErrorsPass: a failing read, as a 404, is gh's error, and a 304 with nothing kept is too.
func TestErrorsPass(t *testing.T) {
	t.Parallel()
	run := ghcache.Open("", ghcache.DefaultMaxAge, nil).Wrap(ghcachetest.New().Run)
	if _, err := run(t.Context(), "api", "missing"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("err %v", err)
	}
}

// TestIdentitiesShareNothing: what one identity read is neither served to another nor revalidated for it, in one
// process or across two, and the default one's entries keep their keys.
func TestIdentitiesShareNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const endpoint = "repos/o/r/issues/1"
	identities := map[string]string{"": `"default"`, "/gh/work": `"work"`, "/gh/other": `"other"`}
	fakes := map[string]*ghcachetest.GH{}
	for identity, title := range identities {
		fakes[identity] = ghcachetest.New()
		fakes[identity].Set(endpoint, etag, title) // the same ETag for each
	}
	for round := range 2 {
		c := ghcache.Open(dir, ghcache.DefaultMaxAge, nil)
		for identity, title := range identities {
			out, err := c.WrapAs(identity, fakes[identity].Run)(t.Context(), "api", endpoint)
			if err != nil || strings.TrimSpace(string(out)) != title {
				t.Errorf("round %d: identity %q read %q, %v, want %q", round, identity, out, err, title)
			}
			if full, _ := fakes[identity].Answers(); full != 1 {
				t.Errorf("round %d: identity %q was answered in full %d times, want once", round, identity, full)
			}
		}
	}
	if _, err := ghcache.Open(dir, ghcache.DefaultMaxAge, nil).Wrap(fakes[""].Run)(t.Context(), "api", endpoint); err != nil {
		t.Fatal(err)
	}
	if full, _ := fakes[""].Answers(); full != 1 {
		t.Error("Wrap does not read what the default identity kept")
	}
}
