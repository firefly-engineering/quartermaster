package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/skills"
)

// DefaultSoloLabel is the built-in `[dispatch] solo_label`: an issue carrying it is never a
// batch's member (ADR 0023).
const DefaultSoloLabel = "no-batch"

// Dispatch is a project's dispatch policy (ADR 0015 step 3): the one table that opts a project
// into having new work picked for it. A project with no [projects."o/r".dispatch] table is
// never picked from. Max has no default; Tier is optional: a tier belongs to a task, so a project's is
// only a fallback stamp, and without it the worklog routes the item through its default tier.
type Dispatch struct {
	Tier   string `toml:"tier"`   // a fallback tier for the project's items, from the worklog skill's table; optional
	Weight int    `toml:"weight"` // orders projects at a tie, higher first; 0 when unset
	Max    int    `toml:"max"`    // the most agents this project runs at once; required
	// Batch reports whether related ready issues of this project form a batch (ADR 0023);
	// nil (the default) is true, false turns batches off for every issue of the project.
	Batch *bool `toml:"batch"`
}

// Batches reports whether related ready issues of this project may form a batch (ADR 0023).
func (d *Dispatch) Batches() bool {
	return d == nil || d.Batch == nil || *d.Batch
}

// validate reports why d is not a dispatch policy.
func (d Dispatch) validate() error {
	var errs []error
	tiers, err := skills.Tiers()
	switch {
	case err != nil:
		errs = append(errs, err)
	case d.Tier != "" && !slices.Contains(tiers, d.Tier):
		errs = append(errs, fmt.Errorf("tier %q: not a tier; want one of %s", d.Tier, strings.Join(tiers, ", ")))
	}
	if d.Max < 1 {
		errs = append(errs, errors.New("max: required, 1 or more"))
	}
	return errors.Join(errs...)
}

// Limits is the top-level [dispatch] table: what holds across every project.
type Limits struct {
	Max int `toml:"max"` // the most agents running at once in all, required once a project opts in
	// MaxInReview holds the picks while this many human-gated IN_REVIEW items wait; nil is no limit.
	MaxInReview *int `toml:"max_in_review"`
	// BatchMax caps a batch's members (ADR 0023); nil is no cap, otherwise 2 or more.
	BatchMax *int `toml:"batch_max"`
	// SoloLabel is the label that takes an issue out of every group so it is never a batch's
	// member (ADR 0023): nil is DefaultSoloLabel, "" is none.
	SoloLabel *string `toml:"solo_label"`
	// StaleAfter is how long a ready issue is skipped for the same unexpected reason before bosun
	// raises an event, a Go duration; empty turns the check off.
	StaleAfter string `toml:"stale_after"`
}

// Solo is SoloLabel of a validated table: DefaultSoloLabel when unset (or nil), "" when turned off.
func (l *Limits) Solo() string {
	if l == nil || l.SoloLabel == nil {
		return DefaultSoloLabel
	}
	return *l.SoloLabel
}

// plainLabel reports whether l can name a label: trimmed, without a comma or control
// character, and no triage state label.
func plainLabel(l string) bool {
	return strings.TrimSpace(l) == l && !strings.ContainsFunc(l, unicode.IsControl) && !strings.Contains(l, ",") &&
		!slices.ContainsFunc(tracker.StateLabels, func(s string) bool { return strings.EqualFold(s, l) })
}

// Stale is StaleAfter of a validated table, 0 for a nil one or with the check off.
func (l *Limits) Stale() time.Duration {
	if l == nil {
		return 0
	}
	d, _ := time.ParseDuration(l.StaleAfter)
	return d
}

// LinearWorkspace is one Linear workspace bosun reaches, as the worklog's [linear.<workspace>]
// does: the command that prints its personal API key, as an argv (ADR 0013). bosun runs it at
// most once, when a Linear call first needs the key; the key is never written in config.
type LinearWorkspace struct {
	APIKeyCommand []string `toml:"api_key_command"`
}

// validate reports why l is not a workspace.
func (l LinearWorkspace) validate() error {
	if len(l.APIKeyCommand) == 0 || l.APIKeyCommand[0] == "" {
		return errors.New("api_key_command is not set: name the command that prints the workspace's API key")
	}
	return nil
}
