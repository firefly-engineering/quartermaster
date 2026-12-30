package tracker_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// jiraAnswering is a client of a site that gives every call the same reply.
func jiraAnswering(t *testing.T, reply string) *tracker.Jira {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, reply) }))
	t.Cleanup(srv.Close)
	return tracker.NewJira(srv.Client(), map[string]tracker.JiraSite{"acme": {URL: srv.URL, Token: func(context.Context) (string, error) { return "k", nil }}})
}

// A description written in Jira's editor reads as markdown.
func TestJiraDescriptionIsMarkdown(t *testing.T) {
	t.Parallel()
	const doc = `{"type":"doc","version":1,"content":[
 {"type":"heading","attrs":{"level":2},"content":[{"type":"text","text":"What"}]},
 {"type":"paragraph","content":[{"type":"text","text":"Use "},{"type":"text","text":"pay()","marks":[{"type":"code"}]},{"type":"text","text":" and "},{"type":"text","text":"docs","marks":[{"type":"link","attrs":{"href":"https://x.dev"}}]},{"type":"hardBreak"},{"type":"mention","attrs":{"text":"@Bo"}}]},
 {"type":"bulletList","content":[{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"one"}]},{"type":"orderedList","content":[{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"deep"}]}]}]}]},{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"two","marks":[{"type":"strong"}]}]}]}]},
 {"type":"taskList","content":[{"type":"taskItem","attrs":{"state":"DONE"},"content":[{"type":"text","text":"a "},{"type":"text","text":"b"}]},{"type":"taskItem","attrs":{"state":"TODO"},"content":[{"type":"text","text":"c"}]}]},
 {"type":"codeBlock","attrs":{"language":"go"},"content":[{"type":"text","text":"x := 1"}]},
 {"type":"blockquote","content":[{"type":"paragraph","content":[{"type":"text","text":"q1"}]},{"type":"paragraph","content":[{"type":"text","text":"q2"}]}]},
 {"type":"table","content":[{"type":"tableRow","content":[{"type":"tableHeader","content":[{"type":"paragraph","content":[{"type":"text","text":"h"}]}]}]},{"type":"tableRow","content":[{"type":"tableCell","content":[{"type":"paragraph","content":[{"type":"text","text":"v"}]}]}]}]},
 {"type":"paragraph","content":[{"type":"text","text":"due "},{"type":"date","attrs":{"timestamp":"1767052800000"}},{"type":"text","text":" or "},{"type":"date","attrs":{"timestamp":1767139200000}}]},
 {"type":"expand","attrs":{"title":"Logs"},"content":[{"type":"paragraph","content":[{"type":"text","text":"boom"}]}]},
 {"type":"somethingNew","content":[{"type":"paragraph","content":[{"type":"text","text":"kept"}]}]}]}`
	const want = "## What\n\nUse `pay()` and [docs](https://x.dev)\n@Bo\n\n- one\n  1. deep\n- **two**\n\n- [x] a b\n- [ ] c\n\n```go\nx := 1\n```\n\n> q1\n> \n> q2\n\n| h |\n|---|\n| v |\n\ndue 2025-12-30 or 2025-12-31\n\n**Logs**\n\nboom\n\nkept"
	is, err := jiraAnswering(t, `{"key":"ENG-1","fields":{"description":`+doc+`}}`).Issue(t.Context(), jiraRef(1))
	if err != nil || is.Body != want {
		t.Errorf("got\n%s\nwant\n%s\n%v", is.Body, want, err)
	}
}

// A conflict with somebody's own change passes: it is no refusal of the workflow, which is never tried again.
func TestJiraConflictIsNoRefusal(t *testing.T) {
	t.Parallel()
	for status, refused := range map[int]bool{http.StatusBadRequest: true, http.StatusConflict: false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				w.WriteHeader(status)
				return
			}
			_, _ = io.WriteString(w, `{"transitions":[{"id":"1","to":{"name":"Done"}}]}`)
		}))
		t.Cleanup(srv.Close)
		j := tracker.NewJira(srv.Client(), map[string]tracker.JiraSite{"acme": {URL: srv.URL, Token: func(context.Context) (string, error) { return "k", nil }}})
		if err := j.MoveTo(t.Context(), jiraRef(1), "Done"); err == nil || errors.Is(err, tracker.ErrTransition) != refused {
			t.Errorf("HTTP %d: %v", status, err)
		}
	}
}
