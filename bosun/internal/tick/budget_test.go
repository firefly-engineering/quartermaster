package tick

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/pace"
	"github.com/firefly-engineering/quartermaster/internal/identity"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// twoLogins is a tick over a project of the default identity, me/app, and one of the identity work,
// acme/app, each with a merge policy and a dispatch table. gh as work is the program `gh@work`, whose
// budget is workBudget. Neither project has a PR, and each has the ready issue #5.
func twoLogins(t *testing.T, budget, workBudget string) *fixture {
	t.Helper()
	tier := tiers(t)[0]
	f := setup(t, "[dispatch]\nmax = 2\n"+dispatchTOML("me/app", tier, 2)+mergeTOML("me/app")+dispatchTOML("acme/app", tier, 2)+mergeTOML("acme/app"))
	f.wl.on("projects ", `{"projects":[{"repo":"me/app"},{"repo":"me/other"},{"repo":"acme/app","identity":{"name":"work","gh_config_dir":"/work"}},{"repo":"acme/other","identity":{"name":"work","gh_config_dir":"/work"}}]}`)
	f.wl.on("record ", `{"record":null}`)
	f.repo("me/app", `[]`)
	f.repo("acme/app", `[]`)
	issue := func(repo string) string { return strings.ReplaceAll(webIssue, "o/web", repo) }
	f.issues("me/app", issue("me/app"))
	f.gh.on("api rate_limit", budget)
	work := &program{name: "gh@work", log: f.calls, other: f.gh.other}
	work.on("issue list -R acme/app ", issue("acme/app"))
	work.on("api rate_limit", workBudget)
	f.clients.GitHubAs = func(who identity.Identity) tracker.Runner {
		if who.Name != "work" {
			t.Errorf("gh runs as %+v", who)
		}
		as := *f
		as.gh = work
		return as.runGH
	}
	f.wl.on(`item {"repo":"me/app"`, `{"record":{"id":"me-5","state":"TODO","kind":"issue"}}`)
	f.wl.on(`item {"repo":"acme/app"`, `{"record":{"id":"acme-5","state":"TODO","kind":"issue"}}`)
	return f
}

// openEvents makes the records the open error events of both projects, and more.
func (f *fixture) openEvents(more string) {
	f.wl.on("read ", `{"records":[`+
		`{"id":"bosun-error-me-app","repo":"me/app","kind":"event","state":"TODO","title":"x"},`+
		`{"id":"bosun-template-me-app","repo":"me/app","kind":"event","state":"TODO","title":"x"},`+
		`{"id":"bosun-error-acme-app","repo":"acme/app","kind":"event","state":"TODO","title":"x"},`+
		`{"id":"bosun-template-acme-app","repo":"acme/app","kind":"event","state":"TODO","title":"x"}`+more+`]}`)
}

// A low budget holds the projects of its identity alone, whichever it is: the other's are refreshed, merged
// and dispatched, and the event names the identity. A held project's events stay as they are.
func TestLowBudgetHoldsItsIdentityAlone(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, budget, workBudget string
		skip, says, event        string
		held, gh, heldGH, runs   string
	}{
		{name: "the default one", budget: low, workBudget: plenty,
			skip: `worklog refresh {"skip_identities":[""]}`,
			says: "budget of the default identity is low (core 100/5000 left", event: `worklog item {"id":"bosun-budget","title":"bosun holds its GitHub passes for the projects of the default identity,`,
			held: "me", gh: "gh@work", heldGH: "gh", runs: "acme"},
		{name: "the named one", budget: plenty, workBudget: low,
			skip: `worklog refresh {"skip_identities":["work"]}`,
			says: "budget of identity work is low (core 100/5000 left", event: `worklog item {"id":"bosun-budget-as-work","title":"bosun holds its GitHub passes for the projects of identity work,`,
			held: "acme", gh: "gh", heldGH: "gh@work", runs: "me"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := twoLogins(t, tt.budget, tt.workBudget)
			f.openEvents("")
			wantOutput(t, f.mustRun(), tt.says, "skipping the auto-merge, dispatch, refresh pass(es) of "+tt.held+"/app until the reset")
			f.calls.want(t, tt.skip, tt.event,
				tt.gh+" api --paginate repos/"+tt.runs+"/app/pulls", tt.gh+" issue list -R "+tt.runs+"/app ", dispatched(tt.runs+"-5"),
				`"item":"bosun-error-`+tt.runs+`-app"`, `"item":"bosun-template-`+tt.runs+`-app"`)
			f.calls.lack(t, "repos/"+tt.held+"/app", "-R "+tt.held+"/app", dispatched(tt.held+"-5"),
				`"item":"bosun-error-`+tt.held+`-app"`, `"item":"bosun-template-`+tt.held+`-app"`)
			if got := f.calls.starting(tt.heldGH + " "); !slices.Equal(got, []string{tt.heldGH + " api rate_limit"}) {
				t.Errorf("the low identity's gh ran %q", got)
			}
			if n := len(f.calls.starting(tt.gh + " api rate_limit")); n != 1 {
				t.Errorf("the other's budget was read %d times", n)
			}
		})
	}
}

