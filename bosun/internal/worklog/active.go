package worklog

import (
	"context"
	"encoding/json"
	"fmt"
)

// Active reads which projects the developer switched off in the vault's Projects.md, through
// `worklog note active` (ADR 0022), and tells the worklog the projects bosun knows of, so one
// it lacks is added there, ticked. The inactive projects are returned sorted; the worklog, not
// bosun, reads and writes the vault.
func (c *Client) Active(ctx context.Context, known []string) (inactive []string, err error) {
	if known == nil {
		known = []string{}
	}
	out, err := c.call(ctx, "active", map[string]any{"known": known})
	if err != nil {
		return nil, err
	}
	var v struct {
		Inactive []string `json:"inactive"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("worklog note active: %w", err)
	}
	return v.Inactive, nil
}
