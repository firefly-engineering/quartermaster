package quota

import (
	"errors"
	"fmt"
	"slices"
)

// Quota is an account's pool of usage windows (ADR 0024): the key a channel draws on. Pool is
// "" for an account with no pools, as the claude login, and for every pool of an antigravity
// account.
type Quota struct {
	Account string
	Pool    string
}

func (q Quota) String() string {
	if q.Pool == "" {
		return q.Account
	}
	return q.Account + " (" + q.Pool + ")"
}

// Headroom is a quota's slack, or that it is unknown.
type Headroom struct {
	Slack float64 // see Slack; meaningless when not Known
	Known bool    // false for usage that cannot be read
}

// Available reports whether a channel on a quota read as r may be used: unknown readings are
// available, as under ADR 0020, but rank last.
func (r Headroom) Available() bool { return !r.Known || r.Slack >= 0 }

// Model is a model's channels, as the quotas they draw on, in config order.
type Model struct {
	Name   string
	Quotas []Quota
}

// Choice is the channel Resolve picked.
type Choice struct {
	Model    int      // the index in the models given
	Channel  int      // the index in that model's Quotas
	Headroom Headroom // the chosen quota's reading
	// None is true when no qualifying channel is available: the choice is then the best of the
	// weakest qualifying model, which a dispatch the developer starts takes anyway.
	None bool
}

// ErrNoModel is wrapped by Resolve's error for a minimum no model has.
var ErrNoModel = errors.New("no such model")

// Resolve picks the channel for work whose weakest acceptable model is minimum (ADR 0024). Models
// are weakest first. It takes the weakest model ranked at or above minimum with an available
// channel (Headroom.Available); among that model's channels, the largest slack, an unknown
// reading after every known one, a tie to the channel listed first. With no channel available
// anywhere, None is set and the choice is the same pick among the weakest qualifying model that
// has a channel inside allowed.
//
// allowed is the project's perimeter: only channels whose account is in it are candidates, even
// for the None fallback, and read is never called for a channel outside it. A nil allowed admits
// every account; a non-nil empty map admits none.
//
// read is asked for a quota only when a model needs it, weakest first, and may be asked twice
// for one quota: a caller that pays for a reading keeps it. A model with no allowed channels is
// skipped, and a minimum with no model qualifying, or one no model has, is an error.
func Resolve(models []Model, minimum string, allowed map[string]bool, read func(Quota) Headroom) (Choice, error) {
	from := slices.IndexFunc(models, func(m Model) bool { return m.Name == minimum })
	if from < 0 {
		return Choice{}, fmt.Errorf("%w: %q", ErrNoModel, minimum)
	}
	var fallback *Choice
	for i := from; i < len(models); i++ {
		best, ok := pick(i, models[i], allowed, read)
		if best.Channel < 0 {
			continue
		}
		if ok {
			return best, nil
		}
		if fallback == nil {
			fallback = &best
		}
	}
	if fallback == nil {
		if allowed != nil {
			return Choice{}, fmt.Errorf("%w: model %q and the ones above it have no channels inside the perimeter", ErrNoModel, minimum)
		}
		return Choice{}, fmt.Errorf("%w: model %q and the ones above it have no channels", ErrNoModel, minimum)
	}
	fallback.None = true
	return *fallback, nil
}

// pick is the best allowed channel of m, and whether it is available. Channel is -1 when m has
// no channel inside allowed.
func pick(i int, m Model, allowed map[string]bool, read func(Quota) Headroom) (Choice, bool) {
	best := Choice{Model: i, Channel: -1}
	for c, q := range m.Quotas {
		if allowed != nil && !allowed[q.Account] {
			continue
		}
		r := read(q)
		if best.Channel < 0 || beats(r, best.Headroom) {
			best = Choice{Model: i, Channel: c, Headroom: r}
		}
	}
	return best, best.Channel >= 0 && best.Headroom.Available()
}

// beats reports whether reading a is strictly better than b: an available one over one that is
// not, a known one over an unknown, then the larger slack.
func beats(a, b Headroom) bool {
	switch {
	case a.Available() != b.Available():
		return a.Available()
	case a.Known != b.Known:
		return a.Known
	case !a.Known:
		return false
	}
	return a.Slack > b.Slack
}

// Reuse is the channel a dispatch again takes over from the last one (ADR 0024): one of model
// prev that offers takes, while prev is ranked at minimum or above, the channel is inside allowed
// (as Resolve) and its quota is available; the first listed wins. ok is false when there is none,
// and the caller resolves afresh.
func Reuse(models []Model, minimum, prev string, offers func(model, channel int) bool, allowed map[string]bool, read func(Quota) Headroom) (Choice, bool) {
	from := slices.IndexFunc(models, func(m Model) bool { return m.Name == minimum })
	i := slices.IndexFunc(models, func(m Model) bool { return m.Name == prev })
	if from < 0 || i < from {
		return Choice{}, false
	}
	for j, q := range models[i].Quotas {
		if !offers(i, j) || allowed != nil && !allowed[q.Account] {
			continue
		}
		if h := read(q); h.Available() {
			return Choice{Model: i, Channel: j, Headroom: h}, true
		}
	}
	return Choice{}, false
}
