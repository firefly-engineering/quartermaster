package refresh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// A sandboxed worker has no worklog tool: it reports through a file in its checkout, which refresh
// reads as hostile input (ADR 0025, spec §9.2). Nothing in the file is trusted: it is decoded
// strictly under a size cap, its state comes from a fixed set, its summary is cut down to plain text
// with no link, and each bookmark it names must be one of its clone's.

// ReportFile is the report's path, relative to the checkout's root. It is never committed.
const ReportFile = ".quartermaster/report.json"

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
	ReportInReview = "IN_REVIEW"
	ReportWaiting  = "WAITING"
)

// Change is one bookmark the worker asks to have published, as a pull request.
type Change struct {
	Bookmark string `json:"bookmark"`
	Title    string `json:"title"`
	Body     string `json:"body"`
}

// Followup is an issue the worker found beside its ticket and asks to have filed.
type Followup struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Repo  string `json:"repo"` // owner/repo; "" is the run's project
}

// Report is a worker's report as read from the file: Parse has checked it.
type Report struct {
	State   string   `json:"state"`
	Summary string   `json:"summary"` // plain text with no link, after Parse
	Changes []Change `json:"changes"` // bottom of the stack first
	// Followups are filed whatever becomes of the changes.
	Followups []Followup `json:"followups"`
	// Hash is the hex SHA-256 of the file as read. Parse sets it; it is not in the file.
	Hash string `json:"-"`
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
	switch rep.State {
	case ReportWaiting:
		if !isWaitingSummary(rep.Summary) {
			return Report{}, errors.New("a WAITING summary must start with `question:` or `stuck:`")
		}
		if len(rep.Changes) > 0 {
			return Report{}, errors.New("a WAITING report has no changes")
		}
	case ReportInReview:
		if len(rep.Changes) == 0 {
			return Report{}, errors.New("an IN_REVIEW report needs at least one change")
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

var markdown = goldmark.New()

// wikiBrackets strips the brackets of an Obsidian link.
var wikiBrackets = strings.NewReplacer("[[", "", "]]", "")

// PlainText is s, markdown, as one line of plain text with every link and URL gone, so nothing
// the dashboard renders from it is clickable: a link keeps its text and loses its target, an
// image its alt text, an autolink and raw HTML go whole, and any word still holding `://`, a
// `www.` start or `mailto:` is dropped, as `[[` and `]]` of an Obsidian link are. Control
// characters go, whitespace is one space, and the result is cut to MaxSummary runes.
func PlainText(s string) string {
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
	if r := []rune(out); len(r) > MaxSummary {
		out = strings.TrimSpace(string(r[:MaxSummary]))
	}
	return out
}

// urlish reports whether the word is, or holds, something a renderer may link.
func urlish(w string) bool {
	l := strings.ToLower(w)
	return strings.Contains(l, "://") || strings.HasPrefix(l, "www.") || strings.Contains(l, "mailto:")
}

// reports reports whether rec's worker reports through its checkout's report file: it is in
// progress, waiting because that report was refused, or waiting on a question: or stuck:
// summary its report gave it.
func (g *gatherer) reports(rec *record.Record) bool {
	return rec.WS != "" && g.Harnesses[rec.Harness].Sandbox != "" &&
		(rec.State == note.InProgress || reportWasRefused(rec) || reportWaiting(rec))
}

func reportWasRefused(rec *record.Record) bool {
	return rec.State == note.Waiting && strings.HasPrefix(rec.Summary, ReportRefusedPrefix)
}

// isWaitingSummary reports whether s starts with a worker's WAITING report prefix.
func isWaitingSummary(s string) bool {
	return strings.HasPrefix(s, "question:") || strings.HasPrefix(s, "stuck:")
}

// reportWaiting reports whether rec is WAITING on a summary its worker's report gave it
// (`question:` or `stuck:`): rec.Report names the applied report and rec.Publish is empty. A
// WAITING record whose summary was set by hand, or is `stalled:` or `escalated from`, is not.
func reportWaiting(rec *record.Record) bool {
	return rec.State == note.Waiting && rec.Report != "" && rec.Publish == "" && isWaitingSummary(rec.Summary)
}

// sameWaiting reports whether rep still says WAITING with rec's current summary, so applying it
// would change nothing.
func sameWaiting(rec *record.Record, rep Report) bool {
	return rec.State == note.Waiting && rep.State == ReportWaiting && rep.Summary == rec.Summary
}

// readNewReport reads rec's checkout report and suppresses a WAITING report whose summary is
// unchanged from rec's, so Gather and NewReports agree on what would be applied.
func (g *gatherer) readNewReport(ctx context.Context, rec *record.Record) reportRead {
	r := g.readReport(ctx, rec.WS, rec.Report)
	if r.reason == "" && sameWaiting(rec, r.rep) {
		return reportRead{reason: "its waiting summary is unchanged"}
	}
	return r
}

// NewReports are the hashes, by record id, of the reports of recs that refresh would apply: one
// that passes its checks and was not applied already. It reads the records' checkouts and
// writes nothing.
func (r Reconciler) NewReports(ctx context.Context, recs []*record.Record) map[string]string {
	g := &gatherer{Reconciler: r}
	out := map[string]string{}
	for _, rec := range recs {
		if !g.reports(rec) {
			continue
		}
		if read := g.readNewReport(ctx, rec); read.reason == "" {
			out[rec.ID] = read.rep.Hash
		}
	}
	return out
}

// reportRead is what reading a checkout's report file found.
type reportRead struct {
	rep Report
	// reason is why there is nothing to apply: no report yet, one that failed a check, or one
	// applied already. "" with a report.
	reason string
	// refused says the report is there and failed a check.
	refused bool
}

// readReport reads and checks the report in checkout ws, from its working directory: never from a
// commit. A symlink anywhere on its path is refused, so the worker cannot make refresh read
// another file.
func (g *gatherer) readReport(ctx context.Context, ws, applied string) reportRead {
	data, err := readReportFile(ws)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return reportRead{reason: "no report yet"}
	case err != nil:
		return reportRead{reason: "report skipped: " + err.Error(), refused: true}
	}
	rep, err := ParseReport(data, func(name string) error { return g.bookmarkOf(ctx, ws, name) })
	if err != nil {
		return reportRead{reason: "report skipped: " + err.Error(), refused: true}
	}
	if rep.Hash == applied {
		return reportRead{reason: "its report was applied already"}
	}
	return reportRead{rep: rep}
}

// readReportFile reads ReportFile under ws, at most MaxReportSize+1 bytes, a regular file that no
// symlink leads to.
func readReportFile(ws string) ([]byte, error) {
	dir := filepath.Join(ws, filepath.Dir(ReportFile))
	path := filepath.Join(ws, ReportFile)
	for _, p := range []string{dir, path} {
		fi, err := os.Lstat(p)
		if err != nil {
			return nil, err
		}
		if fi.Mode()&fs.ModeSymlink != 0 || p == path && !fi.Mode().IsRegular() {
			return nil, errors.New("the report path is a symlink or not a regular file")
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, MaxReportSize+1))
	if err != nil {
		return nil, fmt.Errorf("reading the report: %w", err)
	}
	return data, nil
}

// bookmarkOf asks whether name is one of the bookmarks of the clone at ws, as a branch head,
// with `git ls-remote --heads <ws>` run in the project's main checkout: git's upload-pack is
// meant for untrusted repositories, and refresh never runs jj or git with the worker's clone as
// its repo or cwd, since both load the clone's own config (core.fsmonitor, aliases). A jj clone is
// colocated, so its bookmarks are the branches under refs/heads.
func (g *gatherer) bookmarkOf(ctx context.Context, ws, name string) error {
	if g.Git == nil {
		return errors.New("git is not available to check it")
	}
	owner, repo, _ := dispatch.SplitCheckout(ws)
	project := g.Projects.Project(owner + "/" + repo).Path
	if project == "" {
		return errors.New("the project's checkout is not known")
	}
	out, err := g.Git(ctx, "-C", project, "ls-remote", "--heads", ws)
	if err != nil {
		return errors.New("its clone's bookmarks could not be listed")
	}
	for _, l := range strings.Split(string(out), "\n") {
		if _, ref, ok := strings.Cut(l, "\t"); ok && ref == "refs/heads/"+name {
			return nil
		}
	}
	return errors.New("the clone has no such bookmark")
}

// reportApply is a report's part of a move: its hash, the hash the record had when read, and
// whether it marks the record awaiting publication (IN_REVIEW) rather than moving it (WAITING).
type reportApply struct {
	hash, was string
	awaiting  bool
}

// reportMove plans applying rep to rec, in progress with a sandboxed harness: WAITING moves it
// with the sanitised summary; IN_REVIEW only marks it awaiting publication (the publisher moves
// it, with its PR) and keeps the report's hash.
func reportMove(m move, rec *record.Record, rep Report) move {
	m.rep = &reportApply{hash: rep.Hash, was: rec.Report, awaiting: rep.State == ReportInReview}
	m.Report = rep.Hash
	if rep.State == ReportWaiting {
		return m.transition(note.Waiting, rep.Summary)
	}
	m.To, m.state = m.from.String(), m.from
	m.Publish = record.PublishAwaiting
	m.Summary = rep.Summary
	return m
}
