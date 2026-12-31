package publish

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"unicode"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// A sandboxed worker has no worklog tool: it reports through a file in its checkout, which refresh
// reads as hostile input (ADR 0025, spec §9.2). Nothing in the file is trusted: it is decoded
// strictly under a size cap, its state comes from a fixed set, its summary is cut down to plain text
// with no link, and each bookmark it names must be one of its clone's.

const (
	// ReportDir is the directory under the checkout's root that holds the report and is kept out of
	// every commit.
	ReportDir = ".quartermaster"
	// ReportFile is the report's path, relative to the checkout's root. It is never committed.
	ReportFile = ReportDir + "/report.json"
)

// The limits on a report.
const (
	MaxReportSize  = 64 << 10 // bytes of the file
	MaxSummary     = 500      // runes of the sanitised summary
	MaxChanges     = 32
	MaxTitle       = 200 // runes
	MaxChangeBody  = 32 << 10
	maxBookmarkLen = 200
	MaxFollowups   = 3
)

// The states a report may ask for.
const (
	ReportInReview = vocab.InReview
	ReportWaiting  = vocab.Waiting
)

// waitingPrefixes are the starts a WAITING report's summary must carry.
var waitingPrefixes = []string{vocab.QuestionPrefix, vocab.StuckPrefix}

// Change is one bookmark the worker asks to have published, as a pull request.
type Change struct {
	Bookmark string `json:"bookmark"`
	Title    string `json:"title"`
	Body     string `json:"body"`
}

// ReportFollowup is an issue the worker found beside its ticket and asks to have filed.
type ReportFollowup struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Repo  string `json:"repo"` // owner/repo; "" is the run's project
}

// Report is a worker's report as read from the file: ParseReport has checked it.
type Report struct {
	State   string   `json:"state"`
	Summary string   `json:"summary"` // plain text with no link, after ParseReport
	Changes []Change `json:"changes"` // bottom of the stack first
	// Followups are filed whatever becomes of the changes.
	Followups []ReportFollowup `json:"followups"`
	// Responses answer the recommendations in AskedFile; only an IN_REVIEW report has them.
	Responses []Response `json:"responses"`
	// Answers are those to the developer's comments on the run, for one sent back with them.
	Answers []CommentAnswer `json:"answers"`
	// Lessons is what an implementer would tell the next one (the rework stage), plain text
	// after ParseReport.
	Lessons string `json:"lessons"`
	// KeepFirst is why a rework keeps the first implementation: an IN_REVIEW report with it has
	// no changes of its own. Plain text after ParseReport.
	KeepFirst string `json:"keep_first"`
	// Hash is the hex SHA-256 of the file as read. ParseReport sets it; it is not in the file.
	Hash string `json:"-"`
}

// ReportFormat describes the report file a sandboxed worker writes: its path, JSON shape, states,
// waiting summary prefixes and follow-up limit, generated from the constants and struct fields
// ParseReport enforces.
func ReportFormat() string {
	return fmt.Sprintf(
		"Then write your report to `%s` as one JSON object: "+
			"{%q: %q or %q, %q: \"<plain text, no links>\", "+
			"%q: [{%q: \"<name>\", %q: \"<one line>\", %q: \"<markdown>\"}]}. "+
			"%s: the work is ready to be published, with one change per bookmark of your commits, bottom of the stack first. "+
			"Create each bookmark you name on its commit before you write the report: a report naming a bookmark that does not exist is refused. "+
			"%s: you cannot go on, and the summary starts with %s, with no changes. "+
			"Either report may add %q: [{%q: \"<one line>\", %q: \"<markdown>\", %q: \"<owner/repo, optional>\"}], "+
			"at most %d, filed for you as issues: each is something you found beside the ticket that deserves its own issue, never a part of the ticket left undone.",
		ReportFile,
		jsonField[Report]("State"), ReportInReview, ReportWaiting,
		jsonField[Report]("Summary"),
		jsonField[Report]("Changes"), jsonField[Change]("Bookmark"), jsonField[Change]("Title"), jsonField[Change]("Body"),
		ReportInReview,
		ReportWaiting, backtickOr(waitingPrefixes),
		jsonField[Report]("Followups"), jsonField[ReportFollowup]("Title"), jsonField[ReportFollowup]("Body"), jsonField[ReportFollowup]("Repo"),
		MaxFollowups,
	)
}

