// Package ghcachetest is a fake gh for the tests of what reads GitHub through `gh api`: it
// serves GET reads with ETags, answers 304 to a matching If-None-Match as gh does (the headers
// on standard output, "gh: HTTP 304" as the failure), and counts its answers.
package ghcachetest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// resource is one endpoint's answer.
type resource struct {
	etag  string
	pages []string
}

// GH is the fake. Its Run is a ghcache.Runner.
type GH struct {
	mu        sync.Mutex
	resources map[string]resource
	calls     [][]string
	full      int
	notMod    int
}

// New is a fake with no endpoint: every read is a 404.
func New() *GH { return &GH{resources: map[string]resource{}} }

// Set makes endpoint answer with etag and the JSON bodies of pages, one per page. An empty etag
// answers with none, as an endpoint that cannot be conditional.
func (g *GH) Set(endpoint, etag string, pages ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.resources[endpoint] = resource{etag: etag, pages: pages}
}

// Calls are the args of every run, in order.
func (g *GH) Calls() [][]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([][]string(nil), g.calls...)
}

// Answers is how many reads got a full 200 answer and how many a 304.
func (g *GH) Answers() (full, notModified int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.full, g.notMod
}

// Run answers `api [-i] [--paginate] [-H If-None-Match: <etag>] <endpoint>`.
func (g *GH) Run(_ context.Context, args ...string) ([]byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, append([]string(nil), args...))
	if len(args) == 0 || args[0] != "api" {
		return nil, fmt.Errorf("ghcachetest: unexpected %q", args)
	}
	var include, paginate bool
	var ifNone, endpoint string
	for i := 1; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-i":
			include = true
		case a == "--paginate":
			paginate = true
		case a == "-H" && i+1 < len(args):
			i++
			ifNone = strings.TrimPrefix(args[i], "If-None-Match: ")
		default:
			endpoint = a
		}
	}
	r, ok := g.resources[endpoint]
	if !ok {
		return nil, errors.New("gh: Not Found (HTTP 404)")
	}
	if r.etag != "" && ifNone == r.etag {
		g.notMod++
		return []byte("HTTP/2.0 304 Not Modified\r\nEtag: " + r.etag + "\r\n\r\n"), errors.New("gh: HTTP 304")
	}
	g.full++
	pages := r.pages
	if !paginate && len(pages) > 1 {
		pages = pages[:1]
	}
	var out strings.Builder
	for i, p := range pages {
		if include {
			out.WriteString("HTTP/2.0 200 OK\r\n")
			if r.etag != "" {
				out.WriteString("Etag: " + r.etag + "\r\n")
			}
			if i+1 < len(r.pages) {
				out.WriteString("Link: <https://api.github.com/next>; rel=\"next\"\r\n")
			}
			out.WriteString("\r\n")
		}
		out.WriteString(p + "\n")
	}
	return []byte(out.String()), nil
}
