// Package engine is the only writer of a worklog note or record (ADR 0006, ADR 0021), and of one
// JSON file, the dashboard's manifest. Every mutation runs the sequence of spec §7 under one
// vault lock: lock, read and hash, splice, write a temp file, re-hash, rename, and jj commit of
// one or many files ([Engine.MutateFiles]; [Engine.Mutate] is its one-note form).
package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/signing"
)

// DefaultLockTimeout is how long Mutate waits for the note's lock when Engine.LockTimeout is 0.
const DefaultLockTimeout = 10 * time.Second

// maxRetries is how many times a mutation starts over when the note changed under it.
const maxRetries = 3

// ignoreEntry is the .gitignore line that keeps the lock directory out of jj (spec §7). It
// ignores the suite's whole vault directory, so every quartermaster tool's locks are covered.
const ignoreEntry = ".quartermaster/"

// lockDir is where the worklog keeps its locks, relative to the vault (ADR 0009).
var lockDir = filepath.Join(".quartermaster", "worklog", "locks")

// Engine writes the notes of one vault. The caller resolves every field: nothing here reads the
// environment or the cwd.
type Engine struct {
	Repo        string          // the repo holding the vault (vault.repo), absolute
	Dir         string          // the Obsidian vault, relative to Repo (vault.dir)
	Host        hosttools.Tools // jj, which is needed only when Repo is a jj repo
	LockTimeout time.Duration   // 0 is DefaultLockTimeout

	// Wrote, when set, is told of each file a mutation changed, by its path in the vault, once
	// the change stands.
	Wrote func(rel string)

	// beforeCheck, when set, runs after the temp file is written and before the note is
	// re-hashed, with the 0-based attempt: the tests' stand-in for Obsidian writing.
	beforeCheck func(attempt int)

	// onLockWait, when set, runs once when MutateFiles finds the vault lock held: lets
	// tests synchronise on lock contention without sleeping.
	onLockWait func()
}

// Edit changes a note. n is the parsed note and src its source, both nil when the note does
// not exist yet or holds only whitespace. It returns the note's new source, spliced from src (ADR 0002),
// and a one-line headline for the commit message. Mutate may run it more than once, on a
// fresh read each time, so it must not act outside the note.
type Edit func(n *note.Note, src []byte) (out []byte, headline string, err error)

// Result is a mutation's outcome.
type Result struct {
	Path      string     // the note's path
	Note      *note.Note // the note as it now is
	Src       []byte     // Note's source
	Changed   bool       // false when the edit left the note as it was, and nothing was written
	Committed bool       // the note was committed as one jj change
	Skipped   string     // why the note was not committed, when it changed but was not
}

// The errors Mutate and MutateFiles wrap.
var (
	ErrLockTimeout    = errors.New("timed out waiting for the vault's lock")
	ErrConcurrentEdit = errors.New("a file kept changing under the mutation")
	ErrUnparseable    = errors.New("the note does not parse")
	ErrUntick         = errors.New("a write may not untick a checkbox")
	ErrBadPath        = errors.New("not a vault file path")
)

// lockFile is the vault-wide lock, in lockDir: one mutation of any file at a time (ADR 0021).
const lockFile = "vault.lock"

// Mutate writes the day's note alone. It is MutateFiles with one journal write: under the
// vault's lock it reads the note of date, runs edit on it, settles the result (reconciled
// *Next* pairs, derived icons, no box unticked), and renames it over the note unless the note
// changed meanwhile, in which case it starts over, at most maxRetries times. In a jj repo it
// then commits the note alone as `worklog(<date>): <tool>: <headline>`; if that commit fails,
// the note is put back to what it was and the commit's error is returned (joined with the
// restore's, if that failed too). A note that does not parse is never written.
func (e *Engine) Mutate(ctx context.Context, date, tool string, edit Edit) (Result, error) {
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return Result{}, fmt.Errorf("not a date: %q", date)
	}
	rel := date + ".md"
	res, err := e.MutateFiles(ctx, date, tool, func(r Reader) (Plan, error) {
		raw, _, err := r.Read(rel)
		if err != nil {
			return Plan{}, err
		}
		var was *note.Note
		src := raw
		if !note.Empty(raw) {
			if was, err = parse(src, filepath.Join(e.Repo, e.Dir, rel)); err != nil {
				return Plan{}, err
			}
		} else {
			src = nil // empty or whitespace only: nothing to splice, as a missing note
		}
		out, headline, err := edit(was, src)
		if err != nil {
			return Plan{}, err
		}
		return Plan{Headline: headline, Writes: []Write{{Rel: rel, Src: out, Journal: true}}}, nil
	})
	out := Result{Path: filepath.Join(e.Repo, e.Dir, rel), Changed: res.Changed, Committed: res.Committed, Skipped: res.Skipped}
	if len(res.Files) == 1 {
		out.Note, out.Src = res.Files[0].Note, res.Files[0].Src
	}
	return out, err
}

