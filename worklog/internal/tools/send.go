package tools

import (
	"context"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// PromptSendInput is prompt_send's input.
type PromptSendInput struct {
	Date string `json:"date,omitempty" jsonschema:"the journal date that names the commit, YYYY-MM-DD; today (UTC) when absent; the record is found by its id, whatever the date"`
	Item string `json:"item" jsonschema:"the id of the record whose prompt block to send"`
}

// PromptSendOutput is prompt_send's result.
type PromptSendOutput struct {
	Written
	Item string `json:"item" jsonschema:"the record sent"`
	To   string `json:"to" jsonschema:"the workspace label prompted"`
	Pane string `json:"pane" jsonschema:"the pane prompted, recorded on the record"`
	// Model and Harness are the channel the agent runs on, recorded on the record with the pane.
	Model    string   `json:"model,omitempty" jsonschema:"the model the agent runs, by its name in config; recorded on the record with the pane"`
	Harness  string   `json:"harness,omitempty" jsonschema:"the harness it runs through, by its name in config"`
	Warnings []string `json:"warnings,omitempty" jsonschema:"one line each: the quota that is ahead of pace and why, when no channel that may run the work had headroom and the send went ahead anyway"`
}

// promptSend sends a record's prompt block to its session, as `worklog send` does
// (spec §9.1), through package send and its validation. It records the prompted pane on the
// record and leaves its state: the skill records the send.
func (d Deps) promptSend(ctx context.Context, in PromptSendInput) (PromptSendOutput, error) {
	vault, err := d.vault()
	if err != nil {
		return PromptSendOutput{}, err
	}
	date := in.Date
	if date == "" {
		date = d.today().Format(time.DateOnly)
	}
	sent, err := send.Sender{Config: d.Config, Meter: d.Meter, Engine: d.engine(), Rex: d.Rex, Env: d.Env}.Send(ctx, vault, date, in.Item)
	if err != nil {
		return PromptSendOutput{}, err
	}
	n := sent.Note
	return PromptSendOutput{
		Written: Written{Path: sent.Path, Changed: n.Changed, Committed: n.Committed, Skipped: n.Skipped},
		Item:    sent.ID, To: sent.To, Pane: sent.Pane, Model: sent.Model, Harness: sent.Harness, Warnings: sent.Warnings,
	}, nil
}
