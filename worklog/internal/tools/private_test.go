package tools

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// recordingBW is a fake bw: it logs each call's directory and arguments, prints id for create,
// answers show with the task bw-c3d4, and fails sync when syncErr is set.
type recordingBW struct {
	mu      sync.Mutex
	calls   [][]string
	dirs    []string
	syncErr error
}

func (f *recordingBW) run(_ context.Context, dir string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, args)
	f.dirs = append(f.dirs, dir)
	switch args[0] {
	case "create":
		return []byte("bw-c3d4\n"), nil
	case "show":
		if args[1] != "bw-c3d4" {
			return nil, errors.New(`no issue found matching "` + args[1] + `"`)
		}
		return []byte(`{"id":"bw-c3d4","title":"T","status":"open"}`), nil
	case "sync":
		return nil, f.syncErr
	}
	return nil, nil
}

func privateDeps(f *recordingBW) Deps {
	d := Deps{Config: config.Config{Projects: config.Projects{Repos: map[string]config.Project{
		"acme/web": {Private: &private.Config{Remote: "private"}}}}}}
	d.Beadwork = tracker.NewSyncedBeadwork(tracker.NewBeadwork(f.run, func(p string) (string, error) { return "/co/" + p, nil }))
	return d
}

// run calls private_task through the CLI verb, as `worklog note private_task` does.
func runPrivate(d Deps, in string) (string, error) {
	var out bytes.Buffer
	err := RunVerb(context.Background(), All(d), "private_task", []byte(in), &out)
	return out.String(), err
}

func TestPrivateTaskCreate(t *testing.T) {
	t.Parallel()
	f := &recordingBW{}
	out, err := runPrivate(privateDeps(f), `{"action":"create","project":"acme/web","title":"T","description":"D","type":"bug","priority":1,"labels":["x"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"ref": "beadwork:acme/web/bw-c3d4"`) || !strings.Contains(out, `"created": true`) || strings.Contains(out, "warnings") {
		t.Errorf("out %s", out)
	}
	if got := f.calls[0]; got[0] != "create" || !slices.Contains(got, "needs-triage,x") || f.dirs[0] != "/co/acme/web" {
		t.Errorf("create ran as %v in %s", got, f.dirs[0])
	}
	if last := f.calls[len(f.calls)-1]; last[0] != "sync" {
		t.Errorf("last call %v, want sync", last)
	}
	ref, err := tracker.ParseRef("beadwork:acme/web/bw-c3d4", "")
	if err != nil || !ref.Beadwork() {
		t.Errorf("the link does not parse: %v", err)
	}
}

func TestPrivateTaskCreateWarnsOfFailedSync(t *testing.T) {
	t.Parallel()
	f := &recordingBW{syncErr: errors.New("offline")}
	out, err := runPrivate(privateDeps(f), `{"action":"create","project":"acme/web","title":"T"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"warnings"`) || !strings.Contains(out, "offline") || !strings.Contains(out, "bw-c3d4") {
		t.Errorf("out %s", out)
	}
}

func TestPrivateTaskComment(t *testing.T) {
	t.Parallel()
	f := &recordingBW{}
	out, err := runPrivate(privateDeps(f), `{"action":"comment","ref":"beadwork:acme/web/bw-c3d4","text":"hello"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "beadwork:acme/web/bw-c3d4") || strings.Contains(out, `"created": true`) {
		t.Errorf("out %s", out)
	}
	want := [][]string{{"show", "bw-c3d4", "--json"}, {"comment", "bw-c3d4", "hello"}, {"sync"}}
	if len(f.calls) != 3 || !slices.EqualFunc(f.calls, want, slices.Equal[[]string]) {
		t.Errorf("calls %v, want %v", f.calls, want)
	}
}

func TestPrivateTaskRefuses(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, in, want string }{
		{"no private tracker", `{"action":"create","project":"acme/api","title":"T"}`, `private = { remote = `},
		{"no private tracker, comment", `{"action":"comment","ref":"beadwork:acme/api/bw-c3d4","text":"x"}`, `private = { remote = `},
		{"unknown id", `{"action":"comment","ref":"beadwork:acme/web/bw-zzzz","text":"x"}`, "bw-zzzz"},
		{"github ref", `{"action":"comment","ref":"acme/web#1","text":"x"}`, "beadwork:owner/repo/<task>"},
		{"action", `{"action":"close"}`, "create or comment"},
		{"bad project", `{"action":"create","project":"web","title":"T"}`, "owner/repo"},
		{"priority", `{"action":"create","project":"acme/web","title":"T","priority":7}`, "priority"},
		{"flag-like text", `{"action":"comment","ref":"beadwork:acme/web/bw-c3d4","text":"--json"}`, "flag"},
		{"mixed", `{"action":"comment","ref":"beadwork:acme/web/bw-c3d4","text":"x","title":"t"}`, "only ref and text"},
		{"unknown field", `{"action":"create","nope":1}`, "nope"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := &recordingBW{}
			_, err := runPrivate(privateDeps(f), c.in)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err %v, want %q", err, c.want)
			}
			for _, call := range f.calls {
				if call[0] == "create" || call[0] == "comment" {
					t.Errorf("a refused call wrote: %v", call)
				}
			}
		})
	}
}

func TestPrivateTaskWithoutBeadwork(t *testing.T) {
	t.Parallel()
	if _, err := runPrivate(Deps{}, `{"action":"create","project":"acme/web","title":"T"}`); err == nil || !strings.Contains(err.Error(), "private = { remote") {
		t.Errorf("err %v", err)
	}
}
