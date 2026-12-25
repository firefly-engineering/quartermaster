package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"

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
