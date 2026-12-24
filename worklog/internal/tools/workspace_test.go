package tools

import (
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// workspace_open creates a project's workspace once, and starts nothing in it.
func TestWorkspaceOpen(t *testing.T) {
	t.Parallel()
	h := newFakeRex(t)
	h.workspaces()
	d := sendDeps(t, nil, h)
	checkout := t.TempDir()
	d.Config.Projects.Repos = map[string]config.Project{"acme/web": {Path: checkout}}
	for _, opened := range []bool{true, false} {
		out, err := d.workspaceOpen(t.Context(), WorkspaceOpenInput{Repo: "acme/web"})
		if err != nil || out != (WorkspaceOpenOutput{Workspace: "web", Opened: opened}) {
			t.Fatalf("%+v, %v, want opened %v", out, err, opened)
		}
	}
	if got := h.Writes(); got != "new web "+checkout+"\n" {
		t.Errorf("rex writes:\n%s", got)
	}
}

// A start that is given up on leaves no pane it opened, in a workspace that was there or one the
// send created, and closes none that was there before.
func TestSendGivenUpStartLeavesNoPane(t *testing.T) {
	t.Parallel()
	shell := rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1", Cwd: "/src/web"}
	for name, existing := range map[string]bool{"a new tab": true, "a new workspace": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newFakeRex(t)
			d := sendDeps(t, map[string]string{"session-store": sessionStore(t, "", "acme/web")}, h)
			want := []string{}
			if existing {
				h.panes(shell)
				want = []string{"p1"}
			} else {
				h.workspaces()
				d.Config.Projects.Repos = map[string]config.Project{"acme/web": {Path: t.TempDir()}}
			}
			h.fail("start", "")
			if _, err := d.promptSend(t.Context(), PromptSendInput{Item: "session-store"}); err == nil || !strings.Contains(err.Error(), "is closed") {
				t.Fatalf("err %v", err)
			}
			got := []string{}
			h.Edit(func(s *rextest.State) {
				for _, sess := range s.Sessions {
					for _, b := range sess.Blocks {
						got = append(got, b.ID)
					}
				}
			})
			if !slices.Equal(got, want) {
				t.Errorf("panes %q, want %q\n%s", got, want, h.Writes())
			}
		})
	}
}
