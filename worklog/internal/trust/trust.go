// Package trust edits the folders agy trusts: the array trustedWorkspaces of its settings file,
// which a harness of kind antigravity names as trust_file (spec §3). agy asks about every folder
// it was never told of, and a fresh checkout is one, so dispatch adds the checkout before it
// starts the agent and refresh removes it with the checkout.
//
// The file is agy's and the developer's: every other key and entry keeps its value.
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
	return edit(path, func(dirs []string) []string {
		if slices.Contains(dirs, dir) {
			return dirs
		}
		return append(dirs, dir)
	})
}

// Remove drops dir from the settings file at path. A dir or a file that is not there writes
// nothing.
func Remove(path, dir string) error {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return edit(path, func(dirs []string) []string {
		return slices.DeleteFunc(slices.Clone(dirs), func(d string) bool { return d == dir })
	})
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

	settings, mode := map[string]json.RawMessage{}, fs.FileMode(0o600)
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(b, &settings); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if settings == nil {
			return fmt.Errorf("%s: want a JSON object, not null", path)
		}
		fi, err := os.Stat(path)
		if err != nil {
			return err
		}
		mode = fi.Mode().Perm()
	}
	var dirs []string
	if raw, ok := settings[key]; ok {
		if err := json.Unmarshal(raw, &dirs); err != nil {
			return fmt.Errorf("%s: %s: %w", path, key, err)
		}
	}
	changed := change(dirs)
	if slices.Equal(changed, dirs) {
		return nil
	}
	if settings[key], err = encode(changed); err != nil {
		return err
	}
	if b, err = encode(settings); err != nil {
		return err
	}
	return replace(path, b, mode)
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
