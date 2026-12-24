package publish

import (
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// A follow-up is an issue a sandboxed worker found beside its ticket (spec §9.2). Its text is as
// hostile as a PR's, and closes no issue at all.

// maxIssueTitle is GitHub's limit on an issue's title, in runes.
const maxIssueTitle = 256

// FollowupTitle is a follow-up's title as filed: mentions and closing keywords neutralised, raw
// HTML escaped.
func FollowupTitle(s string) string {
	out, _ := neutralise(s, Refs{})
	if r := []rune(out); len(r) > maxIssueTitle {
		out = string(r[:maxIssueTitle])
	}
	return out
}

// FollowupMarker is the hidden line that tells the issue of the i-th follow-up of the report
// hashed hash, from 1.
func FollowupMarker(hash string, i int) string {
	return "<!-- quartermaster-followup " + hash + "/" + strconv.Itoa(i) + " -->"
}

// FollowupBody is a follow-up's issue: a first line naming the run's record id and its ticket,
// the hidden marker, the repository the worker meant when the issue is filed elsewhere (meant,
// a checked owner/repo), and the worker's body under the publisher's text rules. A private
// task's run names neither: the issue may be public.
func FollowupBody(body, id string, ticket tracker.Ref, marker, meant string) string {
	var b strings.Builder
	b.WriteString("*A sandboxed agent suggested this follow-up")
	if !ticket.Beadwork() {
		if ticket != (tracker.Ref{}) {
			b.WriteString(" while working on [" + ticket.String() + "](" + ticket.URL() + ")")
		}
		if id != "" {
			b.WriteString(" (worklog record " + id + ")")
		}
	}
	b.WriteString(".*\n" + marker + "\n\n")
	if meant != "" {
		b.WriteString("The worker meant this for `" + meant + "`.\n\n")
	}
	text, _ := neutralise(body, Refs{})
	b.WriteString(strings.TrimRight(text, "\n"))
	b.WriteString("\n")
	return b.String()
}

// Followup is one follow-up as a PR's body lists it: its issue's URL, or its title as filed
// (FollowupTitle) when it has none.
type Followup struct {
	Title, URL string
}

const (
	followupsStart = "<!-- quartermaster-followups -->"
	followupsEnd   = "<!-- /quartermaster-followups -->"
)

// WithFollowups is a PR's body with its "Follow-ups" section listing list, in place of the one it
// has, at its end when it has none. An empty list leaves body as it is.
func WithFollowups(body string, list []Followup) string {
	if len(list) == 0 {
		return body
	}
	var b strings.Builder
	b.WriteString(followupsStart + "\n## Follow-ups\n\n")
	for _, f := range list {
		if f.URL != "" {
			b.WriteString("- " + f.URL + "\n")
		} else {
			b.WriteString("- " + f.Title + " (not filed)\n")
		}
	}
	b.WriteString(followupsEnd)
	if start := strings.LastIndex(body, followupsStart); start >= 0 {
		if n := strings.Index(body[start:], followupsEnd); n >= 0 {
			return body[:start] + b.String() + body[start+n+len(followupsEnd):]
		}
	}
	return strings.TrimRight(body, "\r\n") + "\n\n" + b.String() + "\n"
}
