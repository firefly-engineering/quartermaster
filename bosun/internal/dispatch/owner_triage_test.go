package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/readystate"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// ownerGH is a gh that answers the pass's searches with one triage candidate, or with none, and
// records each call by its endpoint and, for a search, its query.
type ownerGH struct {
	candidate string // the search item of the one candidate, "" for none
	calls     []string
}

func (g *ownerGH) run(_ context.Context, args ...string) ([]byte, error) {
	endpoint := args[len(args)-1]
	if u, err := url.Parse(endpoint); err == nil && u.Path == "search/issues" {
		q := u.Query().Get("q")
		g.calls = append(g.calls, "search "+q)
		items := ""
		if strings.Contains(q, "-label:") {
			items = g.candidate
		}
		return fmt.Appendf(nil, `{"total_count":0,"items":[%s]}`, items), nil
	}
	g.calls = append(g.calls, endpoint)
	switch {
	case endpoint == "user":
		return []byte(`{"login":"ann"}`), nil
	case strings.HasSuffix(endpoint, "/comments?per_page=100"):
		return []byte(`[]`), nil
	}
	return nil, errors.New("unexpected call")
}

func ownerTriageCfg(repos int) config.Config {
	cfg := ghCfg(10)
	cfg.Projects = map[string]config.Project{}
	cfg.FromWildcard = map[string]string{}
	for i := range repos {
		repo := fmt.Sprintf("acme/r%02d", i)
		cfg.Projects[repo] = config.Project{Triage: true, Dispatch: &config.Dispatch{Tier: tier, Max: 1}}
		cfg.FromWildcard[repo] = "acme"
	}
	return cfg
}

func TestWildcardTriageIsAConstantNumberOfCalls(t *testing.T) {
	t.Parallel()
	gh := &ownerGH{}
	state := filepath.Join(t.TempDir(), readystate.File)
	pass := func(at time.Time) []string {
		t.Helper()
		gh.calls = nil
		ready := readystate.Open(state, at)
		p := Pass{Notes: &notes{}, GitHub: tracker.NewGitHub(gh.run), Ready: ready, Out: io.Discard}
		if err := p.Run(t.Context(), ownerTriageCfg(30)); err != nil {
			t.Fatal(err)
		}
		if err := ready.Save(); err != nil {
			t.Fatal(err)
		}
		return gh.calls
	}
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	// Whose the developer is, the owner's candidates and the owner's ready issues.
	for _, calls := range [][]string{pass(at), pass(at.Add(time.Minute))} {
		if len(calls) != 3 || calls[0] != "user" {
			t.Errorf("calls %q, want 3 for 30 repos", calls)
		}
	}
}

// A candidate kept from an earlier pass has its comments read again only once it changes.
func TestWildcardTriageKeepsComments(t *testing.T) {
	t.Parallel()
	gh := &ownerGH{candidate: `{"number":1,"title":"t","html_url":"https://github.com/acme/r00/issues/1",` +
		`"repository_url":"https://api.github.com/repos/acme/r00","state":"open","user":{"login":"ann"},` +
		`"created_at":"2026-12-01T00:00:00Z","updated_at":"2026-12-02T00:00:00Z","sub_issues_summary":{"total":0}}`}
	state := filepath.Join(t.TempDir(), readystate.File)
	comments := func(at time.Time) int {
		t.Helper()
		gh.calls = nil
		ready := readystate.Open(state, at)
		// The record waits on the developer, so each pass looks for something new said.
		n := &notes{}
		n.day.Items = append(n.day.Items, triageWaiting("acme/r00", 1))
		p := Pass{Notes: n, GitHub: tracker.NewGitHub(gh.run), Ready: ready, Out: io.Discard}
		if err := p.Run(t.Context(), ownerTriageCfg(1)); err != nil {
			t.Fatal(err)
		}
		if err := ready.Save(); err != nil {
			t.Fatal(err)
		}
		return len(slices.DeleteFunc(slices.Clone(gh.calls), func(c string) bool { return !strings.Contains(c, "/comments") }))
	}
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	if first, second := comments(at), comments(at.Add(time.Minute)); first != 1 || second != 0 {
		t.Errorf("comment reads %d then %d, want 1 then 0", first, second)
	}
	if after := comments(at.Add(readystate.FullEvery)); after != 1 {
		t.Errorf("a day on: %d comment reads, want 1", after)
	}
}

// triageWaiting is the record of a triage that asked a question and has no answer.
func triageWaiting(repo string, n int) worklog.Item {
	ref := fmt.Sprintf("%s#%d", repo, n)
	return worklog.Item{Repo: repo, Kind: "triage", ID: recordID(ref), Ref: ref, State: "WAITING", Summary: "question: which?"}
}
