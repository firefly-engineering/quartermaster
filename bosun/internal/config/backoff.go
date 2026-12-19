package config

import (
	"errors"
	"fmt"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/backoff"
)

// Backoff is the [backoff] table: how bosun spaces out re-checking a PR that stays unchanged
// (docs/bosun.md, "Backoff"). Both keys are timing defaults, not a developer's preference.
type Backoff struct {
	// Max is the longest wait between two checks of one ref, a Go duration; "2h" when empty.
	Max string `toml:"max"`
	// Tick is the interval of the timer that runs `bosun tick`, a Go duration, the wait after a
	// change; "5m" when empty. Set it to the module's `interval`.
	Tick string `toml:"tick"`
}

// Durations returns the base (Tick) and the cap (Max), with their defaults.
func (b Backoff) Durations() (base, max time.Duration) {
	base, max = backoff.DefaultBase, backoff.DefaultMax
	if d, err := time.ParseDuration(b.Tick); err == nil {
		base = d
	}
	if d, err := time.ParseDuration(b.Max); err == nil {
		max = d
	}
	return base, max
}

// validate reports why b is not a backoff table.
func (b Backoff) validate() error {
	var errs []error
	for _, k := range []struct{ name, v string }{{"max", b.Max}, {"tick", b.Tick}} {
		if k.v == "" {
			continue
		}
		if d, err := time.ParseDuration(k.v); err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("%s %q: want a positive duration such as \"2h\"", k.name, k.v))
		}
	}
	base, max := b.Durations()
	if max < base {
		errs = append(errs, errors.New("max: want at least tick"))
	}
	return errors.Join(errs...)
}
