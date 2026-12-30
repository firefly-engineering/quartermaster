// Package ghcache is the ETag cache of `gh api` GET reads: it keeps the ETag and the body of
// each REST GET read, sends the ETag back as If-None-Match, and serves the kept body when GitHub
// answers 304. A 304 does not count against the rate limit, so a read of something unchanged
// costs nothing, for the tick's reads and refresh's alike. ghcachetest is a fake gh with ETags.
//
// Like every package but main, this one reads neither the environment nor the cwd: main injects
// the directory the cache lives in (bosun's state directory, the worklog's cache directory).
package ghcache

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Runner runs gh with args and returns its standard output; a run that fails returns an error
// whose text carries what gh wrote to standard error.
type Runner = func(ctx context.Context, args ...string) ([]byte, error)

const (
	// File is the cache's file name in the directory the caller gives.
	File = "gh-etag.json"
	// DefaultMaxAge is how long an entry nobody read lives: the cache is bounded by age.
	DefaultMaxAge = 7 * 24 * time.Hour
)

// entry is what one read left: the ETag GitHub gave it and the body it answered with.
type entry struct {
	ETag string    `json:"etag"`
	Body string    `json:"body"`
	At   time.Time `json:"at"` // when the entry was last stored or served
}

// Cache is the (ETag, body) of each GET read, by identity and endpoint, kept in memory and in one file.
// It is safe for concurrent use.
type Cache struct {
	mu      sync.Mutex
	path    string // "" keeps the entries in memory only
	maxAge  time.Duration
	now     func() time.Time
	entries map[string]entry
}

// Open is the cache stored in dir's File, with the entries not stored or served within maxAge
// dropped. A dir of "" keeps it in memory only. A file that is absent, unreadable or corrupt is
// an empty cache, never an error: the cache only ever saves requests. A nil now is time.Now.
func Open(dir string, maxAge time.Duration, now func() time.Time) *Cache {
	if now == nil {
		now = time.Now
	}
	c := &Cache{maxAge: maxAge, now: now, entries: map[string]entry{}}
	if dir == "" {
		return c
	}
	c.path = filepath.Join(dir, File)
	if data, err := os.ReadFile(c.path); err == nil {
		var loaded map[string]entry
		if json.Unmarshal(data, &loaded) == nil {
			for k, e := range loaded {
				if e.ETag != "" && !c.expired(e) {
					c.entries[k] = e
				}
			}
		}
	}
	return c
}

func (c *Cache) expired(e entry) bool { return c.now().Sub(e.At) > c.maxAge }

// Len is the number of entries kept.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Wrap is run with its cacheable calls conditional. A call is cacheable when it is a plain GET
// of one endpoint: `api [--paginate] <endpoint>` and nothing else (no method, field, header or
// graphql). It runs with `-i` and, once an ETag is kept for it, with If-None-Match; a 304 gives
// the kept body, a 200 keeps the new ETag and body. Any other call goes to run untouched.
//
// Entries are kept for the developer's default identity; WrapAs is for another.
//
// shortcut: a paginated read is kept only when it fits one page, and a 304 of its first page
// stands for it; a list that grows past one page is not cached again.
func (c *Cache) Wrap(run Runner) Runner { return c.WrapAs("", run) }

// WrapAs is Wrap for a run whose login is another than the default one: identity tells it apart, as by its
// gh configuration directory. What was read as one identity is never served to another, which may not see it.
func (c *Cache) WrapAs(identity string, run Runner) Runner {
	if c == nil {
		return run
	}
	return func(ctx context.Context, args ...string) ([]byte, error) {
		endpoint, paginate, ok := cacheable(args)
		if !ok {
			return run(ctx, args...)
		}
		key := endpoint
		if paginate {
			key = "--paginate " + endpoint
		}
		if identity != "" {
			key = "as " + identity + " " + key
		}
		kept, have := c.lookup(key)
		conditional := []string{"api", "-i"}
		if paginate {
			conditional = append(conditional, "--paginate")
		}
		if have {
			conditional = append(conditional, "-H", "If-None-Match: "+kept.ETag)
		}
		out, err := run(ctx, append(conditional, endpoint)...)
		if err != nil {
			if have && notModified(err) {
				c.touch(key)
				return []byte(kept.Body), nil
			}
			return nil, err
		}
		body, etag, single, ok := parse(out)
		if !ok {
			return run(ctx, args...) // not the shape -i gives: ask again, plainly
		}
		if etag != "" && single {
			c.store(key, entry{ETag: etag, Body: string(body)})
		} else {
			c.drop(key)
		}
		return body, nil
	}
}

