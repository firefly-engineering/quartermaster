package tools

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// TaskDispatchInput is task_dispatch's input.
type TaskDispatchInput struct {
	Date        string `json:"date,omitempty" jsonschema:"the journal date that names the commit and a close date, YYYY-MM-DD; today (UTC) when absent; records are not dated, so it picks no record"`
	Ref         string `json:"ref,omitempty" jsonschema:"the issue or PR to start work on, owner/repo#N, a Linear <workspace>/<TEAM>-<N>, a Jira jira:<site>/<KEY>-<N> or a private task beadwork:owner/repo/<task>; its record is found by it; give it or item, not both"`
	Item        string `json:"item,omitempty" jsonschema:"the record to start work on, by id: a batch, which has no ref, or a record with one, dispatched as its ref; give it or ref, not both"`
	Mode        string `json:"mode,omitempty" jsonschema:"session (the default) prompts the project's session; fresh starts a new agent in the ref's or the batch's own workspace"`
	Instruction string `json:"instruction,omitempty" jsonschema:"added to the prompt, after the record's prompt or /implement <url>"`
	Unattended  bool   `json:"unattended,omitempty" jsonschema:"true when no person chose this dispatch, as for bosun's: a session send then reuses only an agent quartermaster started and nobody renamed, else starts one, and a triage record gets an agent of its own"`
}

// TaskDispatchOutput is task_dispatch's result.
type TaskDispatchOutput struct {
	Written
	Ref            string `json:"ref,omitempty" jsonschema:"the ref, owner/repo#N; absent for a batch"`
	Mode           string `json:"mode" jsonschema:"session or fresh"`
	Item           string `json:"item,omitempty" jsonschema:"the record dispatched, now IN_PROGRESS with its pane (and ws, fresh); absent when the ref has none (session only)"`
	To             string `json:"to" jsonschema:"the workspace label prompted"`
	Pane           string `json:"pane" jsonschema:"the pane prompted, recorded on the record when it has one"`
	Workspace      string `json:"workspace,omitempty" jsonschema:"fresh: the workspace, <workspace_root>/<owner>/<repo>/issue-<N>, <workspace_root>/<owner>/<repo>/<TEAM>-<N> (lowercase) for Linear and Jira, <workspace_root>/<owner>/<repo>/<task> (lowercase) for a private task, or <workspace_root>/<owner>/<repo>/<item-id> for a batch"`
	Reused         bool   `json:"reused,omitempty" jsonschema:"fresh: the workspace existed and was reused"`
	Closed         string `json:"closed,omitempty" jsonschema:"fresh: the tab of the record's previous worker, closed before this one started"`
	Model          string `json:"model,omitempty" jsonschema:"the model the agent runs, by its name in config; recorded on the record when it has one"`
	Harness        string `json:"harness,omitempty" jsonschema:"the harness it runs through, by its name in config"`
	HarnessVersion string `json:"harness_version,omitempty" jsonschema:"the version of the harness the agent started on; absent when unknown"`
	// Warnings are one line each: a quota ahead of pace used anyway, a session tab rename that failed, or a trunk that could not be fetched.
	Warnings []string `json:"warnings,omitempty" jsonschema:"one line each: a quota ahead of pace used anyway when no qualifying channel had headroom, a session tab rename that failed, or a trunk that could not be fetched from origin, so that the run started from it as last fetched"`
}

// taskDispatch starts work on a ref or a work item (spec §9.2) through package dispatch.
func (d Deps) taskDispatch(ctx context.Context, in TaskDispatchInput) (TaskDispatchOutput, error) {
	var ref note.Ref
	switch {
	case (in.Ref == "") == (in.Item == ""):
		return TaskDispatchOutput{}, errors.New("give ref or item, not both")
	case in.Item != "":
		if err := record.CheckID(in.Item); err != nil {
			return TaskDispatchOutput{}, fmt.Errorf("not a record id: %q", in.Item)
		}
	case in.Ref != "":
		var err error
		if ref, err = note.ParseRef(in.Ref, ""); err != nil {
			return TaskDispatchOutput{}, err
		}
	}
	if _, err := d.vault(); err != nil {
		return TaskDispatchOutput{}, err
	}
	date := in.Date
	if date == "" {
		date = d.today().Format(time.DateOnly)
	}
	dd := d.dispatcher()
	dd.Unattended = in.Unattended
	var res dispatch.Result
	var err error
	if in.Item != "" {
		res, err = dd.DispatchItem(ctx, date, in.Item, in.Mode, in.Instruction)
	} else {
		res, err = dd.Dispatch(ctx, date, ref, in.Mode, in.Instruction)
	}
	if err != nil {
		return TaskDispatchOutput{}, err
	}
	n := res.Note
	return TaskDispatchOutput{
		Written: Written{Path: res.Path, Changed: n.Changed, Committed: n.Committed, Skipped: n.Skipped},
		Ref:     res.Ref, Mode: res.Mode, Item: res.Item, To: res.To, Pane: res.Pane,
		Workspace: res.Workspace, Reused: res.Reused, Closed: res.Closed,
		Model: res.Model, Harness: res.Harness, HarnessVersion: res.HarnessVersion, Warnings: res.Warnings,
	}, nil
}