// ParseReport decodes and checks data, a report file's content. bookmark judges one bookmark name
// of the worker's clone: nil is none to ask, which only a test leaves. The returned Report's
// summary is sanitised; an error says which check failed, without echoing the content.
func ParseReport(data []byte, bookmark func(name string) error) (Report, error) {
	if len(data) > MaxReportSize {
		return Report{}, fmt.Errorf("the report is over %d bytes", MaxReportSize)
	}
	var rep Report
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rep); err != nil {
		return Report{}, fmt.Errorf("the report does not decode: %s", decodeReason(err))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Report{}, errors.New("the report has more after its one object")
	}
	sum := sha256.Sum256(data)
	rep.Hash = hex.EncodeToString(sum[:])

	switch rep.State {
	case ReportInReview, ReportWaiting:
	default:
		return Report{}, fmt.Errorf("state %q: want %s or %s", clip(rep.State, 20), ReportInReview, ReportWaiting)
	}
	rep.Summary = PlainText(rep.Summary)
	rep.Lessons = plainText(rep.Lessons, MaxLessons)
	keeps := rep.KeepFirst != ""
	if keeps {
		if rep.KeepFirst = plainText(rep.KeepFirst, MaxReason); rep.KeepFirst == "" {
			return Report{}, errors.New("keep_first needs a reason")
		}
	}
	switch rep.State {
	case ReportWaiting:
		if !IsWaitingSummary(rep.Summary) {
			return Report{}, fmt.Errorf("a %s summary must start with %s", ReportWaiting, backtickOr(waitingPrefixes))
		}
		if len(rep.Changes) > 0 || len(rep.Responses) > 0 || keeps {
			return Report{}, fmt.Errorf("a %s report has no changes, no responses and no keep_first", ReportWaiting)
		}
	case ReportInReview:
		switch {
		case keeps && (len(rep.Changes) > 0 || len(rep.Responses) > 0):
			return Report{}, errors.New("a report that keeps the first implementation has no changes and no responses")
		case !keeps && len(rep.Changes) == 0:
			return Report{}, fmt.Errorf("an %s report needs at least one change", ReportInReview)
		}
	}
	if len(rep.Changes) > MaxChanges {
		return Report{}, fmt.Errorf("%d changes, at most %d", len(rep.Changes), MaxChanges)
	}
	seen := map[string]bool{}
	for i, c := range rep.Changes {
		if err := checkBookmark(c.Bookmark); err != nil {
			return Report{}, fmt.Errorf("change %d: %w", i+1, err)
		}
		if seen[c.Bookmark] {
			return Report{}, fmt.Errorf("change %d: bookmark %q is listed twice", i+1, c.Bookmark)
		}
		seen[c.Bookmark] = true
		if bookmark != nil {
			if err := bookmark(c.Bookmark); err != nil {
				return Report{}, fmt.Errorf("change %d: bookmark %q: %w", i+1, c.Bookmark, err)
			}
		}
		title, err := checkText(c.Title, c.Body)
		if err != nil {
			return Report{}, fmt.Errorf("change %d: %w", i+1, err)
		}
		rep.Changes[i].Title = title
	}
	if err := parseResponses(rep.Responses); err != nil {
		return Report{}, err
	}
	cleanAnswers(rep.Answers)
	if len(rep.Followups) > MaxFollowups {
		return Report{}, fmt.Errorf("%d followups, at most %d", len(rep.Followups), MaxFollowups)
	}
	for i, f := range rep.Followups {
		title, err := checkText(f.Title, f.Body)
		if err != nil {
			return Report{}, fmt.Errorf("followup %d: %w", i+1, err)
		}
		rep.Followups[i].Title = title
		if f.Repo != "" && !tracker.ValidRepo(f.Repo) {
			return Report{}, fmt.Errorf("followup %d: the repo is not an owner/repo", i+1)
		}
	}
	return rep, nil
}

// IsWaitingSummary reports whether s starts with a worker's WAITING report prefix.
func IsWaitingSummary(s string) bool {
	for _, p := range waitingPrefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// checkText checks a change's or a follow-up's title and body, and returns the title trimmed.
func checkText(title, body string) (string, error) {
	t := strings.TrimSpace(title)
	if t == "" || len([]rune(t)) > MaxTitle || strings.ContainsFunc(t, unicode.IsControl) {
		return "", fmt.Errorf("the title must be one line of 1 to %d characters", MaxTitle)
	}
	if len(body) > MaxChangeBody || strings.ContainsRune(body, 0) {
		return "", fmt.Errorf("the body is over %d bytes or holds a NUL", MaxChangeBody)
	}
	return t, nil
}

// decodeReason names a decode failure without the content it failed on.
func decodeReason(err error) string {
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syn):
		return "not valid JSON"
	case errors.As(err, &typ):
		return "field " + clip(typ.Field, 40) + " has the wrong type"
	case strings.HasPrefix(err.Error(), "json: unknown field"):
		return clip(err.Error(), 80)
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "empty or cut short"
	}
	return "not the expected shape"
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

