package viewmodel

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// ProfileID is what the actions of the profile's row name in place of a record: no record's id has a
// space.
const ProfileID = "bosun's profile"

// Profile is what the developer chose that bosun works on, and what else they may choose.
type Profile struct {
	InForce string   // one of Choices; "" when Unread
	Unread  bool     // Projects.md could not be read for it, so bosun's tick stops
	Unknown string   // the profile chosen that the config lacks, read as none; "" when it has it
	Choices []string // the config's profiles, sorted, then none and off
}

// ProfileOf is the profile in force when chosen is what Projects.md names, "" for nothing.
func ProfileOf(cfg config.Config, chosen string) Profile {
	p := Profile{InForce: chosen, Choices: append(slices.Sorted(maps.Keys(cfg.Profile)), vocab.ProfileNone, vocab.ProfileOff)}
	if !slices.Contains(p.Choices, chosen) {
		p.InForce, p.Unknown = vocab.ProfileNone, chosen
	}
	return p
}

// unreadProfile is the profile when Projects.md could not be read for it.
func unreadProfile(cfg config.Config) Profile {
	return Profile{Unread: true, Choices: ProfileOf(cfg, "").Choices}
}

// Off reports whether bosun starts nothing new.
func (p Profile) Off() bool { return p.InForce == vocab.ProfileOff }

// String is the choice in force and what it does.
func (p Profile) String() string {
	switch {
	case p.Unread:
		return "not readable in Projects.md, which stops bosun's ticks"
	case p.Unknown != "":
		return fmt.Sprintf("%s, every project alike: the config has no profile %q", p.InForce, p.Unknown)
	case p.Off():
		return p.InForce + ", bosun starts nothing new"
	case p.InForce == vocab.ProfileNone:
		return p.InForce + ", every project alike"
	}
	return p.InForce + ", its projects go first"
}

// Row is the profile as a row that offers each choice, for a surface that asks with a row's actions. It
// is in no section.
func (p Profile) Row() Row {
	r := Row{ID: ProfileID, Title: "what bosun works on", Summary: "In force: " + p.String()}
	for _, c := range p.Choices {
		r.Actions = append(r.Actions, Action{Verb: VerbProfile, ID: ProfileID, Label: c})
	}
	return r
}

// profileItem starts what `worklog send` is handed to choose a profile, for a link that can run nothing
// else: no record's id has a `_` (note.ValidID).
const profileItem = "profile_"

// ProfileItem is what `worklog send` is handed to make choice.
func ProfileItem(choice string) string { return profileItem + choice }

// CutProfile is the choice that item makes, ok false when it is a record's.
func CutProfile(item string) (choice string, ok bool) {
	return strings.CutPrefix(item, profileItem)
}
