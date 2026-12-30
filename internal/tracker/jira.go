package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
)

// Jira is a Tracker over the REST API (v3) of Jira Cloud, for every site it has credentials for
// (ADR 0034). A Jira ref names its site, and Ready's project is `<site>/<KEY>`.
//
// A ticket's status category gives its State: done is Closed, any other Open. Why it closed is read
// from its resolution's name, then its status's (closedAs). ClosedBy stays "", as Jira records
// nothing that closed a ticket.
//
// Names (a status, a priority, a resolution) are the account's language's: English is what the
// built-in ones are recognised in.
type Jira struct {
	client *http.Client
	sites  map[string]JiraSite // by site name
}

// JiraSite is how one site is reached.
type JiraSite struct {
	URL   string // the address its API is under, JiraURL of its name outside tests
	Email string // the account's
	Token Key    // the account's API token
	// Trusted are the account ids whose comments are the developer's word besides the account's own
	// (Discussion).
	Trusted []string
}

// NewJira is a Jira that calls the sites through client, each as its account.
func NewJira(client *http.Client, sites map[string]JiraSite) *Jira {
	return &Jira{client: client, sites: sites}
}

var (
	_ Tracker     = (*Jira)(nil)
	_ Triager     = (*Jira)(nil)
	_ StatusMover = (*Jira)(nil)
	_ Discusser   = (*Jira)(nil)
)

// JiraToken is the Key of site's API token, which read prints, called at most once. The error of a
// read that fails names the site and never what the command wrote, on either stream: a command that
// prints a secret may print it with its failure too.
func JiraToken(site string, read func(ctx context.Context) ([]byte, error)) Key {
	return OnceKey(func(ctx context.Context) ([]byte, error) {
		out, err := read(ctx)
		if err == nil && strings.TrimSpace(string(out)) != "" {
			return out, nil
		}
		why := "failed"
		var exit *command.ExitError
		var start *exec.Error
		switch {
		case err == nil:
			why = "printed nothing"
		case errors.As(err, &exit):
			why = "exited " + strconv.Itoa(exit.Code)
		case errors.As(err, &start):
			why = start.Error()
		case ctx.Err() != nil:
			why = ctx.Err().Error()
		}
		return nil, fmt.Errorf("the api_token_command of [jira.%s] %s", site, why)
	})
}

const (
	jiraPage = 100 // the most rows one call returns
	// jiraPages caps a listing: a project past it fails its listing instead of being cut short,
	// which a caller would read as tickets that left it.
	jiraPages = 20

	jiraTime = "2006-01-02T15:04:05.000-0700"

	jiraDone = "done" // the key of the status category of a ticket that is finished
	jiraNew  = "new"  // of one not started
)

// jiraStamp is a time as Jira writes one.
type jiraStamp struct{ time.Time }

func (t *jiraStamp) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil || s == "" {
		return err
	}
	at, err := time.Parse(jiraTime, s)
	t.Time = at.UTC()
	return err
}

