package trackertest

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// The one site of a JiraServer and its account's credentials.
const (
	JiraSite  = "acme"
	JiraEmail = "ann@example.com"
	JiraToken = "jira-secret-token"
	// JiraMe is the account id of the token's own user.
	JiraMe = "acc-me"
)

// jiraEpoch is when the first ticket of a server was created, each next a minute later.
var jiraEpoch = time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)

// JiraTicket is one ticket of a JiraServer.
type JiraTicket struct {
	Key, Title, Body  string
	Status            string // a key of Categories; "To Do" when ""
	Resolution        string
	Priority          string
	Labels            []string
	Creator, Reporter string   // account ids; JiraMe when ""
	BlockedBy         []string // keys of tickets
	Epic              bool
	// Moves are the statuses the workflow allows from where the ticket is; nil allows every one.
	Moves    []string
	Comments []tracker.Comment
	// Changes are the ticket's status changes, as {from, to}, a day apart from jiraEpoch on.
	Changes [][2]string
}

// JiraServer answers the calls of Jira Cloud's REST API that tracker.Jira makes about one site's
// tickets, held in memory. It evaluates no JQL: a search returns every open ticket of the project it
// names, two a page, and JQL keeps the clause.
type JiraServer struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	tickets []*JiraTicket
	jql     []string
	log     []string
	down    bool
}

// Categories is the category of each status a JiraServer has.
var Categories = map[string]string{"To Do": "new", "In Progress": "indeterminate", "In Review": "indeterminate", "Done": "done", "Won't Do": "done"}

// NewJira starts a server with tickets, closed with the test.
func NewJira(t *testing.T, tickets ...JiraTicket) *JiraServer {
	t.Helper()
	s := &JiraServer{t: t}
	for _, tk := range tickets {
		s.Add(tk)
	}
	s.srv = httptest.NewServer(s)
	t.Cleanup(s.srv.Close)
	return s
}

// Tracker is the real client, with the server's credentials.
func (s *JiraServer) Tracker() *tracker.Jira {
	return s.With(func() ([]byte, error) { return []byte(JiraToken + "\n"), nil })
}

// With is Tracker with the token that read prints.
func (s *JiraServer) With(read func() ([]byte, error)) *tracker.Jira {
	return tracker.NewJira(s.srv.Client(), map[string]tracker.JiraSite{JiraSite: s.Site(read)})
}

// Site is how the server is reached, with the token that read prints.
func (s *JiraServer) Site(read func() ([]byte, error)) tracker.JiraSite {
	return tracker.JiraSite{URL: s.srv.URL, Email: JiraEmail, Token: tracker.JiraToken(JiraSite, func(context.Context) ([]byte, error) { return read() })}
}

// Add puts a ticket on the server, in place of the one with its key.
func (s *JiraServer) Add(tk JiraTicket) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tk.Status == "" {
		tk.Status = "To Do"
	}
	for _, who := range []*string{&tk.Creator, &tk.Reporter} {
		if *who == "" {
			*who = JiraMe
		}
	}
	if i := slices.IndexFunc(s.tickets, func(o *JiraTicket) bool { return o.Key == tk.Key }); i >= 0 {
		s.tickets[i] = &tk
		return
	}
	s.tickets = append(s.tickets, &tk)
}

// Down makes every call fail with a 503 until it is called with false.
func (s *JiraServer) Down(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

// Ticket is the ticket as it is now.
func (s *JiraServer) Ticket(key string) JiraTicket {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tk := s.find(key); tk != nil {
		return *tk
	}
	s.t.Fatalf("the server has no ticket %s", key)
	return JiraTicket{}
}

// JQL is the clause of each search, in order, a further page's too.
func (s *JiraServer) JQL() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.jql)
}

// Log is every write, in order: `comment ENG-1: text`, `label ENG-1 +name` and `move ENG-1 Done`,
// with ` (resolution)` when it set one.
func (s *JiraServer) Log() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.log)
}

func (s *JiraServer) find(key string) *JiraTicket {
	if i := slices.IndexFunc(s.tickets, func(o *JiraTicket) bool { return o.Key == key }); i >= 0 {
		return s.tickets[i]
	}
	return nil
}

func stamp(t time.Time) string { return t.Format("2006-01-02T15:04:05.000-0700") }

