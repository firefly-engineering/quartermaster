package config

import (
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// FileWatch reports when a file's content at path has changed since the last check (following
// symlinks, so a Nix-generated file whose link is swapped counts even with equal size and
// timestamp). It reads neither the environment nor the cwd: main resolves path and passes it in.
type FileWatch struct {
	mu   sync.Mutex
	path string
	last fileDigest
}

type fileDigest struct {
	set     bool
	missing bool
	err     string
	sum     [sha256.Size]byte
}

func digestBytes(b []byte) fileDigest {
	return fileDigest{set: true, sum: sha256.Sum256(b)}
}

// Watch returns a FileWatch for c.File seeded with the digest of the bytes Load read (so a swap
// between reading the file and finishing startup is still noticed on the first check). When c was
// not produced by Load, Watch falls back to snapshotting c.File on disk.
func (c Config) Watch() *FileWatch {
	if c.File == "" {
		return &FileWatch{}
	}
	if c.fileDigest.set {
		return &FileWatch{path: c.File, last: c.fileDigest}
	}
	return NewFileWatch(c.File)
}

// FileLoaded reports whether Load read an existing file at c.File (false when no file path was
// configured or the default file did not exist).
func (c Config) FileLoaded() bool {
	return c.File != "" && c.fileDigest.set && !c.fileDigest.missing && c.fileDigest.err == ""
}

// NewFileWatch snapshots the content at path. An empty path never reports a change.
func NewFileWatch(path string) *FileWatch {
	w := &FileWatch{path: path}
	if path != "" {
		w.last = digestFile(path)
	}
	return w
}

// Sync updates w's baseline to the digest of the bytes Load read for c, so a change that happened
// while loading c is caught on the next check.
func (w *FileWatch) Sync(c Config) {
	if w == nil || w.path == "" || !c.fileDigest.set {
		return
	}
	w.mu.Lock()
	w.last = c.fileDigest
	w.mu.Unlock()
}

// Changed reports whether the file's content at path differs from the last snapshot, updating the
// snapshot when it does. It is safe for concurrent use.
func (w *FileWatch) Changed() bool {
	if w == nil || w.path == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	cur := digestFile(w.path)
	if cur == w.last {
		return false
	}
	w.last = cur
	return true
}

func digestFile(path string) fileDigest {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fileDigest{set: true, missing: true}
		}
		return fileDigest{set: true, err: err.Error()}
	}
	return digestBytes(b)
}

// RestartNotice is the status message shown when a long-lived worklog process's executable path
// now points to a different binary than the one it started from.
const RestartNotice = "restart to run the new version"

// ProgramWatch reports whether the executable at path is no longer the one the process started
// from: its resolved symlink target, file identity, size or modification time changed. An empty
// path, or one that could not be inspected at startup, never reports a change.
type ProgramWatch struct {
	path   string
	ok     bool
	target string
	info   os.FileInfo
}

// NewProgramWatch snapshots the program at path.
func NewProgramWatch(path string) *ProgramWatch {
	target, info, ok := probeProgram(path)
	if !ok {
		return &ProgramWatch{}
	}
	return &ProgramWatch{path: path, ok: true, target: target, info: info}
}

// Changed reports whether path now refers to a different file than at startup. A path that cannot
// currently be inspected returns false rather than claiming a newer version is present.
func (w *ProgramWatch) Changed() bool {
	if w == nil || !w.ok {
		return false
	}
	target, info, ok := probeProgram(w.path)
	if !ok {
		return false
	}
	return target != w.target || !os.SameFile(w.info, info) || info.Size() != w.info.Size() || !info.ModTime().Equal(w.info.ModTime())
}

func probeProgram(path string) (target string, info os.FileInfo, ok bool) {
	if path == "" {
		return "", nil, false
	}
	target, err1 := filepath.EvalSymlinks(path)
	info, err2 := os.Stat(path)
	if err1 != nil || err2 != nil {
		return "", nil, false
	}
	return target, info, true
}
