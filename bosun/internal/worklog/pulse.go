package worklog

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// Pulse is what bosun tells the worklog for the dashboard's pulse block (ADR 0022): what only
// bosun knows. The worklog counts the rest from its records.
type Pulse struct {
	Cap     int      `json:"cap,omitempty"` // [dispatch] max, 0 when none is set
	Budgets []Budget `json:"budgets,omitempty"`
}

// Budget is one account's budget, as `worklog note pulse` takes it.
type Budget struct {
	Account string    `json:"account"`
	Pool    string    `json:"pool,omitempty"`
	Unknown string    `json:"unknown,omitempty"` // why its usage could not be read
	Over    bool      `json:"over,omitempty"`    // ahead of pace
	Failed  string    `json:"failed,omitempty"`  // why Windows are of a kept reading
	Taken   time.Time `json:"taken,omitzero"`    // when a kept reading was taken; zero for a live reading
	Windows []Window  `json:"windows,omitempty"`
}

// Window is one window of a budget: its use against its elapsed time.
type Window struct {
	Name    string    `json:"name"`
	Used    float64   `json:"used"`
	Elapsed float64   `json:"elapsed"`
	Reset   time.Time `json:"reset,omitzero"`
}

// PulseResult is what the worklog did with the block.
type PulseResult struct {
	Verdict   string `json:"verdict"`
	Result    string `json:"result"` // written, unchanged, kept or off
	Committed bool   `json:"committed"`
	NotKept   string `json:"budgets_not_kept"` // why `worklog dash` goes on showing the previous budgets
}

// Pulse has the worklog bring the pulse up to date on the surfaces its config turns on (`pulse`): the
// block of Obsidian's page is written, unchanged (nothing committed), kept (the page has no markers) or
// off (Obsidian's surface is).
func (c *Client) Pulse(ctx context.Context, p Pulse) (PulseResult, error) {
	out, err := c.call(ctx, "pulse", p)
	if err != nil {
		return PulseResult{}, err
	}
	var r PulseResult
	if err := json.Unmarshal(out, &r); err != nil {
		return PulseResult{}, fmt.Errorf("worklog note pulse: %w", err)
	}
	return r, nil
}
