package quota

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"
)

// Account is a login a harness draws on: its name, the kind of its harnesses, and for
// antigravity the optional pool.
type Account struct {
	Name string
	Kind string
	Pool string
}

// Meter reads an account's usage and judges its pace.
type Meter struct {
	Dir    string                                    // the worklog's cache directory, where claude's readings are; "" has none
	Agy    func(ctx context.Context) ([]byte, error) // runs `agy usage --json`; nil when agy is not available
	Margin float64                                   // [quota] pace_margin
	Now    func() time.Time                          // the clock; nil is time.Now
}

// Pace is the pace of a. Usage that cannot be read is Unknown, with the reason.
func (m Meter) Pace(ctx context.Context, a Account) Verdict { return m.Budget(ctx, a).Verdict }

// Budget is the usage of a with its pace: Pace and the windows it was judged from. Usage that
// cannot be read is Unknown, with the reason, and has no windows.
func (m Meter) Budget(ctx context.Context, a Account) Budget {
	now := time.Now
	if m.Now != nil {
		now = m.Now
	}
	unknown := func(why string) Budget { return Budget{Verdict: Verdict{Unknown, why}} }
	judge := func(ws []Window, taken, at time.Time) Budget {
		slack, _ := Slack(ws, taken, at, m.Margin)
		return Budget{Verdict: Evaluate(ws, taken, at, m.Margin), Windows: Uses(ws, taken, at), Slack: slack}
	}
	switch a.Kind {
	case KindAntigravity:
		if m.Agy == nil {
			return unknown("agy is not on PATH")
		}
		out, err := m.Agy(ctx)
		if err != nil {
			return unknown(fmt.Sprintf("agy usage failed: %v", err))
		}
		ws, err := ParseAgy(out, a.Pool)
		if err != nil {
			return unknown(err.Error())
		}
		t := now()
		return judge(ws, t, t)
	case KindClaude:
		r, err := Load(m.Dir, a.Name)
		if errors.Is(err, ErrNoReading) {
			return unknown("no reading kept: pipe the status line into `worklog quota record --account " + a.Name + "`")
		}
		if err != nil {
			return unknown(err.Error())
		}
		return judge(r.Windows, r.Taken, now())
	}
	return unknown(fmt.Sprintf("no usage reading for kind %q", a.Kind))
}

// CacheDir is the worklog's cache directory: $XDG_CACHE_HOME, else ~/.cache, joined with
// quartermaster/worklog, where `worklog quota record` keeps readings and bosun reads them. A
// relative XDG_CACHE_HOME is ignored, as the XDG spec requires. It returns "" when neither base
// is known.
func CacheDir(xdgCacheHome, home string) string {
	base := xdgCacheHome
	if !filepath.IsAbs(base) {
		if home == "" {
			return ""
		}
		base = filepath.Join(home, ".cache")
	}
	return filepath.Join(base, "quartermaster", "worklog")
}
