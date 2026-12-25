package tick

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/quota"
)

// quotaLog wraps a quota.Meter for one full tick: it records the reading used for each account
// once (preferring a reading with a source over an unreadable attempt on another pool, and
// keeping the first reading so a dispatch-time command read is not overwritten by the pulse's
// cache hit) and writes one summary line per judged account to stdout (docs/bosun.md).
type quotaLog struct {
	build func() quota.Meter
	built bool
	meter quota.Meter
	seen  map[string]quota.Budget
}

func newQuotaLog(build func() quota.Meter) *quotaLog {
	return &quotaLog{build: build, seen: map[string]quota.Budget{}}
}

func (q *quotaLog) Budget(ctx context.Context, a quota.Account) quota.Budget {
	if !q.built {
		q.meter = q.build()
		q.built = true
	}
	b := q.meter.Budget(ctx, a)
	prev, ok := q.seen[a.Name]
	if !ok || (prev.Source == "" && b.Source != "") {
		q.seen[a.Name] = b
	}
	return b
}

func (q *quotaLog) write(out io.Writer) error {
	for _, name := range slices.Sorted(maps.Keys(q.seen)) {
		if _, err := fmt.Fprintln(out, "bosun: quota "+name+": "+q.seen[name].Origin()); err != nil {
			return err
		}
	}
	return nil
}

// agyTimeout bounds `agy usage --json`, which makes no model call.
const agyTimeout = 30 * time.Second

// quotaMeter reads each quota's usage for the quota hold (ADR 0020, ADR 0024): claude's from the
// worklog's cache directory, where `worklog quota record` keeps it (refreshed by an account's
// usage_command or token_command when configured), antigravity's from `agy usage --json` when agy is on PATH.
// [quota] pace_margin is the margin, and grace the floor.
func quotaMeter(cfg config.Config, h Host) quota.Meter {
	m := quota.Meter{Dir: quota.CacheDir(h.Getenv("XDG_CACHE_HOME"), h.Home), Margin: cfg.Quota.PaceMargin, Grace: cfg.Quota.Grace, Now: h.Now}
	if agy, err := h.LookPath("agy"); err == nil {
		m.Agy = func(ctx context.Context) ([]byte, error) {
			ctx, cancel := context.WithTimeout(ctx, agyTimeout)
			defer cancel()
			return command.Run(ctx, agy, "", h.Environ, []string{"usage", "--json"})
		}
	}
	for name, acct := range cfg.Account {
		var run quota.Runner
		switch {
		case len(acct.UsageCommand) > 0:
			run = quota.CommandRunner(acct.UsageCommand, h.LookPath, h.Environ)
		case len(acct.TokenCommand) > 0:
			run = quota.TokenRunner(acct.TokenCommand, h.LookPath, h.Environ, &http.Client{}, h.Usage)
		default:
			continue
		}
		if m.Claude == nil {
			m.Claude = map[string]quota.Runner{}
		}
		m.Claude[name] = run
	}
	return m
}
