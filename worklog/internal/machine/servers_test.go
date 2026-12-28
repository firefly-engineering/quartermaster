package machine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/rex"
)

// Servers: a machine is asked once whatever it says, and a machine that is down is waited for once.
func TestServersAskOnce(t *testing.T) {
	t.Parallel()
	calls := 0
	refuse := func(err error) rex.Client {
		return rex.Client{Run: func(context.Context, ...string) ([]byte, error) { calls++; return nil, err }}
	}
	s := NewServers(rex.Client{}, map[string]rex.Client{"down": refuse(errors.New("no route"))})
	s.Ask(t.Context())
	if _, err := s.On("down").Rex.PaneGet(t.Context(), "w1/p1"); err == nil || !strings.Contains(err.Error(), "machine down does not answer: no route") || calls != 1 {
		t.Errorf("%v, %d calls", err, calls)
	}
	if got := s.Silent(); len(got) != 1 || got[0].Machine != "down" {
		t.Errorf("silent %v", got)
	}
}

// An error with a code is a server's answer only once a call to it has succeeded: rex may say so of a host it
// cannot reach, and no pane is gone for that.
func TestServersCodedError(t *testing.T) {
	t.Parallel()
	coded := &rex.ExitError{Code: 1, Stderr: []byte("gone (status=404 code=not_found)")}
	for name, up := range map[string]bool{"answers": true, "unreachable": false} {
		c := rex.Client{Run: func(_ context.Context, args ...string) ([]byte, error) {
			if up && slices.Contains(args, "session.list") {
				return []byte(`{"sessions":[]}`), nil
			}
			return nil, coded
		}}
		for _, first := range []bool{true, false} { // the pane is asked about first, or the machine
			s := NewServers(rex.Client{}, map[string]rex.Client{"m": c})
			if !first {
				s.Ask(t.Context())
			}
			for range 2 {
				_, err := s.On("m").Rex.PaneGet(t.Context(), "w1/p1")
				if gone := rex.Code(err) == rex.PaneNotFound; err == nil || gone != up || (len(s.Silent()) == 0) != up {
					t.Errorf("%s, the pane first %v: %v, silent %v", name, first, err, s.Silent())
				}
			}
		}
	}
}

// Listing the agents is bounded as a whole: a machine that answers each call just in time is silent.
func TestServersListingIsBounded(t *testing.T) {
	t.Parallel()
	calls := 0
	slow := rex.Client{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if calls++; calls == 1 {
			return []byte(`{"sessions":[{"session_id":"a"},{"session_id":"b"}]}`), nil
		}
		<-ctx.Done() // the whole's deadline, which is before this call's own
		return nil, ctx.Err()
	}}
	s := NewServers(rex.Client{}, map[string]rex.Client{"slow": slow})
	s.wait = 50 * time.Millisecond
	s.Ask(t.Context())
	if got := s.Silent(); len(got) != 1 || !errors.Is(got[0].Why(), ErrNotReachable) || calls != 2 {
		t.Errorf("silent %v, %d calls", got, calls)
	}
}
