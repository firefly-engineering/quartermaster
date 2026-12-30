package record

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Dir is the vault directory holding the records, `items/`.
const Dir = "items"

// The errors the store returns.
var (
	ErrNotFound  = errors.New("no such record")
	ErrExists    = errors.New("the record exists already")
	ErrNoKind    = errors.New("a record without a ref needs a kind")
	ErrCollision = errors.New("the record's id is taken by another ref")
)

// Store reads and writes the records of one vault. Reads are direct: a record is renamed into
// place whole, so a read sees a record as it was or is, never half. Every write is one
// engine mutation under the vault-wide lock.
type Store struct {
	Engine *engine.Engine
	// Now is the clock `waiting_since` is stamped from; nil is time.Now.
	Now func() time.Time
}

// Filter picks records; nil picks all.
type Filter func(*Record) bool

// InState picks the records in any of states.
func InState(states ...note.State) Filter {
	return func(r *Record) bool {
		for _, s := range states {
			if r.State == s {
				return true
			}
		}
		return false
	}
}

// OpenOnly picks the records that are not `DONE` or `DROPPED`.
func OpenOnly() Filter { return func(r *Record) bool { return r.Open() } }

// ForRepo picks the records of the project owner/repo.
func ForRepo(repo string) Filter {
	return func(r *Record) bool { return strings.EqualFold(r.Repo, repo) }
}

// And picks the records every filter picks.
func And(fs ...Filter) Filter {
	return func(r *Record) bool {
		for _, f := range fs {
			if f != nil && !f(r) {
				return false
			}
		}
		return true
	}
}

func (s *Store) dir() string { return filepath.Join(s.Engine.Repo, s.Engine.Dir, Dir) }

// Path is the absolute path of the record id's file.
func (s *Store) Path(id string) string { return filepath.Join(s.dir(), id+".md") }

