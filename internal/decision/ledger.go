package decision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// Usage is what was counted against the caps: of the API this month, of the one-shot today.
type Usage struct {
	Month    string // the UTC month SpentUSD is of, YYYY-MM
	SpentUSD float64
	Day      string // the UTC day Calls is of, YYYY-MM-DD
	Calls    int64
}

const (
	monthLayout = "2006-01"
	dayLayout   = "2006-01-02"
)

// ledger is the state file: the month's spend and the day's calls. A call is counted before it
// is made, under a lock no call is made with, so caps hold over every process that shares the
// file and over calls that never come back. A file that cannot be read counts nothing and is an
// error: taking it for an empty one would start the spend over.
type ledger struct {
	path string
	now  func() time.Time
}

// state is the file's content. The spend is whole billionths of a dollar, so adding and taking
// back the same amount leaves it exactly as it was.
type state struct {
	Month        string `json:"month"`
	SpentNanoUSD int64  `json:"spent_nano_usd"`
	Day          string `json:"day"`
	Calls        int64  `json:"calls"`
}

// roll starts the month and the day over when now is past them. It never goes back: a clock
// behind the file's keeps counting in the file's period, or two clocks around midnight would
// start it over in turn.
func (s *state) roll(now time.Time) {
	if m := now.UTC().Format(monthLayout); m > s.Month {
		s.Month, s.SpentNanoUSD = m, 0
	}
	if d := now.UTC().Format(dayLayout); d > s.Day {
		s.Day, s.Calls = d, 0
	}
}

// reservation is what a call may cost, counted in month before the call is made.
type reservation struct {
	month string
	nano  int64
}

// reserve counts nano, the most a call may cost, against a cap of limit for the month.
func (l ledger) reserve(ctx context.Context, nano, limit int64) (reservation, error) {
	r := reservation{nano: nano}
	err := l.update(ctx, func(s *state) error {
		if s.SpentNanoUSD >= limit {
			return cappedError(fmt.Sprintf("the %s cap of %s is reached", dollars(limit), s.Month))
		}
		if left := limit - s.SpentNanoUSD; nano > left {
			return cappedError(fmt.Sprintf("the call may cost %s, and %s is left of the %s cap of %s",
				dollars(nano), dollars(left), dollars(limit), s.Month))
		}
		s.SpentNanoUSD += nano
		r.month = s.Month
		return nil
	})
	return r, err
}

// settle replaces r by nano, what the call did cost. In a later month there is nothing left to
// correct.
func (l ledger) settle(ctx context.Context, r reservation, nano int64) error {
	return l.update(ctx, func(s *state) error {
		if s.Month == r.month {
			s.SpentNanoUSD = min(max(s.SpentNanoUSD-r.nano, 0)+nano, maxNano)
		}
		return nil
	})
}

// call counts one call against a cap of limit for the day.
func (l ledger) call(ctx context.Context, limit int64) error {
	return l.update(ctx, func(s *state) error {
		if s.Calls >= limit {
			return cappedError(fmt.Sprintf("the cap of %d calls of %s is reached", limit, s.Day))
		}
		s.Calls++
		return nil
	})
}

// usage reads the file without its lock: it is only ever replaced whole.
func (l ledger) usage() (Usage, error) {
	s, err := l.read()
	if err != nil {
		return Usage{}, err
	}
	s.roll(l.now())
	return Usage{Month: s.Month, SpentUSD: float64(s.SpentNanoUSD) / nanoPerUSD, Day: s.Day, Calls: s.Calls}, nil
}

// lockTimeout bounds the wait for the file's lock, which is held for a read and a write.
const lockTimeout = 5 * time.Second

// update changes the file under its lock; an error of change writes nothing. It outlives ctx,
// which may have ended with the call it settles.
func (l ledger) update(ctx context.Context, change func(*state) error) error {
	if l.path == "" {
		return errors.New("there is no state file to count its calls in")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockTimeout)
	defer cancel()
	unlock, err := lock(ctx, l.path+".lock")
	if err != nil {
		return fmt.Errorf("lock of %s: %w", l.path, err)
	}
	defer unlock()
	s, err := l.read()
	if err != nil {
		return err
	}
	s.roll(l.now())
	if err := change(&s); err != nil {
		return err
	}
	return l.write(s)
}

// read is the file's state, a zero one when there is no file yet.
func (l ledger) read() (state, error) {
	if l.path == "" {
		return state{}, errors.New("there is no state file")
	}
	b, err := os.ReadFile(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return state{}, nil
	}
	if err != nil {
		return state{}, err
	}
	// Pointers, so that a key that is missing is not a count of 0.
	var in struct {
		Month        *string `json:"month"`
		SpentNanoUSD *int64  `json:"spent_nano_usd"`
		Day          *string `json:"day"`
		Calls        *int64  `json:"calls"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	bad := fmt.Errorf("%s is not a count of decisions: repair it, or remove it to start from zero", l.path)
	if dec.Decode(&in) != nil || in.Month == nil || in.SpentNanoUSD == nil || in.Day == nil || in.Calls == nil {
		return state{}, bad
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return state{}, bad
	}
	_, merr := time.Parse(monthLayout, *in.Month)
	_, derr := time.Parse(dayLayout, *in.Day)
	if merr != nil || derr != nil || *in.SpentNanoUSD < 0 || *in.Calls < 0 {
		return state{}, bad
	}
	return state{Month: *in.Month, SpentNanoUSD: *in.SpentNanoUSD, Day: *in.Day, Calls: *in.Calls}, nil
}

// write replaces the file whole.
func (l ledger) write(s state) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(l.path), filepath.Base(l.path)+".tmp.*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(append(b, '\n'))
	err = errors.Join(err, tmp.Sync(), tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), l.path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// lock takes an exclusive flock on the file at path, creating it and its directory, polling
// until ctx ends, and returns the function that releases it. The OS frees it when its holder
// dies.
func lock(ctx context.Context, path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			// Unlocked before the close: a child being forked holds a copy of the descriptor until
			// its exec, which would keep a lock that only closing releases.
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

const (
	nanoPerUSD = 1e9
	maxNano    = int64(1e18) // a billion dollars: far under where an int64 overflows
)

// toNano is usd in billionths of a dollar, at most maxNano.
func toNano(usd float64) int64 {
	return int64(math.Round(min(usd*nanoPerUSD, float64(maxNano))))
}

// dollars is nano for a reader, as $0.0123.
func dollars(nano int64) string { return Dollars(float64(nano) / nanoPerUSD) }

// Dollars is usd for a reader, to a millionth, as $5 or $0.0123.
func Dollars(usd float64) string {
	return "$" + strconv.FormatFloat(math.Round(usd*1e6)/1e6, 'f', -1, 64)
}