// The agents of a held project fill the global cap.
func TestHeldProjectsAgentsCount(t *testing.T) {
	t.Parallel()
	f := twoLogins(t, low, plenty)
	f.openEvents(`,{"id":"me-1","repo":"me/app","kind":"issue","state":"IN_PROGRESS","phase":"working","dispatch":{"ws":"/w/me/app/issue-1"}}` +
		`,{"id":"me-2","repo":"me/app","kind":"issue","state":"IN_PROGRESS","phase":"working","dispatch":{"ws":"/w/me/app/issue-2"}}`)
	wantOutput(t, f.mustRun(), "acme/app: at global cap (2/2): ^me-1, ^me-2")
	f.calls.lack(t, "worklog dispatch ")
}

// With every identity low neither pass runs, the refresh leaves both alone and still covers the other records,
// each has its event, and bosun does not hurry; with one low it does.
func TestEveryIdentityLow(t *testing.T) {
	t.Parallel()
	f := twoLogins(t, low, low)
	f.mustRun()
	f.calls.want(t, `item {"id":"bosun-budget"`, `item {"id":"bosun-budget-as-work"`, `worklog refresh {"skip_identities":["","work"]}`)
	f.calls.lack(t, "worklog dispatch", "api repos/", "issue list")

	for _, tt := range []struct {
		workBudget string
		want       bool
	}{{low, true}, {plenty, false}} {
		f := twoLogins(t, low, tt.workBudget)
		f.load("[pace]\nactive = \"60s\"\nidle = \"5m\"\nhold = \"10m\"\n" + mergeTOML("me/app") + mergeTOML("acme/app"))
		f.mustRun()
		if got := pace.Load(f.dir + "/" + pace.File).Low; got != tt.want {
			t.Errorf("work's budget %.60s: low = %v, want %v", tt.workBudget, got, tt.want)
		}
	}
}

// An identity's event closes once its budget recovers or no project uses it, a later occurrence of the default
// one's included; one whose budget cannot be read holds nothing and keeps its event.
func TestBudgetEventsSettle(t *testing.T) {
	t.Parallel()
	const open = `,{"id":"bosun-budget-again-2","kind":"event","state":"TODO","title":"x"}` +
		`,{"id":"bosun-budget-as-work","kind":"event","state":"TODO","title":"x"}` +
		`,{"id":"bosun-budget-as-gone","kind":"event","state":"TODO","title":"x"}`
	closes := func(id string) string { return `transition {"item":"` + id + `"` }

	f := twoLogins(t, plenty, plenty)
	f.openEvents(open)
	f.mustRun()
	f.calls.want(t, closes("bosun-budget-again-2"), closes("bosun-budget-as-work"), closes("bosun-budget-as-gone"), "worklog refresh {}")

	f = twoLogins(t, low, "not JSON")
	f.openEvents(open)
	wantOutput(t, f.mustRun(), "GitHub rate-limit budget of identity work unknown, running the passes")
	f.calls.want(t, closes("bosun-budget-as-gone"), dispatched("acme-5"))
	f.calls.lack(t, closes("bosun-budget-again-2"), closes("bosun-budget-as-work"), `item {"id":"bosun-budget-as-work"`)

	// No project uses the default identity: its budget is not read, and its event closes.
	const workOnly = `{"projects":[{"repo":"acme/app","identity":{"name":"work","gh_config_dir":"/work"}}]}`
	f = twoLogins(t, low, plenty)
	f.wl.on("projects ", workOnly)
	f.load(mergeTOML("acme/app"))
	f.openEvents(open)
	f.mustRun()
	f.calls.want(t, closes("bosun-budget-again-2"), "worklog refresh {}")
	f.calls.lack(t, "gh api rate_limit")

	// An owner whose repos cannot be listed may hide a project of either.
	f = twoLogins(t, low, plenty)
	f.wl.on("projects ", workOnly)
	f.load(mergeTOML("acme/app") + mergeTOML("lost/*"))
	f.clients.GitHub = func(context.Context, ...string) ([]byte, error) { return nil, errors.New("HTTP 502") }
	f.openEvents(open)
	if _, err := f.run(); err == nil {
		t.Error("an owner that could not be listed did not fail the tick")
	}
	f.calls.want(t, closes("bosun-budget-as-work"))
	f.calls.lack(t, closes("bosun-budget-again-2"), closes("bosun-budget-as-gone"))
}

