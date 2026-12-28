package tools

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// Renewal is what Renew did.
type Renewal struct {
	Renewed []string    `json:"renewed"` // the records whose run got a token, by id
	Failed  []Unrenewed `json:"failed"`
}

// Unrenewed is a live run with a token that is due and was not renewed: it keeps the one it has.
type Unrenewed struct {
	Item    string `json:"item"`
	Machine string `json:"machine"`
	Reason  string `json:"reason"`
}

// Renew is `worklog renew`: the tokens that live runs on other machines hold in files there, each minted
// again here and replaced there once less than half of its life remains (ADR 0033). bosun's every tick asks
// for it. The machines are asked at once, and one that is not reachable is asked no more for its other runs.
// It writes no record. Not a tool.
func (d Deps) Renew(ctx context.Context) (Renewal, error) {
	out := Renewal{Renewed: []string{}, Failed: []Unrenewed{}}
	if _, err := d.vault(); err != nil {
		return out, err
	}
	// A record that does not parse is left out; refresh reports it.
	recs, err := d.records().List(nil)
	if len(recs) == 0 && err != nil {
		return out, err
	}
	on := map[string][]*record.Record{}
	for _, rec := range recs {
		// Its agent is at work, or idle in its tab, where its checkout is.
		if dispatch.PaneAway(d.Config, rec) && dispatch.Away(d.Config, rec, rec.WS) && rec.PaneMachine == rec.Machine {
			on[rec.Machine] = append(on[rec.Machine], rec)
		}
	}
	var mu sync.Mutex
	var all sync.WaitGroup
	for name, recs := range on {
		all.Go(func() {
			for _, rec := range recs {
				renewed, err := d.renew(ctx, rec)
				mu.Lock()
				if renewed {
					out.Renewed = append(out.Renewed, rec.ID)
				}
				if err != nil {
					out.Failed = append(out.Failed, Unrenewed{Item: rec.ID, Machine: name, Reason: err.Error()})
				}
				mu.Unlock()
				if errors.Is(err, machine.ErrNotReachable) {
					return
				}
			}
		})
	}
	all.Wait()
	slices.Sort(out.Renewed)
	slices.SortFunc(out.Failed, func(a, b Unrenewed) int {
		return cmp.Or(strings.Compare(a.Machine, b.Machine), strings.Compare(a.Item, b.Item))
	})
	return out, ctx.Err()
}

func (d Deps) renew(ctx context.Context, rec *record.Record) (bool, error) {
	at := dispatch.PlacedOf(rec, rec.WS)
	if !d.Config.Place(at.Repo, at.Claimed).Boxed(rec.Harness) {
		return false, nil // on a bare host its tokens went with its launch, whether or not its machine is configured still
	}
	env, err := d.Environment.For(at)
	if err != nil {
		return false, err
	}
	r, ok := env.(environment.TokenRenewer)
	if !ok {
		return false, errors.New("its environment cannot renew them")
	}
	return r.RenewTokens(ctx, at.Checkout, rec.Harness)
}
