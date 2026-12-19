package refresh

import (
	"net/url"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// The sent statuses a record of kind `send` goes through (spec §4.5): sentStatus reads them off
// the record. The names are the ones `Applied.Status` reports.
const (
	statusToSend = "to send" // no send has recorded a pane yet
	statusSent   = "sent"    // prompted, no reply read yet
	statusAcked  = "acked"   // a reply's links are in the summary
	statusDone   = "done"    // GitHub proved the work done: the record is DONE
)

// ackedPrefix starts the summary of a `send` record whose reply was read: the links follow, as
// the note's line once ended in them.
const ackedPrefix = "acked: "

// githubPrefix starts every link a reply is read for.
const githubPrefix = "https://github.com/"

// replyLinks finds the reply to item id's prompt in an agent's terminal text: whatever follows
// the line naming the item (send.PromptTag), which `worklog send` closes every prompt with, up
// to the next prompt's closing line (send.ClosingLead), for a work item or a ref. It returns
// the GitHub links in the reply; ok is false when the text holds no prompt for id.
func replyLinks(text, id string) (links []string, ok bool) {
	i := strings.LastIndex(text, send.PromptTag(id))
	if i < 0 {
		return nil, false
	}
	rest := text[i:]
	nl := strings.IndexByte(rest, '\n')
	if nl < 0 {
		return nil, true
	}
	reply := rest[nl+1:]
	if end := strings.Index(reply, send.ClosingLead); end >= 0 {
		reply = reply[:end]
	}
	return githubLinks(reply), true
}

// githubLinks are the GitHub URLs in text, in order and once each: each whitespace-separated
// word holding one, cut where markdown or prose closes it (a link's `)`, a code span's
// backtick, a sentence's full stop).
func githubLinks(text string) []string {
	var links []string
	for _, tok := range strings.Fields(text) {
		at := strings.Index(tok, githubPrefix)
		if at < 0 {
			continue
		}
		tok = tok[at:]
		if end := strings.IndexAny(tok, ")]>\"'`"); end >= 0 {
			tok = tok[:end]
		}
		tok = strings.TrimRight(tok, ".,;:!?")
		u, err := url.Parse(tok)
		if err != nil || u.Host != "github.com" || len(strings.Split(strings.Trim(u.Path, "/"), "/")) < 3 {
			continue
		}
		if !slices.Contains(links, tok) {
			links = append(links, tok)
		}
	}
	return links
}