// Reader reads the vault's files for a Tx. Paths are vault-relative, slash-separated and end in
// `.md` (or `.base`). Every file read is hashed, and the mutation starts over if any of them changed before
// it was renamed in; a file that did not exist and appears counts as a change.
type Reader interface {
	// Read returns the file's bytes, and whether it exists.
	Read(rel string) (src []byte, existed bool, err error)
	// ReadDir lists the names of the `.md` files directly in the vault directory rel, sorted;
	// none when the directory is missing. The listing is not watched: read a file to watch it.
	ReadDir(rel string) ([]string, error)
}

// A Tx plans one mutation: it reads what it needs through r and returns what to write. The
// engine may run it more than once, on fresh reads, so it must not act outside r.
type Tx func(r Reader) (Plan, error)

// Plan is what a Tx decided: the files to write and the commit's one-line headline.
type Plan struct {
	Writes   []Write
	Headline string
}

// Write is a file's new content. The Tx must have read Rel first (a file to create is read as
// missing), so the hash check has a base. Src equal to what was read writes nothing.
type Write struct {
	Rel     string // vault-relative, slash-separated, ending in `.md`, `.base` or `.css`
	Src     []byte
	Journal bool // Rel is a day's note: its source must parse, and is settled as Mutate settles it
}

// FileResult is one file of a mutation's outcome.
type FileResult struct {
	Rel     string     // as the Tx named it
	Path    string     // absolute
	Src     []byte     // the file's content as written, or as it stayed when unchanged
	Note    *note.Note // the settled note, for a Journal write
	Changed bool       // false when the write left the file as it was
}

// FilesResult is a multi-file mutation's outcome.
type FilesResult struct {
	Files     []FileResult // one per write, in the plan's order
	Changed   bool         // some file was written
	Committed bool         // the files were committed as one jj change
	Skipped   string       // why they were not committed, when they changed but were not
}

// wrote tells Wrote of the files changed.
func (e *Engine) wrote(changed []fileState) {
	if e.Wrote == nil {
		return
	}
	for _, st := range changed {
		e.Wrote(filepath.ToSlash(st.rel))
	}
}

