package tick

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/backoff"
	"github.com/firefly-engineering/quartermaster/bosun/internal/breaker"
	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/pace"
	"github.com/firefly-engineering/quartermaster/bosun/internal/readystate"
	"github.com/firefly-engineering/quartermaster/bosun/internal/stale"
	"github.com/firefly-engineering/quartermaster/internal/ghcache"
)

// state is bosun's state directory as one tick has it open. A nil store is off: what it would
// keep is turned off, or what it serves does not run. The tick holds the pass lock.
type state struct {
	dir     string
	cache   *ghcache.Cache // the ETag cache of gh's REST reads
	pace    *pace.State    // off with no [pace] table
	backoff *backoff.Store
	stale   *stale.Store // off with no stale_after
	breaker *breaker.Store
	ready   *readystate.Store
}

// openState opens the state directory at dir. The stores are opened as the tick gets to them,
// and [state.save] writes those that were.
func openState(dir string) *state {
	return &state{dir: dir, cache: ghcache.Open(dir, ghcache.DefaultMaxAge, nil)}
}

func (s *state) join(name string) string { return filepath.Join(s.dir, name) }

// openPace reads the pace state and takes the wake, reporting whether there was one.
func (s *state) openPace() (woke bool, err error) {
	p := pace.Load(s.join(pace.File))
	p.Low = false
	if woke, err = pace.Take(s.join(pace.WakeFile)); err != nil {
		return false, err
	}
	s.pace = &p
	return woke, nil
}

// savePace writes the pace state of a tick that ended at end.
func (s *state) savePace(end time.Time, low, changed bool) error {
	if s.pace == nil {
		return nil
	}
	s.pace.Ended, s.pace.Low = end, low
	if changed {
		s.pace.Changed = end
	}
	return s.pace.Save(s.join(pace.File))
}

func (s *state) openBackoff(cfg config.Config) (err error) {
	base, maxWait := cfg.Backoff.Durations()
	s.backoff, err = backoff.Open(s.join(backoff.File), base, maxWait)
	return err
}

// openDispatch opens the stores the dispatch pass alone keeps, the ready issues apart.
func (s *state) openDispatch(cfg config.Config) error {
	// With no stale_after the check is off: no state is kept, and none is left to age.
	var st *stale.Store
	path := s.join(stale.File)
	if after := cfg.Dispatch.Stale(); after > 0 {
		var err error
		if st, err = stale.Open(path, after); err != nil {
			return err
		}
	} else if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	br, err := breaker.Open(s.join(breaker.File))
	if err != nil {
		return err
	}
	s.stale, s.breaker = st, br
	return nil
}

// openReady opens the ready issues kept between passes. start, the pass's, is the clock of their
// watermarks (docs/bosun.md), so it is opened as the pass starts.
func (s *state) openReady(start time.Time) *readystate.Store {
	s.ready = readystate.Open(s.join(readystate.File), start)
	return s.ready
}

// save writes the stores that were opened, the pace apart, which is written at the tick's end.
func (s *state) save(out io.Writer) error {
	if err := s.ready.Save(); err != nil {
		// Losing the state only costs the next pass a full list: say so, and do not fail the tick.
		_, _ = fmt.Fprintf(out, "dispatch: %v; the next pass lists in full\n", err)
	}
	return errors.Join(s.stale.Save(), s.breaker.Save(), s.backoff.Save())
}