func jiraStatus(name string) map[string]any {
	return map[string]any{"id": "id " + name, "name": name, "statusCategory": map[string]any{"key": Categories[name]}}
}

// doc is text as a document of one paragraph, and docText the text of what a client sent.
func doc(text string) any {
	if text == "" {
		return nil
	}
	return map[string]any{"type": "doc", "version": 1, "content": []any{
		map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": text}}}}}
}

func docText(n map[string]any) string {
	var b strings.Builder
	if n["type"] == "hardBreak" {
		return "\n"
	}
	if s, ok := n["text"].(string); ok {
		b.WriteString(s)
	}
	kids, _ := n["content"].([]any)
	for i, k := range kids {
		if i > 0 && n["type"] == "doc" {
			b.WriteString("\n\n")
		}
		if m, ok := k.(map[string]any); ok {
			b.WriteString(docText(m))
		}
	}
	return b.String()
}

func (s *JiraServer) json(tk *JiraTicket) map[string]any {
	i := slices.Index(s.tickets, tk)
	level := 0
	if tk.Epic {
		level = 1
	}
	links := []any{map[string]any{"type": map[string]any{"inward": "is caused by"}, "inwardIssue": map[string]any{
		"key": "ENG-999", "fields": map[string]any{"status": jiraStatus("To Do")}}}}
	for _, b := range tk.BlockedBy {
		status := "To Do"
		if o := s.find(b); o != nil {
			status = o.Status
		}
		links = append(links, map[string]any{"type": map[string]any{"inward": "is blocked by"}, "inwardIssue": map[string]any{
			"key": b, "fields": map[string]any{"status": jiraStatus(status)}}})
	}
	at := stamp(jiraEpoch.Add(time.Duration(i) * time.Minute))
	f := map[string]any{"summary": tk.Title, "description": doc(tk.Body), "status": jiraStatus(tk.Status), "labels": tk.Labels,
		"creator": map[string]any{"accountId": tk.Creator}, "reporter": map[string]any{"accountId": tk.Reporter},
		"created": at, "updated": at, "issuetype": map[string]any{"hierarchyLevel": level}, "issuelinks": links}
	if tk.Resolution != "" {
		f["resolution"] = map[string]any{"name": tk.Resolution}
	}
	if tk.Priority != "" {
		f["priority"] = map[string]any{"name": tk.Priority}
	}
	return map[string]any{"key": tk.Key, "fields": f}
}

// page is the rows that startAt and maxResults of r ask for, two at most.
func page[T any](r *http.Request, rows []T) []T {
	start, _ := strconv.Atoi(r.URL.Query().Get("startAt"))
	return rows[min(start, len(rows)):min(start+2, len(rows))]
}

func (s *JiraServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"errorMessages": []string{msg}, "errors": map[string]string{}})
	}
	if s.down {
		fail(http.StatusServiceUnavailable, "down for maintenance")
		return
	}
	if email, token, _ := r.BasicAuth(); email != JiraEmail || token != JiraToken {
		// As Jira answers it: an anonymous read of what no anonymous one sees.
		w.Header().Set("X-Seraph-Loginreason", "AUTHENTICATED_FAILED")
		fail(http.StatusNotFound, "Issue does not exist or you do not have permission to see it.")
		return
	}
	var in map[string]any
	if r.Method != http.MethodGet {
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			s.t.Errorf("%s %s: body: %v", r.Method, r.URL, err)
		}
	}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	path := strings.TrimPrefix(r.URL.Path, "/rest/api/3/")
	switch path {
	case "myself":
		reply(map[string]any{"accountId": JiraMe})
		return
	case "status":
		var all []any
		for name := range Categories {
			all = append(all, jiraStatus(name))
		}
		reply(all)
		return
	case "search/jql":
		s.search(in, reply)
		return
	}
	parts := strings.Split(strings.TrimPrefix(path, "issue/"), "/")
	tk := s.find(parts[0])
	if tk == nil {
		fail(http.StatusNotFound, "Issue does not exist or you do not have permission to see it.")
		return
	}
	switch what := r.Method + " " + strings.Join(parts[1:], "/"); what {
	case "GET ":
		reply(s.json(tk))
	case "PUT ":
		for _, l := range in["update"].(map[string]any)["labels"].([]any) {
			for op, name := range l.(map[string]any) {
				sign, name := "+", name.(string)
				tk.Labels = slices.DeleteFunc(slices.Clone(tk.Labels), func(o string) bool { return o == name })
				if op == "add" {
					tk.Labels = append(tk.Labels, name)
				} else {
					sign = "-"
				}
				s.log = append(s.log, "label "+tk.Key+" "+sign+name)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	case "GET comment":
		rows := page(r, tk.Comments)
		out := []any{}
		for _, c := range rows {
			out = append(out, map[string]any{"id": strconv.Itoa(10000 + slices.IndexFunc(tk.Comments, func(o tracker.Comment) bool { return o == c })),
				"author": map[string]any{"accountId": c.Author, "displayName": c.Name}, "updateAuthor": map[string]any{"accountId": cmp.Or(c.Editor, c.Author)}, "body": doc(c.Text), "created": stamp(c.At)})
		}
		reply(map[string]any{"total": len(tk.Comments), "comments": out})
	case "POST comment":
		text := docText(in["body"].(map[string]any))
		tk.Comments = append(tk.Comments, tracker.Comment{Author: JiraMe, Text: text, At: jiraEpoch.AddDate(0, 1, len(tk.Comments))})
		s.log = append(s.log, "comment "+tk.Key+": "+text)
		w.WriteHeader(http.StatusCreated)
		reply(map[string]any{"id": "1"})
	case "GET transitions":
		out := []any{}
		for _, to := range s.moves(tk) {
			f := map[string]any{}
			if Categories[to] == "done" {
				f["resolution"] = map[string]any{"allowedValues": []any{map[string]any{"name": "Won't Do"}, map[string]any{"name": "Done"}}}
			}
			out = append(out, map[string]any{"id": "to " + to, "to": jiraStatus(to), "fields": f})
		}
		reply(map[string]any{"transitions": out})
	case "POST transitions":
		to := strings.TrimPrefix(in["transition"].(map[string]any)["id"].(string), "to ")
		if !slices.Contains(s.moves(tk), to) {
			fail(http.StatusBadRequest, "It seems that you have tried to perform a workflow operation that is not valid.")
			return
		}
		entry := "move " + tk.Key + " " + to
		tk.Status, tk.Resolution = to, ""
		if f, ok := in["fields"].(map[string]any); ok {
			tk.Resolution = f["resolution"].(map[string]any)["name"].(string)
			entry += " (" + tk.Resolution + ")"
		}
		s.log = append(s.log, entry)
		w.WriteHeader(http.StatusNoContent)
	case "GET changelog":
		var all []any
		for i, c := range tk.Changes {
			all = append(all, map[string]any{"created": stamp(jiraEpoch.AddDate(0, 0, i)), "items": []any{
				map[string]any{"fieldId": "labels", "from": "id Done", "to": "id To Do"},
				map[string]any{"fieldId": "status", "from": "id " + c[0], "to": "id " + c[1]}}})
		}
		reply(map[string]any{"total": len(all), "values": page(r, all)})
	default:
		s.t.Errorf("unexpected call %s %s", r.Method, r.URL)
		fail(http.StatusMethodNotAllowed, "unexpected")
	}
}

func (s *JiraServer) moves(tk *JiraTicket) []string {
	if tk.Moves != nil {
		return tk.Moves
	}
	all := []string{}
	for name := range Categories {
		if name != tk.Status {
			all = append(all, name)
		}
	}
	slices.Sort(all)
	return all
}

// search answers a search: every open ticket of the project its clause starts with, two a page.
func (s *JiraServer) search(in map[string]any, reply func(any)) {
	clause := in["jql"].(string)
	s.jql = append(s.jql, clause)
	var key string
	if _, err := fmt.Sscanf(clause, "project = %q", &key); err != nil {
		s.t.Errorf("a search with no project: %s", clause)
	}
	start := 0
	if next, ok := in["nextPageToken"].(string); ok {
		start, _ = strconv.Atoi(next)
	}
	rows := []any{}
	for _, tk := range s.tickets {
		if strings.HasPrefix(tk.Key, key+"-") && Categories[tk.Status] != "done" {
			rows = append(rows, s.json(tk))
		}
	}
	out := map[string]any{"issues": rows[min(start, len(rows)):min(start+2, len(rows))]}
	if start+2 < len(rows) {
		out["nextPageToken"] = strconv.Itoa(start + 2)
	}
	reply(out)
}
