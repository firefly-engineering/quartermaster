package tick

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/quota"
)

// quotaLog wraps a quota.Meter for one full tick: it records the reading used for each account
// once (preferring a reading with a source over an unreadable attempt on another pool, and
// keeping the first reading so a dispatch-time command read is not overwritten by the pulse's
// cache hit) and writes one summary line per judged account to stdout (docs/bosun.md).
type quotaLog struct {
	meter quota.Meter
	seen  map[string]quota.Budget
}

func newQuotaLog(m quota.Meter) *quotaLog {
	return &quotaLog{meter: m, seen: map[string]quota.Budget{}}
}

func (q *quotaLog) Budget(ctx context.Context, a quota.Account) quota.Budget {
	b := q.meter.Budget(ctx, a)
	prev, ok := q.seen[a.Name]
	if !ok || (prev.Source == "" && b.Source != "") {
		q.seen[a.Name] = b
	} else if prev.Source != "" && prev.Source != quota.SourceKept && b.Source == quota.SourceKept && b.Failed == "" {
		// This tick already read the account live; the pulse's cache hit is that live reading.
		b.Source = prev.Source
		b.Taken = time.Time{}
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
