package tracker_test

import (
	"context"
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
 {"type":"somethingNew","content":[{"type":"paragraph","content":[{"type":"text","text":"kept"}]}]}]}`
	const want = "## What\n\nUse `pay()` and [docs](https://x.dev)\n@Bo\n\n- one\n  1. deep\n- **two**\n\n- [x] a b\n- [ ] c\n\n```go\nx := 1\n```\n\n> q1\n> \n> q2\n\n| h |\n|---|\n| v |\n\nkept"
	is, err := jiraAnswering(t, `{"key":"ENG-1","fields":{"description":`+doc+`}}`).Issue(t.Context(), jiraRef(1))
	if err != nil || is.Body != want {
		t.Errorf("got\n%s\nwant\n%s\n%v", is.Body, want, err)
	}
}
