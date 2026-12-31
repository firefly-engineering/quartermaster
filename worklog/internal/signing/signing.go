// Package signing tells a signing agent that refused or could not be reached from any other
// signing failure, by jj's and ssh-keygen's wording when a commit's signature fails, kept here
// alone; it also provides the one retry of a lost connection (spec §9.2).
package signing

import (
	"context"
	"strings"
	"time"
)

// RetryWait is how long Retry waits before its second try.
const RetryWait = time.Second

// The texts below are jj's and ssh-keygen's wording, not ours: a release of either that words
// them otherwise makes an agent's failure read as any other signing failure.
const (
	// signingError is jj's cause line for a signature that failed. Without it the other texts
	// are not about a commit's signature: a fetch over ssh prints them too.
	signingError = "Signing error"
	// refused is ssh-keygen's when the agent holds the key and says no.
	refused = "agent refused operation"
)

// lost are ssh-keygen's when the agent cannot be reached part way.
var lost = []string{"communication with agent failed", "Broken pipe"}

// Unavailable reports whether msg, a failed command's error, says a commit was not signed
// because the agent refused or could not be reached.
func Unavailable(msg string) bool { return Line(msg) != "" }

// Lost reports whether msg says the connection to the agent failed, which a second try may mend.
func Lost(msg string) bool { return line(msg, lost...) != "" }

// Line is the agent's own line of msg, "" when msg is no failure of the agent's.
func Line(msg string) string { return line(msg, append([]string{refused}, lost...)...) }

// Reason is Line in plain words, for the developer; "" when msg is no failure of the agent's.
func Reason(msg string) string {
	switch {
	case !Unavailable(msg):
		return ""
	case Lost(msg):
		return "the signing agent could not be reached"
	}
	return "the signing agent refused to sign"
}

func line(msg string, texts ...string) string {
	if !strings.Contains(msg, signingError) {
		return ""
	}
	for l := range strings.Lines(msg) {
		for _, t := range texts {
			if strings.Contains(l, t) {
				return strings.TrimSpace(l)
			}
		}
	}
	return ""
}

// Retry runs run, and once more after RetryWait when it failed on a lost connection to the
// agent. A refusal is not tried again. run must be safe to repeat after such a failure.
func Retry(ctx context.Context, run func() error) error {
	err := run()
	if err == nil || !Lost(err.Error()) {
		return err
	}
	select {
	case <-ctx.Done():
		return err
	case <-time.After(RetryWait):
	}
	return run()
}
