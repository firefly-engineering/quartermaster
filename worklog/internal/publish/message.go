package publish

import (
	"net/mail"
	"slices"
	"strings"
)

// A commit message is the worker's, and hostile, like the PR text: signed with the developer's
// key and merged with a merge commit, its `Fixes #N` closes issue N and its `@name` notifies.
// It is plain text, not markdown, so nothing in it can be quoted away: Message keeps what is
// legitimate verbatim and removes the rest, and never reflows a line.

// coAuthoredBy is the trailer GitHub credits a commit's co-author by, lowercased.
const coAuthoredBy = "co-authored-by"

// Keep is what a commit message may hold of what Message filters: the issues it may close, the
// logins it may mention (resolved, so no tracker.Me), and the co-authors' addresses it may credit.
type Keep struct {
	Refs      Refs
	Mentions  []string
	Coauthors []string
}

// Message is a sandboxed run's commit message as the publisher signs it. A closing keyword and
// the issue it names are removed together unless keep.Refs allows the issue; an `@name` is
// removed unless its login is in keep.Mentions; a `Co-authored-by:` line, but the subject, is
// removed unless its address is in keep.Coauthors. The spacing a removal leaves is tidied, and
// a line it empties goes, with the blank line before a paragraph it empties; the subject line
// stays, even empty. Everything else is kept as written: nothing is added or reflowed.
func Message(msg string, keep Keep) string {
	// A removal can bring a keyword next to an issue (`fixes @x #12`): filter until nothing goes.
	for {
		next := filterOnce(msg, keep)
		if next == msg {
			return msg
		}
		msg = next
	}
}

// filterOnce is one pass of Message.
func filterOnce(msg string, keep Keep) string {
	lines := strings.SplitAfter(msg, "\n")
	drop := make([]bool, len(lines))
	changed := false
	for i := 1; i < len(lines); i++ {
		if coauthorLine(lines[i], keep.Coauthors) {
			drop[i], changed = true, true
			for i+1 < len(lines) && continuation(lines[i+1]) {
				i++
				drop[i] = true
			}
		}
	}
	cuts := cuts([]byte(msg), keep)
	at := 0 // the offset of line i in msg
	for i, l := range lines {
		var mine []span
		for _, c := range cuts {
			if c.start >= at && c.stop <= at+len(l) {
				mine = append(mine, span{c.start - at, c.stop - at})
			}
		}
		at += len(l)
		if len(mine) == 0 || drop[i] {
			continue
		}
		changed = true
		body, nl := strings.CutSuffix(l, "\n")
		body, cr := strings.CutSuffix(body, "\r")
		for j := len(mine) - 1; j >= 0; j-- {
			body = remove(body, mine[j])
		}
		drop[i] = i > 0 && strings.Trim(body, " \t.,;:!?()-") == ""
		if cr {
			body += "\r"
		}
		if nl {
			body += "\n"
		}
		lines[i] = body
	}
	if !changed {
		return msg
	}
	return dropLines(lines, drop)
}

// HasMention reports whether msg holds an `@name`: only then does the publisher need the logins
// a message may mention resolved.
func HasMention(msg string) bool {
	src := []byte(msg)
	for _, w := range words(src, 0, len(src)) {
		if len(mentionSpans(src, w)) > 0 {
			return true
		}
	}
	return false
}

