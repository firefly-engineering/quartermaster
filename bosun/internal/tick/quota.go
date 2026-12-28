package tick

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/firefly-engineering/quartermaster/internal/quota"
)

// quotaLog wraps a quota.Meter for one full tick: it caches each account+pool's first live
// reading so later passes (such as the pulse) receive that live reading rather than a sub-minute
// kept-reading cache hit, records one reading per account (preferring a reading with a source over
// an unreadable attempt on another pool), and writes one summary line per judged account to stdout
// (docs/bosun.md).
type quotaLog struct {
	meter quota.Meter
	seen  map[string]quota.Budget
	live  map[quota.Account]quota.Budget
}

func newQuotaLog(m quota.Meter) *quotaLog {
	return &quotaLog{
		meter: m,
		seen:  map[string]quota.Budget{},
		live:  map[quota.Account]quota.Budget{},
	}
}

func (q *quotaLog) Budget(ctx context.Context, a quota.Account) quota.Budget {
	if b, ok := q.live[a]; ok {
		return b
	}
	b := q.meter.Budget(ctx, a)
	if b.Source != "" && b.Source != quota.SourceKept {
		q.live[a] = b
	}
	if prev, ok := q.seen[a.Name]; !ok || (prev.Source == "" && b.Source != "") {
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
