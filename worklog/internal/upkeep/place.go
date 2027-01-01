package upkeep

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
)

// place is a machine's room for one preparation or removal: a lock, which the process that does it holds to its end, and a
// file that says what it does. A file with no holder is of one that was killed.
type place struct{ at string }

// here names this machine's place: no machine can be called so.
const here = "+here"

func (k Keeper) place(machine string) place {
	return place{filepath.Join(k.Dir, "places", cmp.Or(machine, here))}
}

func (p place) take(ctx context.Context) (release func(), err error) {
	return filelock.Lock(ctx, p.at+".lock")
}

// try is take, but a filelock.ErrHeld when another has the place.
func (p place) try() (release func(), err error) { return filelock.Try(p.at + ".lock") }

// running is a preparation under way, or a removal.
type running struct {
	vocab.Unprepared
	Name  string    `json:"name"` // the image's, "" when it is not known
	Since time.Time `json:"since"`
	Auto  bool      `json:"auto"` // Tend started it
	// Starting is written by Tend, for the process it is about to start, which writes its own.
	Starting bool `json:"starting,omitempty"`
	// Removes makes it a removal: the names of the bases and volumes of containers that go, and since when each is unused.
	Removes map[string]time.Time `json:"removes,omitempty"`
	// Projects are those that the Tend which starts a removal knew: a volume of one of them may be of use again.
	Projects []string `json:"projects,omitempty"`
}

func (r running) removal() bool { return len(r.Removes) > 0 }

// what names r, which may not have said yet what it is.
func (r running) what() string {
	if r.removal() {
		return "the removal of unused bases and volumes"
	}
	if r.Unprepared == (vocab.Unprepared{}) {
		return "another preparation"
	}
	return "the preparation of " + r.What()
}

func (p place) set(r running) error { return write(p.at+".json", r) }
func (p place) clear() error        { return remove(p.at + ".json") }

// get is what the place says is under way, ok false for nothing.
func (p place) get() (r running, ok bool) { return r, read(p.at+".json", &r) }

// failure is how the preparations of one image failed, with no success since.
type failure struct {
	Reason string    `json:"reason"` // the last one's
	Ended  time.Time `json:"ended"`
	Count  int       `json:"count"`
}

// failed is the file of image name's failures. Another base or flake.lock is another image, which has none.
func (k Keeper) failed(name string) string {
	sum := sha256.Sum256([]byte(name))
	return filepath.Join(k.Dir, "failed", hex.EncodeToString(sum[:8])+".json")
}

func (k Keeper) failure(name string) (f failure) {
	read(k.failed(name), &f)
	return f
}

func (k Keeper) fail(name, reason string) error {
	return write(k.failed(name), failure{Reason: reason, Ended: k.Now(), Count: k.failure(name).Count + 1})
}

func (k Keeper) forget(name string) error { return remove(k.failed(name)) }

// awaited reports whether r is of a process that Tend started and that may still come to take the place.
func (k Keeper) awaited(r running) bool { return r.Starting && k.Now().Sub(r.Since) < handover }

// died counts what p says is under way as failed, when it is one that Tend started and that is gone with no word: it
// was killed, by a restart perhaps. One still awaited did not, and a removal has no failure to keep: what is left is found again. The caller holds the place.
func (k Keeper) died(p place) error {
	if r, ok := p.get(); ok && r.Auto && !r.removal() && !k.awaited(r) {
		return k.fail(r.Name, "it ended with no word: it was killed, or could not start")
	}
	return nil
}

// outdated is how long a failure is kept: one that is still wanted has failed again long before.
const outdated = 7 * 24 * time.Hour

// sweepFailures removes the failures of images that nothing has tried to make for a time.
func (k Keeper) sweepFailures() error {
	files, err := filepath.Glob(filepath.Join(k.Dir, "failed", "*.json"))
	for _, file := range files {
		var f failure
		if read(file, &f) && k.Now().Sub(f.Ended) > outdated {
			err = errors.Join(err, remove(file))
		}
	}
	return err
}

// retry is when what failed may be tried again: twice the base after the first failure, then twice as long after each.
func (f failure) retry(in vocab.Tend) time.Time {
	wait, most := cmp.Or(in.RetryBase, vocab.DefaultRetryBase), cmp.Or(in.RetryMax, vocab.DefaultRetryMax)
	for range f.Count {
		if wait *= 2; wait >= most {
			wait = most
			break
		}
	}
	return f.Ended.Add(wait)
}

// read decodes the file at path into v, false when there is none, or none that reads: what is kept here is only
// what to show and what to wait for.
func read(path string, v any) bool {
	b, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(b, v) == nil
}

// write replaces the file at path whole, as another process may read it.
func write(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".new-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(append(b, '\n'))
	if err = errors.Join(err, tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

func remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
