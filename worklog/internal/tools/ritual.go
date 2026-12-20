package tools

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/ritual"
)

// RitualsInput is rituals' input.
type RitualsInput struct {
	Date string `json:"date,omitempty" jsonschema:"the date that names the commit and a close date, YYYY-MM-DD; today (UTC) when absent; rituals are records, which are not dated"`
}

// RitualsOutput is rituals' result.
type RitualsOutput struct {
	Written
	Rituals []ritual.State `json:"rituals" jsonschema:"every configured ritual, in config order, with whether its check says it is due; empty when none is configured"`
	// Tiers is kept until bosun reads Models and TierMinimum instead (ADR 0024).
	Tiers map[string]string `json:"tiers" jsonschema:"deprecated, see models and tier_minimum: a tier, or default, to the harness of the first channel of its minimum model; how a caller maps a harness: ritual's scope to the tiers it covers"`
	// Models are the models weakest first, with the quota each channel draws on, so a caller can
	// tell which quotas a tier reaches (ADR 0024).
	Models      []ModelView       `json:"models" jsonschema:"the models, weakest first: the order is each one's rank; each with its channels in config order, a channel being a harness and the quota it draws on"`
	TierMinimum map[string]string `json:"tier_minimum" jsonschema:"the [tier_minimum] table: a tier, or default, to the weakest model that may run it; any model ranked at or above it qualifies, and a tier it does not list uses default"`
	// Harnesses is each harness's kind and account, which bosun paces the quota of (ADR 0020).
	Harnesses map[string]HarnessAccount `json:"harnesses" jsonschema:"each harness's kind and account (its kind when it names none), by the harness's name; how a caller maps a harness to the account it draws on"`
}

// HarnessAccount is the login a harness draws on.
type HarnessAccount struct {
	Kind    string `json:"kind"`
	Account string `json:"account"`
}

// ModelView is one model of the config with its channels.
type ModelView struct {
	Name     string        `json:"name"`
	Channels []ChannelView `json:"channels"`
}

// ChannelView is one way to run a model.
type ChannelView struct {
	Harness string    `json:"harness" jsonschema:"the harness's name, a key of harnesses"`
	Quota   QuotaView `json:"quota" jsonschema:"the quota the channel draws on"`
}

// QuotaView is an account's pool of usage windows.
type QuotaView struct {
	Account string `json:"account"`
	Pool    string `json:"pool,omitempty" jsonschema:"an antigravity account's pool; absent for all of the account's usage"`
}