// cacheable reports whether args are `api [--paginate] <endpoint>`.
func cacheable(args []string) (endpoint string, paginate, ok bool) {
	if len(args) < 2 || args[0] != "api" {
		return "", false, false
	}
	rest := args[1:]
	if rest[0] == "--paginate" {
		paginate, rest = true, rest[1:]
	}
	if len(rest) != 1 || rest[0] == "" || strings.HasPrefix(rest[0], "-") || rest[0] == "graphql" {
		return "", false, false
	}
	return rest[0], paginate, true
}

// notModified reports whether err is gh's answer to a 304, which it treats as a failure.
func notModified(err error) bool { return strings.Contains(err.Error(), "HTTP 304") }

// parse reads what `gh api -i` printed: one block per page, each the status line, the headers, a
// blank line and a JSON body. It returns the bodies joined by newlines, the first page's ETag,
// and whether there was one page only (no `rel="next"` link).
func parse(out []byte) (body []byte, etag string, single, ok bool) {
	single = true
	var bodies [][]byte
	rest := out // the status line of a block is not a MIME header: read it by hand
	for first := true; len(bytes.TrimSpace(rest)) > 0; first = false {
		r := bufio.NewReader(bytes.NewReader(rest))
		status, err := r.ReadString('\n')
		if err != nil || !strings.HasPrefix(status, "HTTP/") {
			return nil, "", false, false
		}
		hdr, err := textproto.NewReader(r).ReadMIMEHeader()
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, "", false, false
		}
		if first {
			etag = hdr.Get("Etag")
		}
		if strings.Contains(hdr.Get("Link"), `rel="next"`) {
			single = false
		}
		tail, err := io.ReadAll(r)
		if err != nil {
			return nil, "", false, false
		}
		dec := json.NewDecoder(bytes.NewReader(tail))
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, "", false, false
		}
		bodies = append(bodies, raw)
		rest = bytes.TrimLeft(tail[dec.InputOffset():], " \r\n\t")
	}
	if len(bodies) == 0 {
		return nil, "", false, false
	}
	return slices.Concat(bytes.Join(bodies, []byte("\n")), []byte("\n")), etag, single, true
}

func (c *Cache) lookup(key string) (entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if ok && c.expired(e) {
		delete(c.entries, key)
		return entry{}, false
	}
	return e, ok
}

// touch marks key as served now, in memory: a hot entry is not rewritten to disk on each read.
func (c *Cache) touch(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[key]; ok {
		e.At = c.now()
		c.entries[key] = e
	}
}

func (c *Cache) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[key]; ok {
		delete(c.entries, key)
		c.save()
	}
}

func (c *Cache) store(key string, e entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e.At = c.now()
	c.entries[key] = e
	for k, old := range c.entries {
		if c.expired(old) {
			delete(c.entries, k)
		}
	}
	c.save()
}

// save writes the entries to the file through a rename. It is best effort: a write that fails
// costs a later read its 304, nothing else. The caller holds c.mu.
func (c *Cache) save() {
	if c.path == "" {
		return
	}
	data, err := json.Marshal(c.entries)
	if err != nil || os.MkdirAll(filepath.Dir(c.path), 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.path), File+".*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr != nil || cerr != nil || os.Rename(tmp.Name(), c.path) != nil {
		_ = os.Remove(tmp.Name())
	}
}
