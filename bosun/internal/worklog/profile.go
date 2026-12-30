package worklog

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// Profile is what the developer chose that bosun works on (docs/bosun.md, "Profiles"). The zero
// value is none: every project ranks alike.
type Profile struct {
	Name     string   `json:"profile"`  // a profile's, vocab.ProfileNone or vocab.ProfileOff
	Projects []string `json:"projects"` // the profile's: owner/repo or <owner>/*
	Unknown  string   `json:"unknown"`  // the profile chosen that the worklog's config lacks, read as none
}

// Off reports whether bosun is to start nothing new.
func (p Profile) Off() bool { return p.Name == vocab.ProfileOff }

// InForce reports whether a profile is chosen.
func (p Profile) InForce() bool {
	return p.Name != "" && p.Name != vocab.ProfileNone && p.Name != vocab.ProfileOff
}

// Has reports whether project repo is in the profile in force. GitHub's names have no case.
func (p Profile) Has(repo string) bool {
	if !p.InForce() {
		return false
	}
	owner, _, _ := strings.Cut(repo, "/")
	for _, in := range p.Projects {
		if strings.EqualFold(in, repo) || strings.EqualFold(in, owner+"/*") {
			return true
		}
	}
	return false
}

// Profile reads the developer's choice from the vault's Projects.md, through `worklog note profile`.
func (c *Client) Profile(ctx context.Context) (Profile, error) {
	out, err := c.call(ctx, "profile", map[string]any{})
	if err != nil {
		return Profile{}, err
	}
	var p Profile
	if err := json.Unmarshal(out, &p); err != nil {
		return Profile{}, fmt.Errorf("worklog note profile: %w", err)
	}
	return p, nil
}