// rituals runs every ritual's check and keeps a record of kind ritual for each to match (ADR 0019, ADR 0021).
// With no ritual configured it writes nothing, and needs no note.
func (d Deps) rituals(ctx context.Context, in RitualsInput) (RitualsOutput, error) {
	states, w, err := d.checkRituals(ctx, in.Date, "rituals", d.Config.Rituals)
	hs := make(map[string]HarnessAccount, len(d.Config.Harness))
	for name, h := range d.Config.Harness {
		hs[name] = HarnessAccount{Kind: h.Kind, Account: h.AccountName()}
	}
	models := make([]ModelView, len(d.Config.Models))
	for i, m := range d.Config.Models {
		models[i] = ModelView{Name: m.Name, Channels: make([]ChannelView, len(m.Channels))}
		for j, ch := range m.Channels {
			q := ch.Quota(d.Config.Harness[ch.Harness])
			models[i].Channels[j] = ChannelView{Harness: ch.Harness, Quota: QuotaView{Account: q.Account, Pool: q.Pool}}
		}
	}
	tiers := make(map[string]string, len(d.Config.TierMinimum))
	for tier := range d.Config.TierMinimum {
		if c, ok := (channel.Resolver{Config: d.Config}).Nominal(tier); ok {
			tiers[tier] = c.HarnessName
		}
	}
	return RitualsOutput{Written: w, Rituals: states, Tiers: tiers, Models: models,
		TierMinimum: maps.Clone(d.Config.TierMinimum), Harnesses: hs}, err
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

// RitualOpened is a ritual's action started in a rex tab.
type RitualOpened struct {
	Name string
	Pane string // the tab's pane; "" when rex's answer named none
}

func (o RitualOpened) String() string {
	if o.Pane == "" {
		return "opened a tab for ritual " + o.Name
	}
	return "opened a tab for ritual " + o.Name + " (" + o.Pane + ")"
}

// ritualByName is the configured ritual called name.
func (d Deps) ritualByName(name string) (config.Ritual, error) {
	i := slices.IndexFunc(d.Config.Rituals, func(r config.Ritual) bool { return r.Name == name })
	if i < 0 {
		return config.Ritual{}, fmt.Errorf("no ritual %q: the configured ones are %s", name, ritualNames(d.Config.Rituals))
	}
	return d.Config.Rituals[i], nil
}

// RitualOpen is `worklog ritual <name>`, which a ritual item's ▶ button runs on the developer's
// click: it opens one tab in rex's current session, labelled `ritual <name>`, running
// `worklog ritual --run <name>`, which runs the action and then the check (RitualExec). The
// action is not run here, so this call returns as soon as the tab is open, and nothing waits on
// the developer. A sentence action has no argv to run and is an error. date, "" for today (UTC),
// names the commit and the close date of the check's update.
func (d Deps) RitualOpen(ctx context.Context, date, name string) (RitualOpened, error) {
	r, err := d.ritualByName(name)
	if err != nil {
		return RitualOpened{}, err
	}
	if len(r.Action.Argv) == 0 {
		return RitualOpened{}, fmt.Errorf("ritual %q: its action is a sentence, which only you can do: %s", name, strings.TrimSpace(r.Action.Text))
	}
	if d.Exe == "" {
		return RitualOpened{}, errors.New("ritual: cannot find this worklog executable to run in the tab")
	}
	argv := []string{d.Exe, "ritual", "--run"}
	if date != "" {
		argv = append(argv, "--date", date)
	}
	argv = append(argv, name)
	pane, err := rex.New(d.Rex, d.Env).TabRun(ctx, d.Home, "ritual "+name, argv)
	if err != nil {
		return RitualOpened{}, fmt.Errorf("ritual %s: %w", name, err)
	}
	return RitualOpened{Name: name, Pane: pane}, nil
}

// RitualRan is a ritual's action run and its check after it.
type RitualRan struct {
	State     ritual.State
	ActionErr error // how the action ended, nil for exit 0; the check decides all the same
}

// RitualExec is `worklog ritual --run <name>`, the program of a ritual's tab: it runs the action
// through Act, then the ritual's check (RitualCheck), which moves the item to DONE when it passes.
// The action's own failure does not stop the check: the check says whether the ritual is done.
func (d Deps) RitualExec(ctx context.Context, date, name string) (RitualRan, error) {
	r, err := d.ritualByName(name)
	if err != nil {
		return RitualRan{}, err
	}
	if len(r.Action.Argv) == 0 {
		return RitualRan{}, fmt.Errorf("ritual %q: its action is a sentence, with nothing to run", name)
	}
	if d.Act == nil {
		return RitualRan{}, errors.New("ritual: no way to run an action")
	}
	ran := RitualRan{ActionErr: d.Act(ctx, r.Action.Argv)}
	ran.State, err = d.RitualCheck(ctx, date, name)
	return ran, err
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

// checkRituals checks rs before it takes the vault's lock, then writes their records in one
// mutation.
func (d Deps) checkRituals(ctx context.Context, date, tool string, rs []config.Ritual) ([]ritual.State, Written, error) {
	states := []ritual.State{}
	if len(rs) == 0 {
		return states, Written{}, nil
	}
	vault, err := d.vault()
	if err != nil {
		return nil, Written{}, err
	}
	date, err = d.dayOf(date)
	if err != nil {
		return nil, Written{}, err
	}
	runURL, err := d.ritualRunURL(vault, date)
	if err != nil {
		return nil, Written{}, err
	}
	states = ritual.CheckAll(ctx, d.Ritual, rs)
	res, err := d.records().Mutate(ctx, date, tool, func(tx *record.Tx) (string, error) {
		changes, err := ritual.Apply(tx, date, rs, states, runURL)
		return ritualHeadline(changes), err
	})
	w := recordWritten(filepath.Join(vault, record.Dir), res)
	return states, Written(w), err
}

// ritualHeadline sums up a write of rituals for its commit message.
func ritualHeadline(changes []string) string {
	if len(changes) == 0 {
		return "no ritual to change"
	}
	return strings.Join(changes, ", ")
}
