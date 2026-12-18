// Package trackertest is a fake tracker for the tests of the packages that call one: issues
// held in memory, answered as a tracker.Tracker, with every write logged. A call about an issue
// the test never added fails the read with tracker.ErrNotFound, as a tracker does.
package trackertest

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Fake is an in-memory tracker.Tracker, safe for parallel use.
type Fake struct {
	mu     sync.Mutex
	issues map[tracker.Ref]*tracker.Issue
	order  []tracker.Ref
	fail   map[tracker.Ref]error
	reads  []tracker.Ref
	log    []string
}

var _ tracker.Tracker = (*Fake)(nil)

// New is an empty fake.
func New(t *testing.T) *Fake {
	t.Helper()
	return &Fake{issues: map[tracker.Ref]*tracker.Issue{}, fail: map[tracker.Ref]error{}}
}

// Add puts is in the fake, replacing the issue with its Ref. An issue with no State is Open.
func (f *Fake) Add(is tracker.Issue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if is.State == 0 {
		is.State = tracker.Open
	}
	if _, ok := f.issues[is.Ref]; !ok {
		f.order = append(f.order, is.Ref)
	}
	f.issues[is.Ref] = &is
}

// Fail makes every call about ref return err; nil lifts it.
func (f *Fake) Fail(ref tracker.Ref, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.fail, ref)
		return
	}
	f.fail[ref] = err
}

// Reads is the refs Issue was asked about, in order.
func (f *Fake) Reads() []tracker.Ref {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reads)
}

// Log is every write, in order, as `comment o/r#1: text`, `label o/r#1 +name`, `label o/r#1
// -name` and `state o/r#1 closed completed`.
func (f *Fake) Log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

// Issue answers from the issues added.
func (f *Fake) Issue(_ context.Context, ref tracker.Ref) (tracker.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, ref)
	if err := f.fail[ref]; err != nil {
		return tracker.Issue{}, err
	}
	is, ok := f.issues[ref]
	if !ok {
		return tracker.Issue{}, fmt.Errorf("%s: %w", ref, tracker.ErrNotFound)
	}
	return clone(*is), nil
}

// Ready lists the project's open issues carrying tracker.Label, in the order they were added.
func (f *Fake) Ready(_ context.Context, project string) ([]tracker.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []tracker.Issue
	for _, ref := range f.order {
		is := f.issues[ref]
		if ref.Repo == project && is.State == tracker.Open && slices.Contains(is.Labels, tracker.Label) {
			out = append(out, clone(*is))
		}
	}
	return out, nil
}

// Comment logs the comment.
func (f *Fake) Comment(_ context.Context, ref tracker.Ref, body string) error {
	return f.write(ref, fmt.Sprintf("comment %s: %s", ref, body), nil)
}

// SetLabel adds or removes the label.
func (f *Fake) SetLabel(_ context.Context, ref tracker.Ref, label string, on bool) error {
	sign := "-"
	if on {
		sign = "+"
	}
	return f.write(ref, fmt.Sprintf("label %s %s%s", ref, sign, label), func(is *tracker.Issue) {
		is.Labels = slices.DeleteFunc(is.Labels, func(l string) bool { return l == label })
		if on {
			is.Labels = append(is.Labels, label)
		}
	})
}

// SetState opens or closes the issue; Merged is refused, as the GitHub implementation does.
func (f *Fake) SetState(_ context.Context, ref tracker.Ref, state tracker.State, reason tracker.Reason) error {
	if state != tracker.Open && state != tracker.Closed {
		return fmt.Errorf("%s: cannot set state %s", ref, state)
	}
	return f.write(ref, fmt.Sprintf("state %s %s %s", ref, state, reason), func(is *tracker.Issue) {
		is.State, is.Reason, is.ClosedBy = state, "", ""
		if state == tracker.Closed {
			is.Reason = reason
		}
	})
}

func (f *Fake) write(ref tracker.Ref, entry string, apply func(*tracker.Issue)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail[ref]; err != nil {
		return err
	}
	is, ok := f.issues[ref]
	if !ok {
		return fmt.Errorf("%s: %w", ref, tracker.ErrNotFound)
	}
	if apply != nil {
		apply(is)
	}
	f.log = append(f.log, entry)
	return nil
}

func clone(is tracker.Issue) tracker.Issue {
	is.Labels = slices.Clone(is.Labels)
	return is
}
