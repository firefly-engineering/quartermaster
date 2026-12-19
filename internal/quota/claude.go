package quota

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ParseStatusline is the windows of the JSON Claude Code passes a status line on stdin
// (`rate_limits.five_hour` and `rate_limits.seven_day`, https://code.claude.com/docs/en/statusline):
// `used_percentage` is 0 to 100 and may be a float, `resets_at` is epoch seconds. A window that
// is missing or malformed is left out. ok is false for input that is no JSON object or has no
// window at all, which a status line sends before the first reply.
func ParseStatusline(in []byte) (windows []Window, ok bool) {
	var v struct {
		RateLimits struct {
			FiveHour *statusWindow `json:"five_hour"`
			SevenDay *statusWindow `json:"seven_day"`
		} `json:"rate_limits"`
	}
	if json.Unmarshal(in, &v) != nil {
		return nil, false
	}
	for _, c := range []struct {
		name string
		w    *statusWindow
	}{{Window5h, v.RateLimits.FiveHour}, {WindowWeekly, v.RateLimits.SevenDay}} {
		if c.w == nil || c.w.Used == nil || math.IsNaN(*c.w.Used) {
			continue
		}
		length, _ := Length(c.name)
		w := Window{Name: c.name, Used: min(max(*c.w.Used/100, 0), 1), Len: length}
		if c.w.ResetsAt != nil && *c.w.ResetsAt > 0 {
			w.Reset = time.Unix(int64(*c.w.ResetsAt), 0).UTC()
		}
		windows = append(windows, w)
	}
	return windows, len(windows) > 0
}

type statusWindow struct {
	Used     *float64 `json:"used_percentage"`
	ResetsAt *float64 `json:"resets_at"`
}

// Reading is the latest reading of an account kept in the cache directory, with when it was taken.
type Reading struct {
	Taken   time.Time `json:"taken"`
	Windows []Window  `json:"windows"`
}

// ErrNoReading is the error of an account with no reading kept.
var ErrNoReading = errors.New("no reading kept")

// Slug is the part of a file name that names account: lowercased, with every rune outside
// `a-z0-9` replaced by `-`.
func Slug(account string) string {
	return strings.Map(func(c rune) rune {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			return c
		case c >= 'A' && c <= 'Z':
			return c + 'a' - 'A'
		}
		return '-'
	}, account)
}

func file(dir, account string) string { return filepath.Join(dir, "quota-"+Slug(account)+".json") }

// Record keeps the status line JSON in as account's latest reading, taken at now, in dir. Input
// that holds no usage leaves the kept reading as it is, and is no error. With no dir it keeps
// nothing. The file is replaced atomically, so a reader never sees half of one.
func Record(dir, account string, in []byte, now time.Time) error {
	ws, ok := ParseStatusline(in)
	if !ok || dir == "" {
		return nil
	}
	b, err := json.Marshal(Reading{Taken: now.UTC(), Windows: ws})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "quota-*.tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), file(dir, account)); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

// Load is account's kept reading, or [ErrNoReading].
func Load(dir, account string) (Reading, error) {
	if dir == "" {
		return Reading{}, ErrNoReading
	}
	b, err := os.ReadFile(file(dir, account))
	if errors.Is(err, fs.ErrNotExist) {
		return Reading{}, ErrNoReading
	}
	if err != nil {
		return Reading{}, err
	}
	var r Reading
	if err := json.Unmarshal(b, &r); err != nil {
		return Reading{}, fmt.Errorf("%s: %w", file(dir, account), err)
	}
	return r, nil
}
