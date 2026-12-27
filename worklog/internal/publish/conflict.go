package publish

import (
	"fmt"
	"strings"
)

// Conflict is a commit of a run's line that would be conflicted once the line is moved onto trunk's
// head.
type Conflict struct {
	Commit string // the worker's
	// Files are the slash-separated paths that conflict from this commit on: one that conflicts in a
	// commit below it already is that one's.
	Files []string
}

// maxConflictFiles is how many files ConflictText names.
const maxConflictFiles = 100

// ConflictText is what RefusalFile says of a run sent back to be rebased onto head, the head of
// origin's trunk: the files that conflict, by the commit they first do in, bottom of the line first.
// The files' names are the worker's or trunk's, and are quoted.
func ConflictText(trunk, head string, conflicts []Conflict) string {
	var b strings.Builder
	fmt.Fprintf(&b, "These commits conflict with %s of origin, whose head is %s. The files that conflict, by the lowest commit they do in:\n", trunk, head)
	left, more := maxConflictFiles, 0
	for _, c := range conflicts {
		fmt.Fprintf(&b, "\n%s\n", c.Commit)
		n := min(left, len(c.Files))
		for _, f := range c.Files[:n] {
			fmt.Fprintf(&b, "- %q\n", f)
		}
		left, more = left-n, more+len(c.Files)-n
	}
	if more > 0 {
		fmt.Fprintf(&b, "\n%d more files conflict, not named here.\n", more)
	}
	return b.String()
}
