package tools

import (
	"context"
	"fmt"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// WorkspaceOpenInput is workspace_open's input.
type WorkspaceOpenInput struct {
	Repo string `json:"repo" jsonschema:"the project, owner/repo"`
}

// WorkspaceOpenOutput is workspace_open's result.
type WorkspaceOpenOutput struct {
	Workspace string `json:"workspace" jsonschema:"the project's workspace label"`
	Opened    bool   `json:"opened" jsonschema:"true when the project had none and this call created it"`
}

// workspaceOpen opens the project's workspace as a send would (send.ProjectWorkspace).
func (d Deps) workspaceOpen(ctx context.Context, in WorkspaceOpenInput) (WorkspaceOpenOutput, error) {
	if !note.ValidRepo(in.Repo) {
		return WorkspaceOpenOutput{}, fmt.Errorf("not an owner/repo: %q", in.Repo)
	}
	ws, root, err := send.ProjectWorkspace(ctx, rex.New(d.Rex, d.Env), d.Config.Projects, in.Repo)
	if err != nil {
		return WorkspaceOpenOutput{}, err
	}
	return WorkspaceOpenOutput{Workspace: ws.Label, Opened: root != ""}, nil
}