// checkBookmark refuses a name no bookmark has, before the clone is asked: empty, over long, or
// with a control character, which no pattern passed to jj may hold.
func checkBookmark(name string) error {
	if name == "" || len(name) > maxBookmarkLen || strings.ContainsFunc(name, unicode.IsControl) {
		return errors.New("not a bookmark name")
	}
	return nil
}

// jsonField returns the JSON field name of struct T's field name, from its json struct tag.
func jsonField[T any](name string) string {
	f, ok := reflect.TypeFor[T]().FieldByName(name)
	if !ok {
		panic("publish: unknown field " + name)
	}
	tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	if tag == "" || tag == "-" {
		panic("publish: field " + name + " has no json tag")
	}
	return tag
}

// backtickOr joins items in backticks with "or" before the last: "`a` or `b`".
func backtickOr(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = "`" + s + "`"
	}
	switch len(quoted) {
	case 0:
		return ""
	case 1:
		return quoted[0]
	default:
		return strings.Join(quoted[:len(quoted)-1], ", ") + " or " + quoted[len(quoted)-1]
	}
}

// wikiBrackets strips the brackets of an Obsidian link.
var wikiBrackets = strings.NewReplacer("[[", "", "]]", "")

// PlainText is s, markdown, as one line of plain text with every link and URL gone, so nothing
// the dashboard renders from it is clickable: a link keeps its text and loses its target, an
// image its alt text, an autolink and raw HTML go whole, and any word still holding `://`, a
// `www.` start or `mailto:` is dropped, as `[[` and `]]` of an Obsidian link are. Control
// characters go, whitespace is one space, and the result is cut to MaxSummary runes. What a code
// span held may be a link or HTML once its backticks are gone: it is taken again until none is.
func PlainText(s string) string { return plainText(s, MaxSummary) }

// plainText is PlainText cut to limit runes.
func plainText(s string, limit int) string {
	out := stripped(s, limit)
	for linked(out) {
		next := stripped(out, limit)
		if next == out {
			// Nothing a pass takes out: the characters a link or HTML needs go instead.
			next = unlink.Replace(out)
		}
		out = next
	}
	return out
}

var unlink = strings.NewReplacer("`", "", "[", "", "]", "", "<", "")

// linked reports whether s, read as the inline markdown it is shown as, holds a link, an image,
// raw HTML or a code span, which may hide one.
func linked(s string) bool {
	found := false
	// The word ahead keeps s from reading as a block.
	_ = ast.Walk(markdown.Parser().Parse(text.NewReader([]byte("x "+s))), func(n ast.Node, _ bool) (ast.WalkStatus, error) {
		switch n.(type) {
		case *ast.Link, *ast.Image, *ast.AutoLink, *ast.RawHTML, *ast.CodeSpan:
			found = true
			return ast.WalkStop, nil
		}
		return ast.WalkContinue, nil
	})
	return found
}

// stripped is one pass of plainText over s.
func stripped(s string, limit int) string {
	src := []byte(s)
	root := markdown.Parser().Parse(text.NewReader(src))
	var b strings.Builder
	var walk func(n ast.Node)
	walk = func(n ast.Node) {
		switch n := n.(type) {
		case *ast.AutoLink, *ast.RawHTML, *ast.HTMLBlock:
			b.WriteByte(' ')
			return
		case *ast.Text:
			b.Write(n.Segment.Value(src))
			if n.SoftLineBreak() || n.HardLineBreak() {
				b.WriteByte(' ')
			}
			return
		case *ast.String:
			b.Write(n.Value)
			return
		case *ast.CodeSpan:
			for c := n.FirstChild(); c != nil; c = c.NextSibling() {
				if t, ok := c.(*ast.Text); ok {
					b.Write(t.Segment.Value(src))
				}
			}
			return
		case *ast.FencedCodeBlock, *ast.CodeBlock:
			for i := 0; i < n.Lines().Len(); i++ {
				l := n.Lines().At(i)
				b.Write(l.Value(src))
			}
		}
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			walk(c)
		}
		if n.Type() == ast.TypeBlock {
			b.WriteByte(' ')
		}
	}
	walk(root)
	words := strings.FieldsFunc(b.String(), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
	kept := words[:0]
	for _, w := range words {
		if w = wikiBrackets.Replace(w); w != "" && !urlish(w) {
			kept = append(kept, w)
		}
	}
	out := strings.Join(kept, " ")
	if r := []rune(out); len(r) > limit {
		out = strings.TrimSpace(string(r[:limit]))
	}
	return out
}

// urlish reports whether the word is, or holds, something a renderer may link.
func urlish(w string) bool {
	l := strings.ToLower(w)
	return strings.Contains(l, "://") || strings.HasPrefix(l, "www.") || strings.Contains(l, "mailto:")
}