// The refresh covers the worklog's projects that have no pass, so the budget of an identity that only they use,
// or only an owner's table, is read too: a low one is held from the refresh and has its event. It neither
// speeds nor slows the pace, which goes by the identities that the merge and dispatch passes use.
func TestBudgetOfRefreshOnlyIdentity(t *testing.T) {
	t.Parallel()
	const paced = "[pace]\nactive = \"60s\"\nidle = \"5m\"\nhold = \"10m\"\n"
	for _, tt := range []struct {
		name, project, budget, workBudget string
		skip                              string
		idle                              bool
	}{
		{"a project's, low", "acme/app", plenty, low, `{"skip_identities":["work"]}`, false},
		{"an owner's, low", "acme/*", plenty, low, `{"skip_identities":["work"]}`, false},
		{"the passes' one low", "acme/app", low, plenty, `{"skip_identities":[""]}`, true},
		{"the passes' one low, the other unknown", "acme/app", low, "not JSON", `{"skip_identities":[""]}`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := twoLogins(t, tt.budget, tt.workBudget)
			f.wl.on("projects ", `{"projects":[{"repo":"me/app"},{"repo":"`+tt.project+`","identity":{"name":"work","gh_config_dir":"/work"}}]}`)
			f.load(paced + mergeTOML("me/app"))
			out := f.mustRun()
			f.calls.want(t, "worklog refresh "+tt.skip)
			if got := f.calls.starting("gh@work "); !slices.Equal(got, []string{"gh@work api rate_limit"}) {
				t.Errorf("work's gh ran %q", got)
			}
			if tt.workBudget == low {
				wantOutput(t, out, "budget of identity work is low (core 100/5000 left", "skipping the refresh pass(es) of its projects until the reset")
				f.calls.want(t, `item {"id":"bosun-budget-as-work"`, "gh api --paginate repos/me/app/pulls")
			}
			if got := pace.Load(f.dir + "/" + pace.File).Low; got != tt.idle {
				t.Errorf("low = %v, want %v", got, tt.idle)
			}
		})
	}
}

// The projects switched off are left alone by the refresh with the others of a held identity, their template
// events too; with every project switched off, no identity is in use.
func TestBudgetAndSwitchedOffProjects(t *testing.T) {
	t.Parallel()
	f := twoLogins(t, low, plenty)
	f.load("[dispatch]\nmax = 2\n" + mergeTOML("me/app") + mergeTOML("acme/app") + dispatchTOML("me/off", tiers(t)[0], 1))
	f.wl.on("active ", `{"inactive":["me/off"]}`)
	f.wl.on("read ", `{"records":[{"id":"bosun-template-me-off","repo":"me/off","kind":"event","state":"TODO","title":"x"}]}`)
	f.mustRun()
	f.calls.want(t, `worklog refresh {"skip_identities":[""]}`)
	f.calls.lack(t, `"item":"bosun-template-me-off"`)

	f = twoLogins(t, low, plenty)
	f.wl.on("active ", `{"inactive":["me/app","acme/app"]}`)
	f.openEvents(`,{"id":"bosun-budget","kind":"event","state":"TODO","title":"x"}`)
	f.mustRun()
	f.calls.want(t, `transition {"item":"bosun-budget"`)
	f.calls.lack(t, "rate_limit")
}
