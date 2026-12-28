package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// renewer is an environment whose renewals are kept, and fail by the run's name.
type renewer struct {
	environment.Environment
	fails map[string]error
	mu    sync.Mutex
	asked []string
}

func (r *renewer) Renew(_ context.Context, c environment.Checkout, harness string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, c.Repo+" "+c.Name+" "+harness)
	return r.fails[c.Name] == nil, r.fails[c.Name]
}

// The live runs of a playpen on another machine have their tokens renewed, by their harness, and no other
// run is asked for; one that fails holds back no other, but for those of a machine that is not reachable.
func TestRenew(t *testing.T) {
	t.Parallel()
	run := func(name, more string) string {
		return sessionStore(t, "ws: /work/o/r/"+name+"\nharness: glm\n"+more, "web")
	}
	const there = "pane: w1/p1\nmachine: shirka\npane_machine: shirka\nenvironment: +sandbox\n"
	d := sendDeps(t, map[string]string{
		"a": run("a", there), "b": run("b", there), "c": run("c", there),
		"bare":     run("bare", "pane: w1/p1\nmachine: shirka\npane_machine: shirka\nenvironment: +none\n"),
		"here":     run("here", "pane: w1/p1\n"),
		"reviewed": run("reviewed", "pane: w1/p1\nmachine: shirka\nenvironment: +sandbox\n"),
		"ended":    run("ended", "machine: shirka\nenvironment: +sandbox\n"),
	}, newFakeRex(t))
	d.Config.Machine = map[string]config.Machine{"shirka": {Rex: "shirka", WorkspaceRoot: "/work"}}
	playpen := &renewer{Environment: environmenttest.New(t), fails: map[string]error{"a": errors.New("no token")}}
	d.Environment = environment.Set{Default: environmenttest.New(t), Away: d.Config.Elsewhere,
		Elsewhere: map[string]environment.There{"shirka": {Host: environmenttest.New(t), Playpen: playpen}}}

	out, err := d.Renew(t.Context())
	if err != nil || !slices.Equal(out.Renewed, []string{"b", "c"}) || !slices.Equal(out.Failed, []Unrenewed{{"a", "shirka", "no token"}}) {
		t.Errorf("%+v, %v", out, err)
	}
	if want := []string{"o/r a glm", "o/r b glm", "o/r c glm"}; !slices.Equal(playpen.asked, want) {
		t.Errorf("asked for %q, want %q", playpen.asked, want)
	}

	playpen.asked, playpen.fails = nil, map[string]error{"a": fmt.Errorf("machine shirka: %w", machine.ErrNotReachable)}
	if out, err := d.Renew(t.Context()); err != nil || len(out.Renewed) != 0 || len(out.Failed) != 1 || len(playpen.asked) != 1 {
		t.Errorf("not reachable: %+v, %v, asked for %q", out, err, playpen.asked)
	}
}
