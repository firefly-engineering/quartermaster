// Package backoff is how bosun re-checks what it watches less often while it stays unchanged
// (docs/bosun.md, "Backoff"): per watched ref, in backoff.json of bosun's state directory, the
// time of its next check and the interval that follows it. An unchanged watched PR or stack is
// re-checked at doubling intervals up to a cap; any change resets it to the base, which is the
// tick interval. A triage whose agent failed to start, and a failed implement pick, wait the same way.
//
// The package reads neither the environment nor the cwd: the caller passes the file's path.
package backoff

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// File is the name of the state file in bosun's state directory.
const File = "backoff.json"

// Defaults are the timing defaults: the base is the interval of the timer that runs `bosun
// tick` (the module's `interval`, which bosun cannot see), the cap what the ticket chose.
const (
	DefaultBase = vocab.DefaultRetryBase
	DefaultMax  = vocab.DefaultRetryMax
)

type entry struct {
	Fingerprint string        `json:"fingerprint"`
	Interval    time.Duration `json:"interval"` // nanoseconds
	Next        time.Time     `json:"next"`
	Error       string        `json:"error,omitempty"`
	Failures    int           `json:"failures,omitempty"`
}

type file struct {
	Entries map[string]entry `json:"entries"`
}

// Store is the backoff state. A nil *Store never backs off: every ref is due and nothing is kept.
// It is not safe for concurrent use; the passes run one after the other.
type Store struct {
	path      string
	base, max time.Duration
	// Now is the clock, replaced by tests.
	Now func() time.Time
	// Active makes every ref due, and leaves the schedule of an unchanged one as it was, so it
	// resumes when Active is off again (docs/bosun.md, "Pace").
	Active  bool
	changed bool
	entries map[string]entry
}