// MutateFiles is the one write path (ADR 0006, ADR 0021). Under the vault-wide lock it runs tx,
// settles each journal write, writes a temp file beside each changed file, re-hashes every
// file the Tx read and renames each temp file over its file, or starts over when one changed
// meanwhile, at most maxRetries times. In a jj repo it then commits every changed file in one
// change, `worklog(<date>): <tool>: <headline>`; if that commit fails, every file is put back
// to what it was (removed when it did not exist) and the commit's error is returned, joined
// with the restores' if any failed. A journal that does not parse is never written.
func (e *Engine) MutateFiles(ctx context.Context, date, tool string, tx Tx) (FilesResult, error) {
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return FilesResult{}, fmt.Errorf("not a date: %q", date)
	}
	if !oneLine(tool) || strings.ContainsAny(tool, " \t") {
		return FilesResult{}, fmt.Errorf("not a tool name: %q", tool)
	}
	vault, isJJ, timeout, err := e.prep()
	if err != nil {
		return FilesResult{}, err
	}

	// The lock directory must be ignored before it exists, or a jj snapshot would track it.
	added, err := e.ensureIgnored(ctx, timeout)
	if err != nil {
		return FilesResult{}, err
	}
	unlock, err := lockWithWait(ctx, filepath.Join(vault, lockDir, lockFile), timeout, e.onLockWait)
	if err != nil {
		return FilesResult{}, err
	}
	defer unlock()
	// A jj commit snapshots the whole working copy, so it runs under the vault lock: another
	// mutation's temp file must not vanish mid-snapshot.
	if added && isJJ {
		if err := e.commit(ctx, timeout, "chore(vault): ignore "+ignoreEntry, ".gitignore"); err != nil {
			return FilesResult{}, err
		}
	}

	var headline string
	var res FilesResult
	var changed []fileState // the files written, as they were
	for attempt := 0; ; attempt++ {
		r := &reader{vault: vault, seen: map[string]fileState{}}
		plan, err := tx(r)
		if err != nil {
			return FilesResult{}, err
		}
		headline = plan.Headline
		if strings.TrimSpace(headline) == "" || !oneLine(headline) {
			return FilesResult{}, fmt.Errorf("not a one-line headline: %q", headline)
		}
		res = FilesResult{}
		changed = changed[:0]
		var temps []string
		cleanup := func() {
			for _, t := range temps {
				_ = os.Remove(t)
			}
		}
		done := map[string]bool{}
		type pending struct {
			st  fileState
			out []byte
		}
		var todo []pending
		for _, w := range plan.Writes {
			if err := checkRel(w.Rel); err != nil {
				return FilesResult{}, err
			}
			if done[w.Rel] {
				return FilesResult{}, fmt.Errorf("%s: written twice in one mutation", w.Rel)
			}
			done[w.Rel] = true
			st, ok := r.seen[w.Rel]
			if !ok {
				return FilesResult{}, fmt.Errorf("%s: written without being read first", w.Rel)
			}
			out := w.Src
			fr := FileResult{Rel: w.Rel, Path: st.path}
			if w.Journal {
				var was *note.Note
				if !note.Empty(st.raw) {
					if was, err = parse(st.raw, st.path); err != nil {
						return FilesResult{}, err
					}
				}
				if out, fr.Note, err = settle(was, out); err != nil {
					return FilesResult{}, fmt.Errorf("%s: %w", st.path, err)
				}
			}
			fr.Src = out
			if st.existed && bytes.Equal(out, st.raw) {
				res.Files = append(res.Files, fr)
				continue
			}
			fr.Changed = true
			res.Files = append(res.Files, fr)
			todo = append(todo, pending{st, out})
		}
		if len(todo) == 0 {
			return res, nil
		}
		for _, p := range todo {
			if err := os.MkdirAll(filepath.Dir(p.st.path), 0o755); err != nil {
				cleanup()
				return FilesResult{}, err
			}
			tmp, err := writeTemp(filepath.Dir(p.st.path), filepath.Base(p.st.path), p.out)
			if err != nil {
				cleanup()
				return FilesResult{}, err
			}
			temps = append(temps, tmp)
		}
		if e.beforeCheck != nil {
			e.beforeCheck(attempt)
		}
		if stale, err := r.stale(); err != nil {
			cleanup()
			return FilesResult{}, err
		} else if stale != "" {
			cleanup()
			if attempt == maxRetries {
				return FilesResult{}, fmt.Errorf("%s: %w", stale, ErrConcurrentEdit)
			}
			continue
		}
		for i, p := range todo {
			if err := os.Rename(temps[i], p.st.path); err != nil {
				cleanup()
				var done []fileState
				for _, q := range todo[:i] {
					done = append(done, q.st)
				}
				return FilesResult{}, errors.Join(err, restoreAll(done))
			}
		}
		for _, p := range todo {
			changed = append(changed, p.st)
		}
		res.Changed = true
		break
	}
	if err := syncDirs(changed); err != nil {
		return res, err
	}

	if !isJJ {
		e.wrote(changed)
		res.Skipped = e.Repo + " is not a jj repo"
		return res, nil
	}
	rels := make([]string, 0, len(changed))
	for _, st := range changed {
		rels = append(rels, filepath.ToSlash(filepath.Join(e.Dir, st.rel)))
	}
	msg := fmt.Sprintf("worklog(%s): %s: %s", date, tool, strings.TrimSpace(headline))
	if err := e.commit(ctx, timeout, msg, rels...); err != nil {
		// Put every file back, so none stays changed with no commit recording it.
		if rerr := restoreAll(changed); rerr != nil {
			return res, errors.Join(err, fmt.Errorf("restoring the files: %w", rerr))
		}
		return FilesResult{Files: unchanged(res.Files)}, err
	}
	e.wrote(changed)
	res.Committed = true
	return res, nil
}

