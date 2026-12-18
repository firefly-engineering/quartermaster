package tools

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/ritual"
)

// RitualsInput is rituals' input.
type RitualsInput struct {
	Date string `json:"date,omitempty" jsonschema:"the note's date, YYYY-MM-DD; today (UTC) when absent"`
}

// RitualsOutput is rituals' result.
type RitualsOutput struct {
	Written
	Rituals []ritual.State    `json:"rituals" jsonschema:"every configured ritual, in config order, with whether its check says it is due; empty when none is configured"`
	Tiers   map[string]string `json:"tiers" jsonschema:"the [tiers] table: a tier, or default, to the harness it routes to; how a caller maps a harness: ritual's scope to the tiers it covers"`
}

// rituals runs every ritual's check and keeps the note's *Rituals* section to match (ADR 0019).
// With no ritual configured it writes nothing, and needs no note.
func (d Deps) rituals(ctx context.Context, in RitualsInput) (RitualsOutput, error) {
	states, w, err := d.checkRituals(ctx, in.Date, "rituals", d.Config.Rituals)
	return RitualsOutput{Written: w, Rituals: states, Tiers: maps.Clone(d.Config.Tiers)}, err
}

// RitualCheck runs the check of the one ritual called name and updates its item in the note of
// date, today (UTC) when "": the call `worklog ritual <name>` makes once the developer has run
// the action. Its state is returned.
func (d Deps) RitualCheck(ctx context.Context, date, name string) (ritual.State, error) {
	i := slices.IndexFunc(d.Config.Rituals, func(r config.Ritual) bool { return r.Name == name })
	if i < 0 {
		return ritual.State{}, fmt.Errorf("no ritual %q: the configured ones are %s", name, ritualNames(d.Config.Rituals))
	}
	states, _, err := d.checkRituals(ctx, date, "ritual", d.Config.Rituals[i:i+1])
	if err != nil {
		return ritual.State{}, err
	}
	return states[0], nil
}

func ritualNames(rs []config.Ritual) string {
	names := make([]string, len(rs))
	for i, r := range rs {
		names[i] = r.Name
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// checkRituals checks rs before it takes the note's lock, then writes their states in one write.
func (d Deps) checkRituals(ctx context.Context, date, tool string, rs []config.Ritual) ([]ritual.State, Written, error) {
	states := []ritual.State{}
	if len(rs) == 0 {
		return states, Written{}, nil
	}
	states = ritual.CheckAll(ctx, d.Ritual, rs)
	_, w, err := d.write(ctx, date, tool, func(_ *note.Note, src []byte, r note.Renderer) ([]byte, string, error) {
		out, changes, err := ritual.Apply(src, r, rs, states)
		return out, ritualHeadline(changes), err
	})
	return states, w, err
}

// ritualHeadline sums up a write of rituals for its commit message.
func ritualHeadline(changes []string) string {
	if len(changes) == 0 {
		return "no ritual to change"
	}
	return strings.Join(changes, ", ")
}