// Open reads the state at path. A missing or unreadable-as-JSON file is an empty state: it is
// only a cache of what to skip, and an empty one costs a read of everything. Any other read
// error is returned.
func Open(path string, base, max time.Duration) (*Store, error) {
	s := &Store{path: path, base: base, max: max, Now: time.Now, entries: map[string]entry{}}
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

// slack is how early a check may run and still count as due: a timer's ticks do not land to the
// second, and a tick a few seconds short of its ref's time must not wait a whole interval more.
func (s *Store) slack() time.Duration { return s.base / 2 }

// Due reports whether key is to be checked now: it has no state, or its time has come.
func (s *Store) Due(key string) bool {
	if s == nil || s.Active {
		return true
	}
	e, ok := s.entries[key]
	return !ok || !s.Now().Add(s.slack()).Before(e.Next)
}

// Observe records a check of key that read fingerprint, and schedules the next one: after the
// base when the ref is new or fingerprint changed, else after twice the last interval, up to
// the cap.
func (s *Store) Observe(key, fingerprint string) {
	if s == nil {
		return
	}
	iv := s.base
	if e, ok := s.entries[key]; ok {
		switch {
		case e.Fingerprint != fingerprint:
			s.changed = true
		case s.Active:
			return
		default:
			iv = min(e.Interval*2, s.max)
		}
	}
	s.entries[key] = entry{Fingerprint: fingerprint, Interval: iv, Next: s.Now().Add(iv)}
}

// FailWith records that a try of key failed with reason: it waits twice base, then twice as long
// after each failure that follows, up to the cap, until Forget or Prune. Twice base is so that
// the next tick does not try it again when the cap exceeds base. Active does not shorten the wait,
// and a failure is no change.
func (s *Store) FailWith(key, reason string) {
	if s == nil {
		return
	}
	iv := 2 * s.base
	failures := 1
	if e, ok := s.entries[key]; ok {
		iv = e.Interval * 2
		if iv <= 0 {
			iv = 2 * s.base
		}
		failures = max(e.Failures, 1) + 1
	}
	iv = min(iv, s.max)
	s.entries[key] = entry{Interval: iv, Next: s.Now().Add(iv), Error: reason, Failures: failures}
}

// Fail is [Store.FailWith] with no recorded error.
func (s *Store) Fail(key string) { s.FailWith(key, "") }

// FailDistinct records a failure of subject under key, entering backoff once two distinct subjects
// have failed in a row without Forget. Once in backoff, any further failure (a failed probe)
// doubles the wait up to the cap, regardless of subject. Active does not shorten the wait.
func (s *Store) FailDistinct(key, subject, reason string) {
	if s == nil {
		return
	}
	e, ok := s.entries[key]
	switch {
	case !ok:
		s.entries[key] = entry{Fingerprint: subject, Error: reason, Failures: 1}
	case e.Next.IsZero():
		if e.Fingerprint == subject {
			e.Error = reason
			s.entries[key] = e
			return
		}
		iv := min(2*s.base, s.max)
		s.entries[key] = entry{Fingerprint: subject, Interval: iv, Next: s.Now().Add(iv), Error: reason, Failures: 2}
	default:
		iv := e.Interval * 2
		if iv <= 0 {
			iv = 2 * s.base
		}
		iv = min(iv, s.max)
		s.entries[key] = entry{Fingerprint: subject, Interval: iv, Next: s.Now().Add(iv), Error: reason, Failures: max(e.Failures, 2) + 1}
	}
}

// WaitUntil reports whether key, which failed, is still to be left alone, Active or not, and when
// it is next due.
func (s *Store) WaitUntil(key string) (time.Time, bool) {
	if s == nil {
		return time.Time{}, false
	}
	e, ok := s.entries[key]
	if !ok || e.Next.IsZero() || !s.Now().Add(s.slack()).Before(e.Next) {
		return time.Time{}, false
	}
	return e.Next, true
}

// Waiting reports whether key, which failed, is still to be left alone, Active or not.
func (s *Store) Waiting(key string) bool {
	_, ok := s.WaitUntil(key)
	return ok
}

// Has reports whether key has an entry in the store (waiting or due).
func (s *Store) Has(key string) bool {
	if s == nil {
		return false
	}
	_, ok := s.entries[key]
	return ok
}

// Failures reports how many consecutive failures key has recorded, 0 when it has none.
func (s *Store) Failures(key string) int {
	if s == nil {
		return 0
	}
	e, ok := s.entries[key]
	if !ok {
		return 0
	}
	if e.Failures > 0 {
		return e.Failures
	}
	if e.Fingerprint == "" {
		return 1 // failure entry saved before Failures was recorded
	}
	return 0
}

// Failure reports whether any unresolved entry starting with prefix is kept (waiting or due),
// returning the recorded error of the first matching key in sorted order that carries one, or ""
// when none does.
func (s *Store) Failure(prefix string) (string, bool) {
	if s == nil {
		return "", false
	}
	var keys []string
	for k := range s.entries {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return "", false
	}
	slices.Sort(keys)
	for _, k := range keys {
		if msg := s.entries[k].Error; msg != "" {
			return msg, true
		}
	}
	return "", true
}

// Changed reports whether an Observe of this Store found a known ref different from its last
// check.
func (s *Store) Changed() bool { return s != nil && s.changed }

// Forget drops key: its next check is due at once.
func (s *Store) Forget(key string) {
	if s != nil {
		delete(s.entries, key)
	}
}

// Prune drops every key for which keep is false: a ref no longer watched.
func (s *Store) Prune(keep func(key string) bool) {
	if s == nil {
		return
	}
	for k := range s.entries {
		if !keep(k) {
			delete(s.entries, k)
		}
	}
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
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), File+".*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(append(b, '\n'))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("backoff: %w", err)
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("backoff: %w", err)
	}
	return nil
}

// Fingerprint is one string for what a check read: equal parts, in order, give equal strings.
func Fingerprint(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_ = binary.Write(h, binary.BigEndian, uint64(len(p)))
		_, _ = h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))
}