// unchanged is files as a failed, restored mutation leaves them: none changed, no source.
func unchanged(files []FileResult) []FileResult {
	out := make([]FileResult, len(files))
	for i, f := range files {
		out[i] = FileResult{Rel: f.Rel, Path: f.Path}
	}
	return out
}

// fileState is a file as the Tx read it.
type fileState struct {
	rel, path string
	raw       []byte
	existed   bool
}

// reader is the Reader of one attempt: it keeps what it read, to re-check it.
type reader struct {
	vault string
	seen  map[string]fileState
}

func (r *reader) Read(rel string) ([]byte, bool, error) {
	if err := checkRel(rel); err != nil {
		return nil, false, err
	}
	if st, ok := r.seen[rel]; ok {
		return st.raw, st.existed, nil
	}
	p := filepath.Join(r.vault, filepath.FromSlash(rel))
	raw, existed, err := readNote(p)
	if err != nil {
		return nil, false, err
	}
	r.seen[rel] = fileState{rel: filepath.FromSlash(rel), path: p, raw: raw, existed: existed}
	return raw, existed, nil
}

func (r *reader) ReadDir(rel string) ([]string, error) {
	if err := checkDir(rel); err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(filepath.Join(r.vault, filepath.FromSlash(rel)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, ent := range ents {
		if !ent.IsDir() && strings.HasSuffix(ent.Name(), ".md") {
			names = append(names, ent.Name())
		}
	}
	return names, nil
}

// stale returns the path of the first file read that is no longer as it was read, or "".
func (r *reader) stale() (string, error) {
	for _, st := range r.seen {
		now, exists, err := readNote(st.path)
		if err != nil {
			return "", err
		}
		if exists != st.existed || sha256.Sum256(now) != sha256.Sum256(st.raw) {
			return st.path, nil
		}
	}
	return "", nil
}

// writableExts are the extensions of the files the engine reads and writes: notes, the
// Bases files (`Work items.base`) that views of the notes are defined in (ADR 0021), and the
// dashboard's CSS snippet.
var writableExts = []string{".md", ".base", ".css"}

// DashboardManifest is what the dashboard's files were generated as (package dashboard). It is
// the one JSON file the engine writes: the others beside it are Obsidian's.
const DashboardManifest = ".obsidian/quartermaster-dashboard.json"

// checkRel refuses a path that is not a vault-relative, slash-separated `.md`, `.base` or `.css` file
// outside the suite's own directory, nor DashboardManifest.
func checkRel(rel string) error {
	base := path.Base(rel)
	named := rel == DashboardManifest || slices.ContainsFunc(writableExts, func(ext string) bool {
		return strings.HasSuffix(base, ext) && base != ext
	})
	if err := checkDir(path.Dir(rel)); err != nil || !named || path.Clean(rel) != rel || strings.Contains(path.Base(rel), ".tmp.") {
		return fmt.Errorf("%w: %q", ErrBadPath, rel)
	}
	return nil
}

// checkDir refuses a directory path that leaves the vault or enters the suite's own directory.
func checkDir(rel string) error {
	if rel == "." || rel == "" {
		return nil
	}
	if strings.Contains(rel, `\`) || path.Clean(rel) != rel || path.IsAbs(rel) || rel == ".." ||
		strings.HasPrefix(rel, "../") || rel == ".quartermaster" || strings.HasPrefix(rel, ".quartermaster/") {
		return fmt.Errorf("%w: %q", ErrBadPath, rel)
	}
	return nil
}

// restoreAll puts each file back to what it was before the write: raw when it existed, else no
// file. It goes through the same temp file and rename as the write, and tries every file.
func restoreAll(files []fileState) error {
	var errs []error
	for _, st := range files {
		if err := restore(filepath.Dir(st.path), st.path, st.raw, st.existed); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", st.rel, err))
		}
	}
	return errors.Join(errs...)
}

// restore puts one file back to what it was before the write: raw when it existed, else no
// file.
func restore(dir, p string, raw []byte, existed bool) error {
	if !existed {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return syncDir(dir)
	}
	tmp, err := writeTemp(dir, filepath.Base(p), raw)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(dir)
}

func syncDirs(files []fileState) error {
	seen := map[string]bool{}
	for _, st := range files {
		d := filepath.Dir(st.path)
		if seen[d] {
			continue
		}
		seen[d] = true
		if err := syncDir(d); err != nil {
			return err
		}
	}
	return nil
}

// ensureIgnored adds ignoreEntry to the repo's .gitignore when it lacks it, and reports whether
// it did. It holds a flock on .gitignore meanwhile, so the entry is added once. It does not
// commit: the caller does, under the vault lock.
func (e *Engine) ensureIgnored(ctx context.Context, timeout time.Duration) (added bool, err error) {
	gi := filepath.Join(e.Repo, ".gitignore")
	if b, err := os.ReadFile(gi); err == nil && ignores(b, e.Dir) {
		return false, nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	f, err := os.OpenFile(gi, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	if err := flock(ctx, f, timeout, nil); err != nil {
		return false, fmt.Errorf("%s: %w", gi, err)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return false, err
	}
	if ignores(b, e.Dir) { // another process added it while this one waited
		return false, nil
	}
	add := ignoreEntry + "\n"
	if len(b) > 0 && b[len(b)-1] != '\n' {
		add = "\n" + add
	}
	if _, err := f.Write([]byte(add)); err != nil {
		return false, err
	}
	if err := f.Sync(); err != nil {
		return false, err
	}
	return true, nil
}

// ignores reports whether a .gitignore has a line ignoring the vault's .quartermaster: at any
// depth, or anchored at the vault dir.
func ignores(gitignore []byte, dir string) bool {
	anchored := "/" + path.Join(filepath.ToSlash(dir), ignoreEntry)
	for line := range strings.Lines(string(gitignore)) {
		line = strings.TrimSuffix(strings.TrimSpace(line), "/") + "/"
		if line == ignoreEntry || line == "**/"+ignoreEntry || line == anchored+"/" {
			return true
		}
	}
	return false
}

// commit runs `jj commit` on the repo-relative path rel alone, with no shell in between. The
// note locks are per date but jj's working copy is the repo's, so commits take a repo-wide
// lock of their own. Whatever else `@` holds stays in the new `@`; a description `@` had is
// replaced by msg, so the vault repo is expected to keep `@` undescribed. A commit whose
// signature lost the signing agent is tried once more.
func (e *Engine) commit(ctx context.Context, timeout time.Duration, msg string, rels ...string) error {
	unlock, err := lock(ctx, filepath.Join(e.Repo, e.Dir, lockDir, "jj.lock"), timeout)
	if err != nil {
		return err
	}
	defer unlock()
	args := []string{"-R", e.Repo, "commit", "-m", msg}
	for _, rel := range rels {
		args = append(args, fileset(rel))
	}
	return signing.Retry(ctx, func() error {
		if _, err := e.Host.JJ(ctx, "", args...); err != nil {
			return fmt.Errorf("jj commit %s: %w", strings.Join(rels, " "), err)
		}
		return nil
	})
}

// fileset is the jj fileset naming exactly the repo-relative path rel.
func fileset(rel string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `root:"` + r.Replace(path.Clean(rel)) + `"`
}

// readNote reads the note, and whether it exists.
func readNote(p string) ([]byte, bool, error) {
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return b, err == nil, err
}

// writeTemp writes src to a new `<name>.tmp.<random>` in dir, fsynced, and returns its path.
func writeTemp(dir, name string, src []byte) (string, error) {
	f, err := os.CreateTemp(dir, name+".tmp.*")
	if err != nil {
		return "", err
	}
	_, err = f.Write(src)
	if err == nil {
		err = f.Chmod(0o644)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// syncDir fsyncs a directory, so a rename in it is durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func oneLine(s string) bool { return s != "" && !strings.ContainsAny(s, "\r\n") }
