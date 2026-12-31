package environment

import (
	"context"
	"errors"
	"testing"
)

type preparer struct {
	name  string
	ready bool
	fails error
	made  int
}

func (p *preparer) Prepared(context.Context, string) (string, bool, error) {
	return p.name, p.ready, nil
}

func (p *preparer) PrepareFor(context.Context, string, func(string)) error {
	p.made++
	p.ready = p.fails == nil
	return p.fails
}

// Several are ready once each is; one that is ready already, and may refuse to be prepared, is left alone.
func TestPreparers(t *testing.T) {
	t.Parallel()
	done, one, bad := &preparer{name: "a", ready: true, fails: errors.New("nothing to prepare")}, &preparer{name: "b"}, &preparer{name: "c", fails: errors.New("boom")}
	all := Preparers{done, one}
	if _, ready, _ := all.Prepared(t.Context(), "o/r"); ready {
		t.Error("ready with one that is not")
	}
	if err := all.PrepareFor(t.Context(), "o/r", nil); err != nil || done.made != 0 || one.made != 1 {
		t.Errorf("%v: made %d and %d", err, done.made, one.made)
	}
	if name, ready, err := all.Prepared(t.Context(), "o/r"); name != "a+b" || !ready || err != nil {
		t.Errorf("%q, %v, %v", name, ready, err)
	}
	one.ready = false
	if err := (Preparers{bad, one}).PrepareFor(t.Context(), "o/r", nil); !errors.Is(err, bad.fails) || one.made != 2 {
		t.Errorf("one that fails stopped the other: %v", err)
	}
}