// call sends method to path on site with in as its JSON body, nil for none, and decodes the reply
// into out unless it is nil. what, a ref or a project, names the call in errors, which hold Jira's
// own messages and nothing else of a reply.
func (j *Jira) call(ctx context.Context, site, what, method, path string, in, out any) error {
	s, ok := j.sites[site]
	if !ok {
		return fmt.Errorf("jira: %s: no [jira.%s] in config", what, site)
	}
	token, err := s.Token(ctx)
	if err != nil {
		return fmt.Errorf("jira: %s: %w", what, err)
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("jira: %s: %w", what, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.URL+"/rest/api/3/"+path, body)
	if err != nil {
		return fmt.Errorf("jira: %s: %w", what, err)
	}
	req.SetBasicAuth(s.Email, token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := j.client.Do(req)
	if err != nil {
		return fmt.Errorf("jira: %s: %w", what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("jira: %s: %w", what, err)
	}
	if resp.StatusCode/100 != 2 {
		// Jira answers a request whose credentials it refused as an anonymous one's, often with a
		// 404, and says so in this header alone.
		if resp.StatusCode == http.StatusUnauthorized || strings.Contains(resp.Header.Get("X-Seraph-Loginreason"), "AUTHENTICATED_FAILED") {
			return fmt.Errorf("jira: %s: %s refused the email and token of [jira.%s]", what, site, site)
		}
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("%s is not on Jira, or its account may not see it: %w", what, ErrNotFound)
		}
		return &jiraError{what: what, status: resp.StatusCode, messages: jiraMessages(b)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("jira: %s: %w", what, err)
	}
	return nil
}

// jiraError is a call Jira refused.
type jiraError struct {
	what     string
	status   int
	messages string
}

func (e *jiraError) Error() string {
	s := fmt.Sprintf("jira: %s: HTTP %d", e.what, e.status)
	if e.messages != "" {
		s += ": " + e.messages
	}
	return s
}

// jiraMessages is what an error reply says, on one line, "" when it is none of Jira's.
func jiraMessages(b []byte) string {
	var reply struct {
		Messages []string          `json:"errorMessages"`
		Errors   map[string]string `json:"errors"`
	}
	if json.Unmarshal(b, &reply) != nil {
		return ""
	}
	all := reply.Messages
	for field, msg := range reply.Errors {
		all = append(all, field+": "+msg)
	}
	slices.Sort(all)
	msg := []rune(strings.Join(strings.Fields(strings.Join(all, "; ")), " "))
	if len(msg) > 300 {
		return string(msg[:300]) + "…"
	}
	return string(msg)
}

// jiraKey refuses a ref of another tracker, and gives a Jira one's key, as ENG-412.
func jiraKey(ref Ref) (string, error) {
	if !ref.Jira() || !ref.Valid() {
		return "", fmt.Errorf("jira: %s is not a Jira ref", ref)
	}
	return ref.Key(), nil
}

type jiraUser struct {
	AccountID   string `json:"accountId"`
	DisplayName string `json:"displayName"`
}

type jiraName struct {
	Name string `json:"name"`
}

type jiraStatus struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Category struct {
		Key string `json:"key"`
	} `json:"statusCategory"`
}

func (s jiraStatus) state() State {
	if s.Category.Key == jiraDone {
		return Closed
	}
	return Open
}

// jiraIssue is one ticket as a read or a search returns it.
type jiraIssue struct {
	Key    string `json:"key"`
	Fields struct {
		Summary     string          `json:"summary"`
		Description json.RawMessage `json:"description"`
		Status      jiraStatus      `json:"status"`
		Resolution  *jiraName       `json:"resolution"`
		Priority    *jiraName       `json:"priority"`
		Labels      []string        `json:"labels"`
		Assignee    *jiraUser       `json:"assignee"`
		Reporter    *jiraUser       `json:"reporter"`
		Creator     *jiraUser       `json:"creator"`
		Created     jiraStamp       `json:"created"`
		Updated     jiraStamp       `json:"updated"`
		Type        struct {
			Level int `json:"hierarchyLevel"` // 1 and up for an epic and what is above it
		} `json:"issuetype"`
		Links []struct {
			Type struct {
				Inward string `json:"inward"`
			} `json:"type"`
			InwardIssue *struct {
				Key    string `json:"key"`
				Fields struct {
					Status jiraStatus `json:"status"`
				} `json:"fields"`
			} `json:"inwardIssue"`
		} `json:"issuelinks"`
	} `json:"fields"`
}

// jiraFields are the fields jiraIssue reads, but the description, which only a read that needs a
// ticket's text asks for.
var jiraFields = []string{"summary", "status", "resolution", "priority", "labels", "assignee", "reporter",
	"creator", "created", "updated", "issuetype", "issuelinks"}

var jiraTextFields = append(slices.Clone(jiraFields), "description")

// jiraBlocks is the name, on the blocked ticket's side, of the link that holds it back.
const jiraBlocks = "is blocked by"

// jiraPriorities maps the names of Jira's five priorities onto Issue.Priority. Any other is none.
var jiraPriorities = map[string]int{"highest": 1, "high": 2, "medium": 3, "low": 4, "lowest": 4}

// issue is x as an Issue of site. Author is the reporter's.
func (x jiraIssue) issue(site string) (Issue, error) {
	r, ok := issueKey(x.Key)
	if !ok {
		return Issue{}, fmt.Errorf("jira: %s: %q is not a ticket's key", site, x.Key)
	}
	r.Site = site
	f := x.Fields
	is := Issue{Ref: r, Title: f.Summary, Body: adfText(f.Description), URL: r.URL(), State: f.Status.state(), Status: f.Status.Name,
		Labels: f.Labels, Created: f.Created.Time, Updated: f.Updated.Time}
	if is.State == Closed {
		resolution := ""
		if f.Resolution != nil {
			resolution = f.Resolution.Name
		}
		is.Reason = closedAs(resolution, f.Status.Name)
	}
	if f.Priority != nil {
		is.Priority = jiraPriorities[strings.ToLower(f.Priority.Name)]
	}
	if f.Assignee != nil {
		is.Assignees = []string{f.Assignee.AccountID}
	}
	if f.Reporter != nil {
		is.Author = f.Reporter.AccountID
	}
	for _, l := range f.Links {
		if l.InwardIssue == nil || !strings.EqualFold(l.Type.Inward, jiraBlocks) {
			continue
		}
		if b, ok := issueKey(l.InwardIssue.Key); ok {
			b.Site = site
			is.BlockedBy = append(is.BlockedBy, Blocker{Ref: b, State: l.InwardIssue.Fields.Status.state()})
		}
	}
	return is, nil
}

// jiraReasons are the names, lowercased and with straight quotes, by which a resolution or a status
// says that a finished ticket was not done.
var jiraReasons = map[string]Reason{
	"won't do": NotPlanned, "wont do": NotPlanned, "won't fix": NotPlanned, "wont fix": NotPlanned,
	"not planned": NotPlanned, "not doing": NotPlanned, "won't implement": NotPlanned,
	"withdrawn": NotPlanned, "deferred": NotPlanned, "postponed": NotPlanned, "not required": NotPlanned, "not a bug": NotPlanned, "cannot reproduce": NotPlanned,
	"can't reproduce": NotPlanned, "declined": NotPlanned, "rejected": NotPlanned, "canceled": NotPlanned,
	"cancelled": NotPlanned, "abandoned": NotPlanned, "invalid": NotPlanned, "obsolete": NotPlanned,
	"incomplete": NotPlanned, "duplicate": Duplicate, "duplicated": Duplicate,
}

// closedAs is why a finished ticket closed, by the first of names that says it was not done:
// Completed when none does.
func closedAs(names ...string) Reason {
	for _, n := range names {
		if r, ok := jiraReasons[strings.ReplaceAll(strings.ToLower(strings.TrimSpace(n)), "’", "'")]; ok {
			return r
		}
	}
	return Completed
}

// Issue reads ref, its text, its blockers and its reporter. A ticket that moved to another Jira
// project is refused: its old key still answers, with the text of a ticket that is no longer this
// project's.
func (j *Jira) Issue(ctx context.Context, ref Ref) (Issue, error) {
	key, err := jiraKey(ref)
	if err != nil {
		return Issue{}, err
	}
	var x jiraIssue
	if err := j.call(ctx, ref.Site, ref.String(), http.MethodGet, "issue/"+key+"?fields="+strings.Join(jiraTextFields, ","), nil, &x); err != nil {
		return Issue{}, err
	}
	if x.Key != key {
		return Issue{}, fmt.Errorf("jira: %s is %s now", ref, x.Key)
	}
	return x.issue(ref.Site)
}

// jql quotes s as a JQL string.
func jql(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// search lists the open tickets of project that pass where, a JQL clause, the oldest first, with
// their fields.
func (j *Jira) search(ctx context.Context, project, where string, fields []string) ([]jiraIssue, error) {
	site, key, err := ParseJiraProject(project)
	if err != nil {
		return nil, err
	}
	var all []jiraIssue
	next := ""
	for range jiraPages {
		in := map[string]any{"fields": fields, "maxResults": jiraPage,
			"jql": "project = " + jql(key) + " AND statusCategory != Done AND " + where + " ORDER BY created ASC"}
		if next != "" {
			in["nextPageToken"] = next
		}
		var page struct {
			Issues []jiraIssue `json:"issues"`
			Next   string      `json:"nextPageToken"`
		}
		if err := j.call(ctx, site, project, http.MethodPost, "search/jql", in, &page); err != nil {
			if errors.Is(err, ErrNotFound) { // no ticket is meant
				return nil, fmt.Errorf("jira: %s: its site has no such API", project)
			}
			return nil, err
		}
		for _, x := range page.Issues {
			// The clause may hold a developer's own JQL, which can only narrow what is asked for.
			if r, ok := issueKey(x.Key); ok && r.Team == key && x.Fields.Status.state() == Open {
				all = append(all, x)
			}
		}
		if next = page.Next; next == "" {
			return all, nil
		}
	}
	return nil, fmt.Errorf("jira: %s: more than %d tickets: %w", project, jiraPages*jiraPage, ErrTruncated)
}

func labelled(is Issue, label string) bool {
	return slices.ContainsFunc(is.Labels, func(l string) bool { return strings.EqualFold(l, label) })
}

// Ready lists the open tickets of project, `<site>/<KEY>`, labelled Label and passing filter
// (Filter.Assignees and Filter.Jira).
func (j *Jira) Ready(ctx context.Context, project string, filter Filter) ([]Issue, error) {
	where := "labels = " + jql(Label)
	if len(filter.Assignees) > 0 {
		who := make([]string, len(filter.Assignees))
		for i, a := range filter.Assignees {
			if who[i] = jql(a); a == Me {
				who[i] = "currentUser()"
			}
		}
		where += " AND assignee in (" + strings.Join(who, ", ") + ")"
	}
	if filter.Jira != "" {
		where += " AND (" + filter.Jira + ")"
	}
	rows, err := j.search(ctx, project, where, jiraTextFields)
	if err != nil {
		return nil, err
	}
	site, _, _ := strings.Cut(project, "/")
	issues := make([]Issue, 0, len(rows))
	for _, x := range rows {
		is, err := x.issue(site)
		if err != nil {
			return nil, err
		}
		if labelled(is, Label) && !labelled(is, LabelHuman) {
			issues = append(issues, is)
		}
	}
	return issues, nil
}

// jiraTriage are the labels that put a ticket in triage. One with no label is a colleague's own business,
// and a project may hold thousands of them (ADR 0034).
var jiraTriage = []string{LabelTriage, LabelNeedsInfo}

// jqlList is labels as a JQL list.
func jqlList(labels []string) string {
	quoted := make([]string, len(labels))
	for i, l := range labels {
		quoted[i] = jql(l)
	}
	return "(" + strings.Join(quoted, ", ") + ")"
}

// candidates lists project's open tickets that carry a label of jiraTriage and none of those past triage,
// but the epics and what is above them, which have nothing to triage of their own.
func (j *Jira) candidates(ctx context.Context, project string) ([]jiraIssue, error) {
	rows, err := j.search(ctx, project, "labels in "+jqlList(jiraTriage)+" AND labels not in "+jqlList(pastTriage), jiraFields)
	return slices.DeleteFunc(rows, func(x jiraIssue) bool {
		in := slices.ContainsFunc(x.Fields.Labels, func(l string) bool {
			return slices.ContainsFunc(jiraTriage, func(t string) bool { return strings.EqualFold(l, t) })
		})
		return !in || x.Fields.Type.Level > 0
	}), err
}

// Triage lists the open tickets of project that wait on triage (NeedsTriage), reading the comments
// of each LabelNeedsInfo one.
func (j *Jira) Triage(ctx context.Context, project string) ([]Issue, error) {
	rows, err := j.candidates(ctx, project)
	if err != nil {
		return nil, err
	}
	site, _, _ := strings.Cut(project, "/")
	var issues []Issue
	for _, x := range rows {
		is, err := x.issue(site)
		if err != nil {
			return nil, err
		}
		if labelled(is, LabelNeedsInfo) {
			if is.Comments, err = j.Comments(ctx, is.Ref); err != nil {
				return nil, err
			}
		}
		if NeedsTriage(is) {
			issues = append(issues, is)
		}
	}
	return issues, nil
}

// TriageCandidates lists the open tickets of project that ListedForTriage passes, oldest first.
// Author is who created the ticket, which nobody can change, where the reporter is a field.
func (j *Jira) TriageCandidates(ctx context.Context, project string) ([]Issue, error) {
	rows, err := j.candidates(ctx, project)
	if err != nil {
		return nil, err
	}
	site, _, _ := strings.Cut(project, "/")
	var issues []Issue
	for _, x := range rows {
		is, err := x.issue(site)
		if err != nil {
			return nil, err
		}
		if is.Author = ""; x.Fields.Creator != nil {
			is.Author = x.Fields.Creator.AccountID
		}
		if ListedForTriage(is) {
			issues = append(issues, is)
		}
	}
	return issues, nil
}

// Login is the account id of project's site's account.
func (j *Jira) Login(ctx context.Context, project string) (string, error) {
	site, _, err := ParseJiraProject(project)
	if err != nil {
		return "", err
	}
	var u jiraUser
	if err := j.call(ctx, site, project, http.MethodGet, "myself", nil, &u); err != nil {
		return "", err
	}
	if u.AccountID == "" {
		return "", fmt.Errorf("jira: %s: its account has no id", site)
	}
	return u.AccountID, nil
}

// Comments are the ticket's comments, oldest first.
func (j *Jira) Comments(ctx context.Context, ref Ref) ([]Comment, error) {
	key, err := jiraKey(ref)
	if err != nil {
		return nil, err
	}
	var all []Comment
	for start := 0; ; {
		var page struct {
			Total    int `json:"total"`
			Comments []struct {
				ID      string          `json:"id"`
				Author  *jiraUser       `json:"author"`
				Editor  *jiraUser       `json:"updateAuthor"`
				Body    json.RawMessage `json:"body"`
				Created jiraStamp       `json:"created"`
			} `json:"comments"`
		}
		path := fmt.Sprintf("issue/%s/comment?orderBy=created&maxResults=%d&startAt=%d", key, jiraPage, start)
		if err := j.call(ctx, ref.Site, ref.String(), http.MethodGet, path, nil, &page); err != nil {
			return nil, err
		}
		for _, c := range page.Comments {
			cm := Comment{Text: adfText(c.Body), At: c.Created.Time, URL: ref.URL() + "?focusedCommentId=" + url.QueryEscape(c.ID)}
			if c.Author != nil {
				cm.Author, cm.Name = c.Author.AccountID, c.Author.DisplayName
			}
			if c.Editor != nil && c.Editor.AccountID != cm.Author {
				cm.Editor = c.Editor.AccountID
			}
			all = append(all, cm)
		}
		if start += len(page.Comments); len(page.Comments) == 0 || start >= page.Total {
			return all, nil
		}
	}
}

// Discussion is Comments with whose word each is: Trusted is one that the site's own account or an account
// of its JiraSite.Trusted wrote, and that no other account edited. An account is told by its id: its name
// is free text.
func (j *Jira) Discussion(ctx context.Context, ref Ref) ([]Comment, error) {
	all, err := j.Comments(ctx, ref)
	if err != nil || len(all) == 0 {
		return nil, err
	}
	me, err := j.Login(ctx, ref.Site+"/"+ref.Team)
	if err != nil {
		return nil, err
	}
	trusted := func(who string) bool {
		return who != "" && (who == me || slices.Contains(j.sites[ref.Site].Trusted, who))
	}
	for i, c := range all {
		all[i].Trusted = c.By(trusted)
	}
	return all, nil
}

// Comment comments on ref.
func (j *Jira) Comment(ctx context.Context, ref Ref, body string) error {
	key, err := jiraKey(ref)
	if err != nil {
		return err
	}
	return j.call(ctx, ref.Site, ref.String(), http.MethodPost, "issue/"+key+"/comment", map[string]any{"body": adfDoc(body)}, nil)
}

// SetLabel adds or removes the label, which Jira makes when it has none of the name.
func (j *Jira) SetLabel(ctx context.Context, ref Ref, label string, on bool) error {
	key, err := jiraKey(ref)
	if err != nil {
		return err
	}
	op := "remove"
	if on {
		op = "add"
	}
	in := map[string]any{"update": map[string]any{"labels": []any{map[string]any{op: label}}}}
	return j.call(ctx, ref.Site, ref.String(), http.MethodPut, "issue/"+key, in, nil)
}

// jiraTransition is a move the ticket's workflow allows from where it is.
type jiraTransition struct {
	ID     string     `json:"id"`
	To     jiraStatus `json:"to"`
	Fields map[string]struct {
		Allowed []jiraName `json:"allowedValues"`
	} `json:"fields"`
}

// resolution is the name of the resolution the transition lets one set that says reason, "" for
// none.
func (t jiraTransition) resolution(reason Reason) string {
	for _, v := range t.Fields["resolution"].Allowed {
		if closedAs(v.Name) == reason {
			return v.Name
		}
	}
	return ""
}

func (j *Jira) transitions(ctx context.Context, ref Ref, key string) ([]jiraTransition, error) {
	var reply struct {
		Transitions []jiraTransition `json:"transitions"`
	}
	err := j.call(ctx, ref.Site, ref.String(), http.MethodGet, "issue/"+key+"/transitions?expand=transitions.fields", nil, &reply)
	return reply.Transitions, err
}

// transit does t on ref, setting resolution unless it is "".
func (j *Jira) transit(ctx context.Context, ref Ref, key string, t jiraTransition, resolution string) error {
	in := map[string]any{"transition": map[string]any{"id": t.ID}}
	if resolution != "" {
		in["fields"] = map[string]any{"resolution": map[string]any{"name": resolution}}
	}
	err := j.call(ctx, ref.Site, ref.String(), http.MethodPost, "issue/"+key+"/transitions", in, nil)
	// A move that needs a field is one the workflow refuses. A conflict (409) with somebody's own change is
	// not: it passes, and the next try reads the ticket anew.
	var refused *jiraError
	if errors.As(err, &refused) && refused.status == http.StatusBadRequest {
		return fmt.Errorf("%w: %w", err, ErrTransition)
	}
	return err
}

// MoveTo moves ref to the status named status, in any case, by the first transition of its workflow
// that leads there. One that finishes the ticket sets a resolution that says it was done, when its
// screen has one. The error of a move the workflow does not allow wraps ErrTransition.
func (j *Jira) MoveTo(ctx context.Context, ref Ref, status string) error {
	key, err := jiraKey(ref)
	if err != nil {
		return err
	}
	ts, err := j.transitions(ctx, ref, key)
	if err != nil {
		return err
	}
	var names []string
	for _, t := range ts {
		if strings.EqualFold(t.To.Name, status) {
			resolution := ""
			if t.To.state() == Closed {
				resolution = t.resolution(Completed)
			}
			return j.transit(ctx, ref, key, t, resolution)
		}
		names = append(names, strconv.Quote(t.To.Name))
	}
	return fmt.Errorf("jira: %s: no move to %q (it may go to %s): %w", ref, status, strings.Join(names, ", "), ErrTransition)
}

// SetState opens or closes ref by the first transition of its workflow that does: to open it, one to
// a status not started, else to any that is not done; to close it, one to a done status that says
// reason, by its own name or by a resolution it may set. "" is Completed. A workflow with none is
// an error wrapping ErrTransition: a ticket closed for another reason than the one given would be
// read back as that.
func (j *Jira) SetState(ctx context.Context, ref Ref, state State, reason Reason) error {
	key, err := jiraKey(ref)
	if err != nil {
		return err
	}
	if reason == "" {
		reason = Completed
	}
	switch {
	case state != Open && state != Closed:
		return fmt.Errorf("jira: %s: cannot set state %s", ref, state)
	case state == Closed && reason != Completed && reason != NotPlanned && reason != Duplicate:
		return fmt.Errorf("jira: %s: cannot close as %q", ref, reason)
	}
	ts, err := j.transitions(ctx, ref, key)
	if err != nil {
		return err
	}
	if state == Open {
		for _, fresh := range []bool{true, false} {
			for _, t := range ts {
				if t.To.state() == Open && (!fresh || t.To.Category.Key == jiraNew) {
					return j.transit(ctx, ref, key, t, "")
				}
			}
		}
		return fmt.Errorf("jira: %s: no move opens it: %w", ref, ErrTransition)
	}
	for _, byName := range []bool{true, false} { // a status that says so, before a resolution
		for _, t := range ts {
			named, resolution := closedAs(t.To.Name), t.resolution(reason)
			if t.To.state() == Closed && (named == reason || !byName && named == Completed && resolution != "") {
				return j.transit(ctx, ref, key, t, resolution)
			}
		}
	}
	return fmt.Errorf("jira: %s: no move closes it as %s: %w", ref, reason, ErrTransition)
}

// ReopenedAt is the latest move of the open ticket, in its changelog, from a done status to one that
// is not.
func (j *Jira) ReopenedAt(ctx context.Context, ref Ref) (time.Time, error) {
	is, err := j.Issue(ctx, ref)
	if err != nil || is.State == Closed {
		return time.Time{}, err
	}
	var statuses []jiraStatus
	if err := j.call(ctx, ref.Site, ref.String(), http.MethodGet, "status", nil, &statuses); err != nil {
		return time.Time{}, err
	}
	done := map[string]bool{} // by id; a status deleted since is in none
	for _, s := range statuses {
		done[s.ID] = s.state() == Closed
	}
	var at time.Time
	for start := 0; ; {
		var page struct {
			Total  int `json:"total"`
			Values []struct {
				Created jiraStamp `json:"created"`
				Items   []struct {
					Field string `json:"fieldId"`
					From  string `json:"from"`
					To    string `json:"to"`
				} `json:"items"`
			} `json:"values"`
		}
		path := fmt.Sprintf("issue/%s/changelog?maxResults=%d&startAt=%d", ref.Key(), jiraPage, start)
		if err := j.call(ctx, ref.Site, ref.String(), http.MethodGet, path, nil, &page); err != nil {
			return time.Time{}, err
		}
		for _, v := range page.Values {
			for _, i := range v.Items {
				if i.Field == "status" && done[i.From] && !done[i.To] && v.Created.After(at) {
					at = v.Created.Time
				}
			}
		}
		if start += len(page.Values); len(page.Values) == 0 || start >= page.Total {
			return at, nil
		}
	}
}
