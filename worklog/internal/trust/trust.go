// Package trust edits the folders agy trusts: adds a fresh checkout to, and removes it from,
// trustedWorkspaces of a harness's trust_file (for a harness of kind antigravity, spec §3) or of
// a sandboxed agy profile's settings file (spec §9.2). agy asks about every folder it was never
// told of, and a fresh checkout is one, so dispatch adds the checkout before it starts the agent
// and refresh removes it with the checkout.
//
// The file is agy's and the developer's: every other key and entry keeps its value. [Added] does
// the edit alone, for a file sandbox reads and writes on a run's machine.
package trust

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
)

// key is the settings key that holds the trusted folders.
const key = "trustedWorkspaces"

// Add trusts dir, an absolute path, in the settings file at path, creating the file when it is
// missing. A dir trusted already writes nothing.
func Add(path, dir string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return edit(path, adding(dir))
}

// Remove drops dir from the settings file at path. A dir or a file that is not there writes
// nothing.
func Remove(path, dir string) error {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return edit(path, removing(dir))
}

// edit replaces the trusted folders of the file at path with what change makes of them, and
// leaves the file alone when they are the same.
func edit(path string, change func([]string) []string) error {
	// The rename must replace the file a symlink points at, not the link.
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	} else if _, lerr := os.Lstat(path); lerr == nil {
		return fmt.Errorf("%s is a symlink that does not resolve: %w", path, err)
	}
	unlock, err := lock(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer unlock()

	mode := fs.FileMode(0o600)
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		b = []byte("{}")
	case err != nil:
		return err
	default:
		fi, err := os.Stat(path)
		if err != nil {
			return err
		}
		mode = fi.Mode().Perm()
	}
	if b, err = edited(b, change); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if b == nil {
		return nil
	}
	return replace(path, b, mode)
}

// Added is settings, the content of a settings file, with dir, an absolute path, trusted; nil when it
// is already. It is Add for a file the caller reads and writes, as one on another machine, and keeps
// from being edited by two at once.
func Added(settings []byte, dir string) ([]byte, error) { return edited(settings, adding(dir)) }

// Removed is settings with dir no longer trusted; nil when it was not. It is to Remove as Added is to
// Add.
func Removed(settings []byte, dir string) ([]byte, error) { return edited(settings, removing(dir)) }

func removing(dir string) func([]string) []string {
	return func(dirs []string) []string {
		return slices.DeleteFunc(slices.Clone(dirs), func(d string) bool { return d == dir })
	}
}

func adding(dir string) func([]string) []string {
	return func(dirs []string) []string {
		if slices.Contains(dirs, dir) {
			return dirs
		}
		return append(dirs, dir)
	}
}

// edited is b, a settings file, with its trusted folders replaced by what change makes of them; nil
// when they are the same.
func edited(b []byte, change func([]string) []string) ([]byte, error) {
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(b, &settings); err != nil {
		return nil, err
	}
	if settings == nil {
		return nil, errors.New("want a JSON object, not null")
	}
	var dirs []string
	if raw, ok := settings[key]; ok {
		if err := json.Unmarshal(raw, &dirs); err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
	}
	changed := change(dirs)
	if slices.Equal(changed, dirs) {
		return nil, nil
	}
	var err error
	if settings[key], err = encode(changed); err != nil {
		return nil, err
	}
	return encode(settings)
}

// encode is v as indented JSON, with <, > and & as they are: a permission rule may hold them.
func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	err := e.Encode(v)
	return b.Bytes(), err
}

// replace writes b to path through a temporary file and a rename, so a reader never sees half.
func replace(path string, b []byte, mode fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	err = errors.Join(werr, tmp.Chmod(mode), tmp.Sync(), tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// lock takes an exclusive flock on the directory dir, so a dispatch and a refresh that overlap
// do not lose each other's edit, and returns what releases it. Locking the directory leaves no
// lock file among agy's. agy itself takes no lock.
func lock(dir string) (func(), error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("locking %s: %w", dir, err)
	}
	return func() { _ = f.Close() }, nil // closing the descriptor releases the lock
}
