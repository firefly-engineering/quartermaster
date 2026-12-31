package vocab

import (
	"slices"
	"time"
)

// The waits between two tries of what fails that a config with no [backoff] has.
const (
	DefaultRetryBase = 5 * time.Minute
	DefaultRetryMax  = 2 * time.Hour
)

// Tend is what bosun gives `worklog environment tend` (ADR 0035).
type Tend struct {
	// Demand is what work waits for this tick: it goes first, whatever the free space.
	Demand []Unprepared `json:"demand,omitempty"`
	// Projects are those bosun works on, prepared ahead beside those the worklog's config lists, and Off
	// those switched off, for which nothing is prepared ahead.
	Projects []string `json:"projects,omitempty"`
	Off      []string `json:"off,omitempty"`
	// RetryBase and RetryMax space out the tries of what fails, as bosun's [backoff]: twice the base after the
	// first failure, then twice as long after each, up to the most. In nanoseconds; 0 is bosun's default.
	RetryBase time.Duration `json:"retry_base,omitempty"`
	RetryMax  time.Duration `json:"retry_max,omitempty"`
}

// Tended is what it answers.
type Tended struct {
	Off    bool    `json:"off,omitempty"`    // [prepare] auto is false: nothing was looked at
	Images []Image `json:"images,omitempty"` // what is not ready, or is being prepared
	// Ready is what was looked at and is prepared.
	Ready []Unprepared `json:"ready,omitempty"`
	// Unknown is what could not be looked at, so that nothing is known of its state. One with no Repo is all of
	// its environment or machine.
	Unknown []Unprepared `json:"unknown,omitempty"`
	// Disk is why something is not prepared ahead for want of free space, "" when nothing is held back for it.
	Disk     string   `json:"disk,omitempty"`
	Removed  []string `json:"removed,omitempty"`  // one line for each image removed
	Warnings []string `json:"warnings,omitempty"` // one line for each thing that could not be looked at or removed
}

// IsUnknown reports whether Unknown covers u.
func (t Tended) IsUnknown(u Unprepared) bool {
	whole := u
	whole.Repo = ""
	return slices.Contains(t.Unknown, u) || slices.Contains(t.Unknown, whole)
}

// ImageState is how the preparation of an Image stands.
type ImageState string

const (
	ImageStarted ImageState = "started" // by this very call
	ImageRunning ImageState = "running"
	ImageFailed  ImageState = "failed" // not tried again before Image.Retry
	ImageQueued  ImageState = "queued" // Image.Behind goes first
	ImageHeld    ImageState = "held"   // Tended.Disk says why
)

// Image is something that runs start from: a vm environment's base, a project's template, or a project's
// devshell on another machine.
type Image struct {
	Unprepared
	State  ImageState `json:"state"`
	Since  time.Time  `json:"since,omitzero"`   // the start of a preparation that runs
	Behind string     `json:"behind,omitempty"` // Unprepared.What of what goes first
	// Failed is why the last preparation failed, whatever State is: it stays until one succeeds, or until
	// another base or flake.lock makes another image of it. Retry is when it may be tried again.
	Failed string    `json:"failed,omitempty"`
	Retry  time.Time `json:"retry,omitzero"`
}