// Get reads the record id; ErrNotFound when there is none.
func (s *Store) Get(id string) (*Record, error) {
	if err := CheckID(id); err != nil {
		return nil, err
	}
	src, err := os.ReadFile(s.Path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s: %w", id, ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	return Parse(id, src)
}

// ByRef reads the record of ref: the file vocab.RecordID(ref) when its ref is ref, else
// vocab.QualifiedRecordID(ref) likewise; ErrNotFound when neither is. It reads at most two files, whatever the vault holds,
// so it finds a record by its derived name: one the developer renamed is not found.
func (s *Store) ByRef(ref tracker.Ref) (*Record, error) {
	ids, err := idsOf(ref)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		r, err := s.Get(id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if sameRef(r.Ref, ref) {
			return r, nil
		}
	}
	return nil, fmt.Errorf("%s: %w", ref, ErrNotFound)
}

// ReadError is a record's file that List could not read or parse. It says what Err does.
type ReadError struct {
	ID  string
	Err error
}

func (e *ReadError) Error() string { return e.Err.Error() }
func (e *ReadError) Unwrap() error { return e.Err }

// List reads every record that filter picks, by id. A file that is not a record, or does not
// parse, is skipped and joined into the error as a *ReadError, so one bad file hides no other: the
// records returned are valid whatever the error.
func (s *Store) List(filter Filter) ([]*Record, error) {
	ents, err := os.ReadDir(s.dir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Record
	var errs []error
	for _, ent := range ents {
		id, ok := strings.CutSuffix(ent.Name(), ".md")
		if !ok || ent.IsDir() {
			continue
		}
		r, err := s.Get(id)
		if err != nil {
			errs = append(errs, &ReadError{ID: id, Err: err})
			continue
		}
		if filter == nil || filter(r) {
			out = append(out, r)
		}
	}
	return out, errors.Join(errs...)
}

// Tx is a mutation in progress: reads see the vault as the mutation started plus the tx's own
// writes. It is handed to the func of Mutate, and valid only there.
type Tx struct {
	r       engine.Reader
	now     func() time.Time
	date    string
	pending map[string][]byte // rel -> source queued
	order   []engine.Write
}

// Mutate runs fn as one engine mutation of the vault (spec §7): fn reads and queues writes of
// records and of the day's journal on tx, and returns the commit's one-line headline. Every
// queued file is written under the one lock, with a hash check per file and a rename per file,
// and committed once; if the commit fails every file is restored. fn may run more than once,
// when a file it read changed meanwhile, so it must act only through tx. date is the journal's
// date, `YYYY-MM-DD`; the commit message is `worklog(<date>): <tool>: <headline>`.
func (s *Store) Mutate(ctx context.Context, date, tool string, fn func(tx *Tx) (headline string, err error)) (engine.FilesResult, error) {
	return s.Engine.MutateFiles(ctx, date, tool, func(r engine.Reader) (engine.Plan, error) {
		tx := &Tx{r: r, now: s.Now, date: date, pending: map[string][]byte{}}
		headline, err := fn(tx)
		if err != nil {
			return engine.Plan{}, err
		}
		return engine.Plan{Headline: headline, Writes: tx.order}, nil
	})
}

// Create writes the new record r in one mutation, `create <id>`: r.ID is derived from r.Ref by
// the store (vocab.RecordID, then vocab.QualifiedRecordID); a record with no ref names its own id, a
// valid slug. A zero State is `TODO`. It returns the record as written, with its ID set.
func (s *Store) Create(ctx context.Context, date, tool string, r *Record) (*Record, error) {
	var out *Record
	_, err := s.Mutate(ctx, date, tool, func(tx *Tx) (string, error) {
		c := r.Clone()
		if err := tx.Create(c); err != nil {
			return "", err
		}
		out = c
		return "create " + c.ID, nil
	})
	return out, err
}

// Update reads the record id, runs fn on it and writes it back in one mutation,
// `update <id>`; fn may change any field and the body. When fn leaves it as it was, nothing is
// written. It returns the record as it now is. fn may run more than once.
func (s *Store) Update(ctx context.Context, date, tool, id string, fn func(*Record) error) (*Record, error) {
	var out *Record
	_, err := s.Mutate(ctx, date, tool, func(tx *Tx) (string, error) {
		r, err := tx.Get(id)
		if err != nil {
			return "", err
		}
		if err := fn(r); err != nil {
			return "", err
		}
		if err := tx.Update(r); err != nil {
			return "", err
		}
		out = r
		return "update " + id, nil
	})
	return out, err
}

func rel(id string) string { return path.Join(Dir, id+".md") }

// read reads rel through the tx's reader, the tx's own queued write first.
func (tx *Tx) read(rel string) ([]byte, bool, error) {
	raw, existed, err := tx.r.Read(rel) // always read, so the file is watched
	if err != nil {
		return nil, false, err
	}
	if src, ok := tx.pending[rel]; ok {
		return src, true, nil
	}
	return raw, existed, nil
}

// Get reads the record id; ErrNotFound when there is none.
func (tx *Tx) Get(id string) (*Record, error) {
	if err := CheckID(id); err != nil {
		return nil, err
	}
	src, existed, err := tx.read(rel(id))
	if err != nil {
		return nil, err
	}
	if !existed {
		return nil, fmt.Errorf("%s: %w", id, ErrNotFound)
	}
	return Parse(id, src)
}

// ByRef reads the record of ref, as Store.ByRef.
func (tx *Tx) ByRef(ref tracker.Ref) (*Record, error) {
	ids, err := idsOf(ref)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		r, err := tx.Get(id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if sameRef(r.Ref, ref) {
			return r, nil
		}
	}
	return nil, fmt.Errorf("%s: %w", ref, ErrNotFound)
}

// List reads every record filter picks, as Store.List. Every record it lists is watched, so a
// change to one restarts the mutation.
func (tx *Tx) List(filter Filter) ([]*Record, error) {
	names, err := tx.r.ReadDir(Dir)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, n := range names {
		seen[n] = true
	}
	for p := range tx.pending { // records the tx created
		if d, n := path.Split(p); d == Dir+"/" {
			seen[n] = true
		}
	}
	var out []*Record
	var errs []error
	for _, n := range sortedKeys(seen) {
		id := strings.TrimSuffix(n, ".md")
		r, err := tx.Get(id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if filter == nil || filter(r) {
			out = append(out, r)
		}
	}
	return out, errors.Join(errs...)
}

// Create queues the new record r. Its id is derived as Store.Create says: the first of
// vocab.RecordID(ref) and vocab.QualifiedRecordID(ref) that is free; a record of the same ref is
// ErrExists, and both ids taken by other refs is ErrCollision. A zero State is `TODO`. r.ID is set.
func (tx *Tx) Create(r *Record) error {
	if r.State == 0 {
		r.State = note.Todo
	}
	var ids []string
	if r.Kind == "" && r.Ref != (tracker.Ref{}) {
		r.Kind = KindIssue
	}
	if r.Kind == "" {
		return fmt.Errorf("%s: %w", r.ID, ErrNoKind)
	}
	if !r.Kind.Valid() {
		return fmt.Errorf("%s: kind %q, want one of %v", r.ID, r.Kind, vocab.Kinds())
	}
	if r.Ref != (tracker.Ref{}) {
		var err error
		if ids, err = idsOf(r.Ref); err != nil {
			return err
		}
		if r.ID != "" && !contains(ids, r.ID) {
			return fmt.Errorf("record id %q is not derived from ref %s, want %s", r.ID, r.Ref, strings.Join(ids, " or "))
		}
	} else {
		if _, err := SlugID(r.ID); err != nil {
			return err
		}
		ids = []string{r.ID}
	}
	for _, id := range ids {
		src, existed, err := tx.read(rel(id))
		if err != nil {
			return err
		}
		if !existed {
			r.ID = id
			return tx.put(r)
		}
		if r.Ref == (tracker.Ref{}) {
			return fmt.Errorf("%s: %w", id, ErrExists)
		}
		other, err := Parse(id, src)
		if err != nil {
			return err
		}
		if sameRef(other.Ref, r.Ref) {
			return fmt.Errorf("%s: %w", id, ErrExists)
		}
	}
	return fmt.Errorf("%s: %w: %s", r.Ref, ErrCollision, strings.Join(ids, ", "))
}

// Update queues r, a record read from the vault and edited, for writing. A record as it was
// read writes nothing.
func (tx *Tx) Update(r *Record) error {
	if _, existed, err := tx.read(rel(r.ID)); err != nil {
		return err
	} else if !existed {
		return fmt.Errorf("%s: %w", r.ID, ErrNotFound)
	}
	return tx.put(r)
}

// put queues r, with `changed` stamped when the write moves it (stamp).
func (tx *Tx) put(r *Record) error {
	if err := tx.putUnstamped(r); err != nil {
		return err
	}
	src := tx.pending[rel(r.ID)]
	disk, existed, err := tx.r.Read(rel(r.ID))
	if err != nil {
		return err
	}
	if tx.stamp(r, existed, !bytes.Equal(disk, src) && !housekeepingOnly(r, disk, src)) {
		return tx.putUnstamped(r)
	}
	return nil
}

// putUnstamped is put for a write that is no day's change of r.
func (tx *Tx) putUnstamped(r *Record) error {
	if err := CheckID(r.ID); err != nil {
		return err
	}
	r.settle(tx.now)
	src, err := r.Bytes()
	if err != nil {
		return err
	}
	tx.queue(engine.Write{Rel: rel(r.ID), Src: src})
	return nil
}

// housekeepingOnly reports whether src, r as it is to be written, differs from disk only in the
// keys that say nothing about the work on it: `next`, as ranking one record shifts the others,
// and those refresh tidies on its own, `run`, `old_panes`, `ticket_point` and `spare_ws`, with
// its `spare_environment`.
func housekeepingOnly(r *Record, disk, src []byte) bool {
	old, err := Parse(r.ID, disk)
	if err != nil {
		return false
	}
	if old.State == note.Waiting {
		old.waits(old.Summary) // as settle has r's: a phase stored at last is no change of the work
	}
	old.Next, old.Run, old.OldPanes, old.SpareWS, old.TicketPoint = r.Next, r.Run, r.OldPanes, r.SpareWS, r.TicketPoint
	old.settlePlaces()
	b, err := old.Bytes()
	return err == nil && bytes.Equal(b, src)
}

// stamp sets `changed` to the mutation's date when it changes r, an open record, beyond
// housekeeping (housekeepingOnly), and reports whether it did. A record created TODO has not
// moved yet: only its creation is the day's. The date never goes back, for a write that names an
// earlier day.
func (tx *Tx) stamp(r *Record, existed, differs bool) bool {
	moved := differs && (existed || r.State != note.Todo)
	if !moved || !r.Open() || r.Changed >= tx.date {
		return false
	}
	r.Changed = tx.date
	return true
}

// Journal queues an edit of the day's journal, the note of the mutation's date, in the same
// mutation. edit gets the parsed note and its source, both nil when the journal is missing or
// empty, and returns the new source, spliced from src (ADR 0002). The result is settled as any
// note write is, and must parse. A second Journal edits the first's result.
func (tx *Tx) Journal(edit func(n *note.Note, src []byte) ([]byte, error)) error {
	rel := tx.date + ".md"
	src, _, err := tx.read(rel)
	if err != nil {
		return err
	}
	var n *note.Note
	if note.Empty(src) {
		src = nil
	} else if n, err = note.Parse(src); err != nil {
		return fmt.Errorf("%s: %w: %w", rel, engine.ErrUnparseable, err)
	}
	out, err := edit(n, src)
	if err != nil {
		return err
	}
	tx.queue(engine.Write{Rel: rel, Src: out, Journal: true})
	return nil
}

func (tx *Tx) queue(w engine.Write) {
	tx.pending[w.Rel] = w.Src
	for i := range tx.order {
		if tx.order[i].Rel == w.Rel {
			tx.order[i] = w
			return
		}
	}
	tx.order = append(tx.order, w)
}

// idsOf is the ids a ref's record may have, in the order the store tries them.
func idsOf(ref tracker.Ref) ([]string, error) {
	if !ref.Valid() {
		return nil, fmt.Errorf("ref %+v is not valid", ref)
	}
	ids := []string{vocab.RecordID(ref)}
	if q := vocab.QualifiedRecordID(ref); q != ids[0] {
		ids = append(ids, q)
	}
	return ids, nil
}

// sameRef compares refs as GitHub, Linear and Jira do, in any case.
func sameRef(a, b tracker.Ref) bool {
	return a != (tracker.Ref{}) && strings.EqualFold(a.String(), b.String())
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