// cuts is what src may not hold, in order: each closing keyword with the issue it names when
// keep.Refs does not allow it (two cuts when a line break parts them, one per line), and each
// `@name` whose login keep.Mentions does not hold.
func cuts(src []byte, keep Keep) []span {
	var out []span
	var kw *span // the last word, when it was a closing keyword
	for _, w := range words(src, 0, len(src)) {
		word := string(src[w.start:w.stop])
		if kw != nil {
			k := *kw
			kw = nil
			if core := refCore(word); core != "" {
				if !keep.Refs.allows(core) {
					ref := span{w.start, w.start + len(core)}
					if strings.Contains(string(src[k.stop:w.start]), "\n") {
						out = append(out, k, ref)
					} else {
						out = append(out, span{k.start, ref.stop})
					}
				}
				// The rest of the word may mention someone: `#7,@x`.
				out = append(out, disallowed(src, span{w.start + len(core), w.stop}, keep.Mentions)...)
				continue
			}
		}
		if slices.Contains(closing, strings.ToLower(strings.TrimSuffix(word, ":"))) {
			kw = &span{w.start, w.stop}
			continue
		}
		out = append(out, disallowed(src, w, keep.Mentions)...)
	}
	return out
}

// disallowed is each `@name` of w whose login mentions does not hold.
func disallowed(src []byte, w span, mentions []string) []span {
	var out []span
	for _, m := range mentionSpans(src, w) {
		name := string(src[m.start+1 : m.stop])
		if !slices.ContainsFunc(mentions, func(k string) bool { return strings.EqualFold(k, name) }) {
			out = append(out, m)
		}
	}
	return out
}

// remove cuts c from l, with a `,`, `;` or `:` right after it, and tidies the blanks around it:
// at the start of the line those after it go, before the end of the line or punctuation those
// before it go (and the punctuation before them, when punctuation ends what is before), and between
// words one blank stays.
func remove(l string, c span) string {
	s, e := c.start, c.stop
	if e < len(l) && strings.IndexByte(",;:", l[e]) >= 0 {
		e++
	}
	lo := s
	for lo > 0 && (l[lo-1] == ' ' || l[lo-1] == '\t') {
		lo--
	}
	hi := e
	for hi < len(l) && (l[hi] == ' ' || l[hi] == '\t') {
		hi++
	}
	switch {
	case lo == 0:
		return l[:s] + l[hi:]
	case hi == len(l) || strings.IndexByte(".,;:!?)", l[hi]) >= 0:
		if hi < len(l) && strings.IndexByte(".,;:!?", l[hi]) >= 0 && strings.IndexByte(".,;:!?", l[lo-1]) >= 0 {
			lo-- // "Fixes #8, fixes #12." is "Fixes #8."
		}
		return l[:lo] + l[hi:]
	case lo == s: // stuck to the word before: the blanks after it part the two words
		return l[:s] + l[e:]
	}
	return l[:s] + l[hi:]
}

// coauthorLine reports whether l is a `Co-authored-by:` line, whatever its case and blanks,
// whose address is not one of coauthors: removed wherever it is, failing closed, since GitHub's
// reading of trailers need not be git's.
func coauthorLine(l string, coauthors []string) bool {
	key, value, ok := strings.Cut(l, ":")
	return ok && strings.ToLower(strings.TrimSpace(key)) == coAuthoredBy && !allowed(strings.TrimSpace(value), coauthors)
}

// continuation reports whether l continues the trailer above it: it starts with a blank.
func continuation(l string) bool {
	return l != "" && (l[0] == ' ' || l[0] == '\t')
}

// dropLines joins lines but those drop marks, each with the blank line before it when the
// paragraph it was in is left empty.
func dropLines(lines []string, drop []bool) string {
	blank := func(l string) bool { return strings.TrimSpace(l) == "" }
	var out []string
	for i := 0; i < len(lines); i++ {
		if !drop[i] {
			out = append(out, lines[i])
			continue
		}
		for i+1 < len(lines) && drop[i+1] {
			i++
		}
		if len(out) > 0 && blank(out[len(out)-1]) && (i+1 >= len(lines) || blank(lines[i+1])) {
			out = out[:len(out)-1]
		}
	}
	return strings.Join(out, "")
}

// allowed reports whether a co-author trailer's value, `Name <address>`, names one of coauthors.
func allowed(value string, coauthors []string) bool {
	a, err := mail.ParseAddress(value)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(coauthors, func(c string) bool { return strings.EqualFold(c, a.Address) })
}
