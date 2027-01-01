package tick

import (
	"cmp"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/backoff"
	"github.com/firefly-engineering/quartermaster/bosun/internal/pace"
	"github.com/firefly-engineering/quartermaster/bosun/internal/pass"
	"github.com/firefly-engineering/quartermaster/bosun/internal/readystate"
)

func TestTickTakesAndReleasesLock(t *testing.T) {
	t.Parallel()
	f := setup(t, "")
	f.mustRun()
	release, err := pass.Lock(filepath.Join(f.dir, "pass.lock"))
	if err != nil {
		t.Fatalf("lock not released after tick: %v", err)
	}
	release()
}

func TestTickWhileAnotherPassRuns(t *testing.T) {
	t.Parallel()
	f := setup(t, mergeTOML("o/r"))
	release, err := pass.Lock(filepath.Join(f.dir, "pass.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if out := f.mustRun(); out != "bosun: another pass is running; nothing to do\n" {
		t.Errorf("output = %q, want it to say another pass is running", out)
	}
	if n := len(f.calls.all()); n != 0 {
		t.Errorf("%d calls, want none:\n%s", n, f.calls)
	}
}

// TestTickWithoutPolicyCallsNothing needs neither gh nor the worklog.
func TestTickWithoutPolicyCallsNothing(t *testing.T) {
	t.Parallel()
	f := setup(t, "[projects.\"o/r\"]\n")
	f.clients.GitHubErr, f.clients.WorklogErr = errors.New("no gh"), errors.New("no worklog")
	if out := f.mustRun(); out != "" || len(f.calls.all()) != 0 {
		t.Errorf("output %q, calls:\n%s", out, f.calls)
	}
}

// TestTickStepOrder runs a tick that has every step to do and checks their order: the lock, the
// pace, the projects, the budget hold, the preflight, the refresh, the merge pass, the dispatch
// pass, the images, the save of the state (the backoff has a test of its own), the events, the pulse, and the pace state last.
func TestTickStepOrder(t *testing.T) {
	t.Parallel()
	f := setup(t, "[pace]\nactive = \"60s\"\nidle = \"5m\"\nhold = \"15m\"\n"+webTOML(t)+mergeTOML("o/m"))
	f.web()
	f.repo("o/m", `[]`)
	f.wl.on("preflight ", `{"harnesses":[{"harness":"boxed","failures":["no nix"]}]}`)
	in := func(name string) string { return filepath.Join(f.dir, name) }
	exists := func(name string) bool {
		_, err := os.Stat(in(name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Error(err)
		}
		return err == nil
	}
	if err := os.WriteFile(in(pace.WakeFile), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	const (
		dispatch = "worklog dispatch "
		event    = `worklog item {"id":"bosun-preflight-boxed"`
		pulse    = "worklog pulse "
	)
	f.calls.on = func(line string) {
		if release, err := pass.Lock(in("pass.lock")); !errors.Is(err, pass.ErrBusy) {
			t.Errorf("%s: called without the pass lock (%v)", line, err)
			if err == nil {
				release()
			}
		}
		if exists(pace.WakeFile) {
			t.Errorf("%s: called before the wake was taken", line)
		}
		if exists(pace.File) {
			t.Errorf("%s: called after the pace state was written", line)
		}
		switch {
		case (strings.HasPrefix(line, dispatch) || strings.HasPrefix(line, "worklog environment tend ")) && exists(readystate.File):
			t.Error("the state was saved before the dispatch pass was done")
		case strings.HasPrefix(line, event) && !exists(readystate.File):
			t.Error("the events were written before the state was saved")
		}
	}
	f.mustRun()

	before, last := "the start", -1
	for _, step := range []string{
		"worklog reports",
		"worklog active ", "worklog projects ",
		"gh api rate_limit",
		"worklog preflight ",
		"worklog refresh ",
		"gh api repos/o/m",
		"gh issue list -R o/web ", dispatch,
		"worklog environment tend ",
		event,
		pulse,
	} {
		at := f.calls.index(step)
		if at <= last {
			t.Errorf("%q is call %d, want it after %q, call %d:\n%s", step, at, before, last, f.calls)
		}
		before, last = step, at
	}
	if n := len(f.calls.all()); last != n-1 {
		t.Errorf("the pulse is call %d of %d, want the last:\n%s", last, n, f.calls)
	}
	if !exists(pace.File) {
		t.Error("the pace state was not written")
	}
}

// The backoff state is opened between the projects and the budget hold: one that cannot be read
// stops the tick there.
func TestTickOpensBackoffBeforeTheBudgetHold(t *testing.T) {
	t.Parallel()
	f := setup(t, mergeTOML("o/r"))
	if err := os.Mkdir(filepath.Join(f.dir, backoff.File), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := f.run()
	wantError(t, err, backoff.File)
	f.calls.want(t, "worklog projects ")
	f.calls.lack(t, "gh ", "worklog refresh ")
}

// TestTickHoldsPassesBelowBudgetFloor reads the rate-limit budget: below the floor no pass calls
// GitHub, the refresh leaves the identity's projects alone, one line is printed and one event is raised into the note; once the budget has
// recovered the passes run again and the event closes.
func TestTickHoldsPassesBelowBudgetFloor(t *testing.T) {
	t.Parallel()
	f := setup(t, mergeTOML("o/r"))
	f.repo("o/r", `[]`)
	f.wl.on("read ", `{"note":{"projects":[{"repo":"o/r","parts":[]}]},"records":[{"id":"bosun-budget","kind":"event","title":"bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes","state":"TODO"}]}`)

	f.rest.Set("rate_limit", "", low)
	wantOutput(t, f.mustRun(), "GitHub rate-limit budget is low (core 100/5000 left", "skipping the auto-merge, refresh pass(es)")
	f.calls.lack(t, "gh api repos/", "gh api --paginate", `"id":"bosun-budget","repo":"o/r"`)
	f.calls.want(t, `worklog refresh {"skip_identities":[""]}`)
	if n := len(f.calls.starting(`worklog item {"id":"bosun-budget","title":"`)); n != 1 {
		t.Errorf("the event was upserted %d times, want once, naming no project:\n%s", n, f.calls)
	}

	// The budget has recovered: the passes run, and the open event closes.
	f.rest.Set("rate_limit", "", plenty)
	f.mustRun()
	f.calls.want(t, "gh api repos/o/r\n", `"item":"bosun-budget"`, `"to":"DONE"`, "cleared: GitHub's rate-limit budget recovered")

	// A floor of 0 reads no budget.
	f.rest.Set("rate_limit", "", low)
	f.load(mergeTOML("o/r") + "[github]\nbudget_floor = 0\n")
	f.calls.reset()
	f.mustRun()
	f.calls.lack(t, "rate_limit")
	f.calls.want(t, "gh api repos/o/r")
}

// TestTickRefreshes runs the worklog's refresh once, before the merge pass: a refresh that fails
// is an event and fails the tick, and the passes still run. It needs no journal, so a day with no
// note is not a case.
func TestTickRefreshes(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		refresh string // the worklog's reply to `refresh`
		fail    string // or its failure
		out     string
		err     string
	}{
		{name: "a refresh that changes things", refresh: `{"applied":[{"id":"a"},{"id":"b"}],"skipped_items":[],"warnings":["a tab waits on its guard"]}`,
			out: "bosun: refreshed the note: 2 change(s)\nbosun: refresh: a tab waits on its guard\n"},
		{name: "a refresh that holds a publish", refresh: `{"applied":[],"skipped_items":[{"item":"quartermaster-486","reason":"publish held: signing failed: Couldn't sign message (signer): agent refused operation; retried next refresh"}],"held":[{"item":"quartermaster-486","ref":"o/m#486","reason":"signing failed: Couldn't sign message (signer): agent refused operation"}]}`,
			out: "bosun: refresh: quartermaster-486: publish held: signing failed: Couldn't sign message (signer): agent refused operation\n"},
		{name: "a refresh that reports a kept tab", refresh: `{"applied":[],"skipped_items":[],"kept_tabs":[{"item":"quartermaster-638","ref":"o/m#638","reason":"its worker quartermaster-638 in pane w1/p1 is working: its tab closes once it is idle or done","since":"2026-12-26T12:00:00Z"}]}`,
			out: "bosun: refresh: quartermaster-638: tab kept since 2026-12-26T12:00:00Z: its worker quartermaster-638 in pane w1/p1 is working: its tab closes once it is idle or done\n"},
		{name: "a refresh that changes nothing", refresh: `{"applied":[],"skipped_items":[{"id":"a"}]}`},
		{name: "a failing refresh", fail: "gh exploded", err: "refresh: worklog note refresh: gh exploded"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t, mergeTOML("o/m"))
			f.repo("o/m", `[]`)
			f.wl.on("refresh ", tt.refresh)
			if tt.fail != "" {
				f.wl.fail("refresh ", tt.fail)
			}
			out, err := f.run()
			wantOutput(t, out, tt.out)
			if tt.err == "" && err != nil {
				t.Errorf("tick: %v", err)
			}
			if tt.err != "" {
				wantError(t, err, tt.err)
			}
			refresh, merge := f.calls.index("worklog refresh "), f.calls.index("gh api repos/o/m")
			if n := len(f.calls.starting("worklog refresh ")); n != 1 || merge < 0 || refresh > merge {
				t.Errorf("refresh ran %d time(s) at %d, the merge pass at %d:\n%s", n, refresh, merge, f.calls)
			}
			if wrote := strings.Contains(f.calls.String(), "bosun could not refresh the note"); wrote != (tt.err != "") {
				t.Errorf("event written = %v:\n%s", wrote, f.calls)
			}
		})
	}
}

// TestTickPublishHeld: a publish the refresh says is held for too long is one event and fails no tick; one held
// for less is none, and the event closes once its record is held no more, unless the refresh failed.
func TestTickPublishHeld(t *testing.T) {
	t.Parallel()
	const (
		event = `{"id":"bosun-publish-held-m-7-o-m","kind":"event","repo":"o/m","state":"TODO","title":"the publish of m-7 is held since 2026-12-24 10:00:00 local time: no agent; check that the agent runs, is unlocked and does not wait for your approval, the next tick tries again"}`
		over  = `{"id":"m-7","kind":"issue","repo":"o/m","state":"IN_PROGRESS","phase":"awaiting","hold_overdue":true}`
		done  = `{"id":"m-7","kind":"issue","repo":"o/m","state":"IN_REVIEW","phase":"published"}`
	)
	held := func(overdue string) string {
		return `{"applied":[],"held":[{"item":"m-7","ref":"o/m#7","reason":"x","repo":"o/m","why":"no agent","since":"2026-12-24 10:00:00"` + overdue + `}]}`
	}
	for _, tt := range []struct {
		name, read, refresh string
		raise, close, fails bool
	}{
		{name: "held", read: "", refresh: held("")},
		{name: "held for too long", read: over, refresh: held(`,"overdue":true`), raise: true},
		{name: "still held", read: over + "," + event, refresh: held(`,"overdue":true`)},
		{name: "not tried this time", read: over + "," + event, refresh: `{"applied":[]}`},
		{name: "published", read: done + "," + event, refresh: `{"applied":[]}`, close: true},
		{name: "the refresh failed", read: over + "," + event, fails: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t, mergeTOML("o/m"))
			f.repo("o/m", `[]`)
			f.wl.on("read ", `{"records":[`+tt.read+`]}`)
			f.wl.on("refresh ", tt.refresh)
			if tt.fails {
				f.wl.fail("refresh ", "boom")
			}
			if out, err := f.run(); (err != nil) != tt.fails {
				t.Errorf("tick: %v\n%s", err, out)
			}
			if got := len(f.calls.starting(`worklog item {"id":"bosun-publish-held-m-7-o-m"`)); (got == 1) != tt.raise {
				t.Errorf("raised %d times, want raised %v:\n%s", got, tt.raise, f.calls)
			}
			if got := len(f.calls.starting(`worklog transition {"item":"bosun-publish-held-m-7-o-m"`)); (got == 1) != tt.close {
				t.Errorf("closed %d times, want closed %v:\n%s", got, tt.close, f.calls)
			}
		})
	}
}

// TestTickTemplateOfARun: a rework, response or rebase that the refresh says waits for its environment raises
// its project's template event, whatever the dispatch pass finds; the event closes once no run waits,
// also where that pass does not go, and never on a refresh that failed. A run started in the environment
// the event names closes it where a full cap keeps that pass from telling.
func TestTickTemplateOfARun(t *testing.T) {
	t.Parallel()
	const (
		waits    = `{"applied":[],"waits":[{"item":"web-7","ref":"o/web#7","repo":"o/web","environment":"far"},{"item":"web-8","ref":"o/web#8","repo":"o/web","environment":"far"}]}`
		raised   = `worklog item {"id":"bosun-template-o-web"`
		closed   = `worklog transition {"item":"bosun-template-o-web"`
		event    = "{\"id\":\"bosun-template-o-web\",\"kind\":\"event\",\"repo\":\"o/web\",\"state\":\"TODO\",\"title\":\"x `worklog environment prepare near o/web`\"}"
		reworded = `{"id":"bosun-template-o-web","kind":"event","repo":"o/web","state":"TODO","title":"x"}`
		awaiting = `{"id":"web-7","kind":"issue","repo":"o/web","state":"IN_PROGRESS","phase":"awaiting","dispatch":{"ws":"/w/o/web/issue-7"}}`
		working  = `{"id":"web-7","kind":"issue","repo":"o/web","state":"IN_PROGRESS","phase":"working","dispatch":{"ws":"/w/o/web/issue-7"}}`
		other8   = `{"id":"web-8","kind":"issue","repo":"o/web","state":"IN_PROGRESS","phase":"awaiting","dispatch":{"ws":"/w/o/web/issue-8"}}`
		waits8   = `"waits":[{"item":"web-8","ref":"o/web#8","repo":"o/web","environment":"far"}]`
	)
	const (
		waitsOn = `{"applied":[],"waits":[{"item":"web-7","ref":"o/web#7","repo":"o/web","environment":"+sandbox","machine":"shirka"}]}`
		eventOn = "{\"id\":\"bosun-template-o-web\",\"kind\":\"event\",\"repo\":\"o/web\",\"state\":\"TODO\",\"title\":\"x `worklog environment prepare --machine shirka o/web`\"}"
	)
	startedOn := func(machine string) string {
		return `{"applied":[],"started":[{"item":"web-7","ref":"o/web#7","repo":"o/web","environment":"near","machine":"` + machine + `"}]}`
	}
	started := func(environment string) string {
		return `"started":[{"item":"web-7","ref":"o/web#7","repo":"o/web","environment":"` + environment + `"}]`
	}
	full := "[dispatch]\nmax = 4\n" + dispatchTOML("o/web", tiers(t)[0], 1)
	inNear := func(f *fixture) { f.wl.on("projects ", `{"projects":[{"repo":"o/web","environment":"near"}]}`) }
	read := func(records ...string) string { return `{"records":[` + strings.Join(records, ",") + `]}` }
	visited, other := webTOML(t), "[dispatch]\nmax = 4\n"+dispatchTOML("o/api", tiers(t)[0], 2)
	both := visited + dispatchTOML("o/api", tiers(t)[0], 2)
	hold := strings.Replace(visited, "max = 4\n", "max = 4\nmax_in_review = 1\n", 1)
	const review = `{"id":"web-9","kind":"issue","repo":"o/web","state":"IN_REVIEW"}`
	off := func(f *fixture) { f.wl.on("active ", `{"inactive":["o/web"],"added":[]}`) }
	for _, tt := range []struct {
		name, toml, read, refresh string
		set                       func(f *fixture)
		raise, close, fails       bool
		command                   string // the one raised, "far o/web" for ""
	}{
		{name: "a run on another machine", toml: visited, read: read(awaiting), refresh: waitsOn, raise: true, command: "--machine shirka o/web"},
		{name: "a run started on the machine fills the cap", toml: full, read: read(eventOn, working), refresh: startedOn("shirka"), close: true, set: inNear},
		{name: "a run started on another machine than the event's", toml: full, read: read(eventOn, working), refresh: startedOn("studio"), set: inNear},
		{name: "a run started here, the event a machine's", toml: full, read: read(eventOn, working), refresh: startedOn(""), set: inNear},
		{name: "nothing to dispatch", toml: visited, read: read(awaiting), refresh: waits, raise: true,
			set: func(f *fixture) { f.issues("o/web", `[]`) }},
		{name: "a dispatch gets past the check", toml: visited, read: read(event, awaiting), refresh: waits, raise: true},
		{name: "the picks held", toml: hold, read: read(awaiting, review), refresh: waits, raise: true},
		{name: "the dispatch pass held by the rituals", toml: visited, read: read(awaiting), refresh: waits, raise: true, fails: true,
			set: func(f *fixture) { f.wl.fail("rituals ", "no rituals") }},
		{name: "a project not visited", toml: other, read: read(awaiting), refresh: waits, raise: true},
		{name: "the run went on", toml: visited, read: read(event, working), close: true},
		{name: "the run went on, not visited", toml: other, read: read(event, working), close: true},
		{name: "not visited, a run that awaits for another reason", toml: other, read: read(event, awaiting)},
		{name: "visited, its issues not listed", toml: visited, read: read(event), fails: true,
			set: func(f *fixture) { f.gh.fail("issue list -R o/web ", "boom") }},
		{name: "the refresh failed", toml: visited, read: read(event, awaiting), fails: true,
			set: func(f *fixture) { f.wl.fail("refresh ", "boom") }},
		{name: "a dispatch gets past the check, a run awaits for another reason", toml: visited, read: read(event, awaiting)},
		{name: "the refresh failed, not visited", toml: other, read: read(event), fails: true,
			set: func(f *fixture) { f.wl.fail("refresh ", "boom") }},
		{name: "a full cap", toml: full, read: read(event, working), set: inNear},
		{name: "a run started fills the cap", toml: full, read: read(event, working), refresh: `{"applied":[],` + started("near") + `}`, close: true, set: inNear},
		{name: "a run started in another of its environments than bosun is told of", toml: full, read: read(event, working), refresh: `{"applied":[],` + started("near") + `}`, close: true,
			set: func(f *fixture) {
				f.wl.on("projects ", `{"projects":[{"repo":"o/web","environment":"far","environment_per_run":true}]}`)
			}},
		{name: "a run started, the event's title reworded", toml: full, read: read(reworded, working), refresh: `{"applied":[],` + started("near") + `}`, set: inNear},
		{name: "a run started in another environment", toml: full, read: read(event, working), refresh: `{"applied":[],` + started("far") + `}`, set: inNear},
		{name: "a run started, another awaits", toml: full, read: read(event, working, other8), refresh: `{"applied":[],` + started("near") + `}`, set: inNear},
		{name: "a run started, another waits", toml: full, read: read(working, other8), refresh: `{"applied":[],` + started("near") + `,` + waits8 + `}`, raise: true, set: inNear},
		{name: "switched off", toml: both, read: read(event, working), close: true, set: off},
		{name: "switched off, with no other project", toml: visited, read: read(event), close: true, set: off},
		{name: "switched off, with no other project and a run between two stages", toml: visited, read: read(event, awaiting), set: off},
		{name: "switched off, auto_merge alone, with no other project", toml: mergeTOML("o/web"), read: read(event), close: true, set: off},
		{name: "switched off, auto_merge alone, a run between two stages", toml: mergeTOML("o/web"), read: read(event, awaiting), set: off},
		{name: "switched off, a run that waits", toml: both, read: read(awaiting), refresh: waits, raise: true, set: off},
		{name: "switched off, a run that awaits for another reason", toml: both, read: read(event, awaiting), set: off},
		{name: "switched off, the refresh failed", toml: both, read: read(event), fails: true,
			set: func(f *fixture) { off(f); f.wl.fail("refresh ", "boom") }},
		{name: "switched off, an owner not listed", toml: both + dispatchTOML("o/*", tiers(t)[0], 2), read: read(event), fails: true,
			set: func(f *fixture) { off(f); f.gh.fail("repo list o ", "HTTP 502") }},
		{name: "an owner not listed", toml: other + dispatchTOML("o/*", tiers(t)[0], 2), read: read(event), fails: true,
			set: func(f *fixture) { f.gh.fail("repo list o ", "HTTP 502") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t, tt.toml)
			f.web()
			f.issues("o/api", `[]`)
			f.wl.on("read ", tt.read)
			f.wl.on("refresh ", tt.refresh)
			if tt.refresh == "" {
				f.wl.on("refresh ", `{"applied":[]}`)
			}
			if tt.set != nil {
				tt.set(f)
			}
			if out, err := f.run(); (err != nil) != tt.fails {
				t.Errorf("tick: %v\n%s", err, out)
			}
			got := f.calls.starting(raised)
			if want := map[bool]int{true: 1}[tt.raise]; len(got) != want {
				t.Errorf("raised %d times, want %d:\n%s", len(got), want, f.calls)
			}
			if tt.raise && len(got) == 1 && !strings.Contains(got[0], "`worklog environment prepare "+cmp.Or(tt.command, "far o/web")+"`") {
				t.Errorf("raised %s", got[0])
			}
			if n := len(f.calls.starting(closed)); (n == 1) != tt.close {
				t.Errorf("closed %d times, want closed %v:\n%s", n, tt.close, f.calls)
			}
		})
	}
}

// TestTickPreflight: a harness whose preflight fails raises one event and takes no work, work on
// another harness is dispatched, and the next passing tick closes the event.
func TestTickPreflight(t *testing.T) {
	t.Parallel()
	weak, strong := tiers(t)[0], tiers(t)[1]
	f := setup(t, "[dispatch]\nmax = 4\n"+dispatchTOML("o/web", weak, 2)+dispatchTOML("o/api", strong, 2))
	f.issues("o/web", `[{"number":5,"title":"Web","url":"https://github.com/o/web/issues/5","labels":[{"name":"ready-for-agent"}]}]`)
	f.issues("o/api", `[{"number":7,"title":"Api","url":"https://github.com/o/api/issues/7","labels":[{"name":"ready-for-agent"}]}]`)
	f.wl.on("preflight ", `{"harnesses":[{"harness":"boxed","failures":["harness boxed: tool nix not found on PATH (1 entries)"]},{"harness":"plain"}]}`)
	f.wl.on("rituals ", `{"models":[{"name":"weak","channels":[{"harness":"boxed","quota":{"account":"a"}}]},{"name":"strong","channels":[{"harness":"plain","quota":{"account":"b"}}]}],"tier_minimum":{"default":"weak","`+strong+`":"strong"},"harnesses":{"boxed":{"kind":"claude","account":"a"},"plain":{"kind":"claude","account":"b"}}}`)
	f.wl.on("record ", `{"record":null}`)
	f.wl.on(`item {"repo":"o/api","ref":"o/api#7"`, `{"record":{"id":"api-7","state":"TODO","kind":"issue"}}`)

	const event = `worklog item {"id":"bosun-preflight-boxed"`
	out := f.mustRun()
	if n := len(f.calls.starting(event)); n != 1 {
		t.Errorf("%d events for boxed, want one:\n%s", n, f.calls)
	}
	f.calls.want(t, dispatched("api-7"))
	f.calls.lack(t, "bosun-preflight-plain", `o/web#5",`)
	if n := strings.Count(out, "held back work for harness boxed"); n != 1 {
		t.Errorf("want the hold said once:\n%s", out)
	}
	if f.calls.index("worklog preflight") > f.calls.index("worklog refresh") {
		t.Errorf("want the preflight before any pass:\n%s", f.calls)
	}

	f.wl.on("preflight ", `{"harnesses":[{"harness":"boxed","warnings":["harness boxed: a script"]},{"harness":"plain"}]}`)
	f.wl.on("read ", `{"records":[{"id":"bosun-preflight-boxed","kind":"event","state":"TODO","title":"x"}]}`)
	f.calls.reset()
	out = f.mustRun()
	f.calls.want(t, `transition {"item":"bosun-preflight-boxed","summary":"cleared: the preflight passes","to":"DONE"}`)
	// boxed now only warns: its work goes, and nothing is raised.
	f.calls.want(t, `"ref":"o/web#5"`)
	f.calls.lack(t, event)
	if strings.Contains(out, "held back work") {
		t.Errorf("want a warning to hold nothing:\n%s", out)
	}
	const warning = "bosun: preflight warning: harness boxed: a script\n"
	wantOutput(t, out, warning)
	if out = f.mustRun(); strings.Contains(out, warning) {
		t.Errorf("want the warning once a day:\n%s", out)
	}
	f.now = f.now.AddDate(0, 0, 1)
	wantOutput(t, f.mustRun(), warning)
}

// TestTickMachines: a machine that stops answering is one line and one event, closed once it answers; one
// that lacks what it declares is another, and holds none of the work of a project that has another machine.
func TestTickMachines(t *testing.T) {
	t.Parallel()
	f := setup(t, "[dispatch]\nmax = 4\n"+dispatchTOML("o/web", tiers(t)[0], 2))
	f.issues("o/web", `[{"number":5,"title":"Web","url":"https://github.com/o/web/issues/5","labels":[{"name":"ready-for-agent"}]}]`)
	f.wl.on("rituals ", `{"models":[{"name":"weak","channels":[{"harness":"plain","quota":{"account":"a"}}]}],"tier_minimum":{"default":"weak"},"harnesses":{"plain":{"kind":"claude","account":"a"}}}`)
	f.wl.on("projects ", `{"default_accounts":["a"],"projects":[{"repo":"o/web","accounts":["a"],"elsewhere":true}]}`)
	f.wl.on("record ", `{"record":null}`)
	f.wl.on(`item {"repo":"o/web","ref":"o/web#5"`, `{"record":{"id":"web-5","state":"TODO","kind":"issue"}}`)
	f.wl.on("preflight ", `{"harnesses":[{"harness":"plain","failures":["harness plain: x"]}],"machines":[{"machine":"ash","failures":["nix: nix not found"]},{"machine":"shirka","unanswered":true,"failures":["no route"]}]}`)
	f.wl.on("refresh ", `{"applied":[],"unanswered":[{"machine":"shirka","reason":"no route","items":["r-1","r-2"]}]}`)

	out := f.mustRun()
	wantOutput(t, out, "bosun: refresh: machine shirka does not answer, 2 record(s) left as they were: no route\n")
	for _, event := range []string{"bosun-machine-silent-shirka", "bosun-machine-preflight-ash"} {
		if n := len(f.calls.starting(`worklog item {"id":"` + event + `"`)); n != 1 {
			t.Errorf("%d events %s, want one:\n%s", n, event, f.calls)
		}
	}
	f.calls.want(t, dispatched("web-5"))
	f.calls.lack(t, "bosun-machine-preflight-shirka")

	f.wl.on("preflight ", `{"harnesses":[{"harness":"plain"}],"machines":[{"machine":"ash"},{"machine":"shirka"}]}`)
	f.wl.on("refresh ", `{"applied":[]}`)
	f.wl.on("read ", `{"records":[{"id":"bosun-machine-silent-shirka","kind":"event","state":"TODO","title":"x"},{"id":"bosun-machine-preflight-ash","kind":"event","state":"TODO","title":"x"}]}`)
	f.calls.reset()
	f.mustRun()
	f.calls.want(t, `transition {"item":"bosun-machine-silent-shirka"`, `transition {"item":"bosun-machine-preflight-ash"`)
}

// TestTickRenews: the tokens of the runs on other machines are renewed by every tick, before anything reads
// GitHub, one whose budget is low and one whose projects cannot be made included. What could not be is a line for each run and one event a
// machine, closed once all are, and does not fail the tick; a renewal that cannot be asked for does.
func TestTickRenews(t *testing.T) {
	t.Parallel()
	const event = `worklog item {"id":"bosun-machine-renewal-shirka"`
	f := setup(t, mergeTOML("o/r"))
	f.repo("o/r", `[]`)
	f.rest.Set("rate_limit", "", low)
	f.wl.on("renew", `{"renewed":["r-3"],"failed":[{"item":"r-1","machine":"shirka","reason":"no route"},{"item":"r-2","machine":"shirka","reason":"no route"}]}`)
	wantOutput(t, f.mustRun(), "bosun: renew: the tokens of r-1 on machine shirka: no route\n", "the tokens of r-2 on machine shirka")
	f.calls.want(t, `worklog refresh {"skip_identities":[""]}`)
	if n := len(f.calls.starting(event)); n != 1 {
		t.Errorf("%d events, want one:\n%s", n, f.calls)
	}
	if renew, gh := f.calls.index("worklog renew"), f.calls.index("gh "); renew < 0 || gh >= 0 && gh < renew {
		t.Errorf("renewed by call %d, GitHub first asked by call %d", renew, gh)
	}

	f.wl.on("renew", `{"renewed":[],"failed":[]}`)
	f.wl.on("read ", `{"records":[{"id":"bosun-machine-renewal-shirka","kind":"event","state":"TODO","title":"x"}]}`)
	f.calls.reset()
	f.mustRun()
	f.calls.want(t, `transition {"item":"bosun-machine-renewal-shirka"`)

	f.rest.Set("rate_limit", "", plenty)
	f.wl.fail("renew", "no vault")
	f.calls.reset()
	if _, err := f.run(); err == nil || !strings.Contains(err.Error(), "worklog renew: no vault") {
		t.Errorf("err %v", err)
	}
	f.calls.want(t, "worklog refresh") // the passes run all the same
}

// TestTickRenewsWhileItRuns: a tick whose launch takes long renews again meanwhile and once as it ends, and
// reports what the last renewal left, not what an earlier one did.
func TestTickRenewsWhileItRuns(t *testing.T) {
	t.Parallel()
	f := setup(t, webTOML(t))
	f.web()
	synctest.Test(t, func(t *testing.T) {
		f.t = t
		const failed = `{"renewed":[],"failed":[{"item":"r-1","machine":"shirka","reason":"no route"}]}`
		f.wl.on("renew", failed)
		launch := time.Duration(0)
		f.calls.on = func(line string) {
			if line == dispatched("web-5") {
				time.Sleep(launch)
			}
		}
		launch = 12 * time.Minute
		began := time.Now()
		out := f.mustRun()
		if n := len(f.calls.starting("worklog renew")); n != 4 || time.Since(began) != launch {
			t.Errorf("renewed %d times in %s, want 4 in %s", n, time.Since(began), launch)
		}
		if n := strings.Count(out, "bosun: renew: "); n != 1 {
			t.Errorf("want what failed said once:\n%s", out)
		}
		f.calls.want(t, "bosun-machine-renewal-shirka")

		f.calls.reset()
		f.calls.on = func(line string) {
			if line == dispatched("web-5") {
				f.wl.on("renew", `{"renewed":["r-1"],"failed":[]}`)
				time.Sleep(launch)
			}
		}
		if out := f.mustRun(); strings.Contains(out, "bosun: renew: ") {
			t.Errorf("want nothing said of what was renewed since:\n%s", out)
		}
		f.calls.lack(t, "bosun-machine-renewal-shirka")
	})
}

// TestTickRenewalGap: full ticks 9 minutes apart or more, by [pace] or by what [backoff] says of the timer, raise
// an event once a project has another machine; it closes when they are closer, or no project has one.
func TestTickRenewalGap(t *testing.T) {
	t.Parallel()
	const (
		raised = `worklog item {"id":"bosun-renewal-gap"`
		closed = `worklog transition {"item":"bosun-renewal-gap"`
		away   = `{"projects":[{"repo":"o/r","accounts":[],"elsewhere":true}]}`
	)
	pace := func(idle string) string {
		return "[pace]\nactive = \"1m\"\nidle = \"" + idle + "\"\nhold = \"15m\"\n"
	}
	for name, tt := range map[string]struct {
		toml, projects string
		raise          bool
	}{
		"idle too long":       {pace("9m"), away, true},
		"idle short enough":   {pace("8m"), away, false},
		"probed too late":     {pace("8m") + "probe = \"5m\"\n", away, true},
		"probed in time":      {pace("8m") + "probe = \"30s\"\n", away, false},
		"timer too slow":      {"[backoff]\ntick = \"15m\"\n", away, true},
		"timer not stated":    {"", away, false},
		"no other machine":    {pace("30m"), `{"projects":[{"repo":"o/r","accounts":[]}]}`, false},
		"idle over the timer": {pace("5m") + "[backoff]\ntick = \"15m\"\n", away, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setup(t, mergeTOML("o/r")+tt.toml)
			f.repo("o/r", `[]`)
			f.wl.on("projects ", tt.projects)
			f.wl.on("read ", `{"records":[{"id":"bosun-renewal-gap","kind":"event","state":"TODO","title":"x"}]}`)
			f.mustRun()
			if r, c := len(f.calls.starting(raised)), len(f.calls.starting(closed)); (r == 1) != tt.raise || (c == 1) == tt.raise {
				t.Errorf("raised %d times, closed %d, want raised %v:\n%s", r, c, tt.raise, f.calls)
			}
		})
	}
}

// TestTickReviewPreflight: a harness that fails the preflight of a reviewer alone raises an event and
// its work is dispatched all the same, on the host; the event closes when the check passes, and when
// the entry is gone.
func TestTickReviewPreflight(t *testing.T) {
	t.Parallel()
	const (
		event   = `worklog item {"id":"bosun-review-preflight-plain"`
		cleared = `transition {"item":"bosun-review-preflight-plain"`
		failing = `{"harnesses":[{"harness":"plain"},{"harness":"plain","review_only":true,"failures":["harness plain: tool nix not found"],"warnings":["harness plain: a script"]}]}`
	)
	f := setup(t, "[dispatch]\nmax = 4\n"+dispatchTOML("o/web", tiers(t)[0], 2))
	f.issues("o/web", `[{"number":5,"title":"Web","url":"https://github.com/o/web/issues/5","labels":[{"name":"ready-for-agent"}]}]`)
	f.wl.on("preflight ", failing)
	f.wl.on("rituals ", `{"models":[{"name":"weak","channels":[{"harness":"plain","quota":{"account":"a"}}]}],"tier_minimum":{"default":"weak"},"harnesses":{"plain":{"kind":"claude","account":"a"}}}`)
	f.wl.on("record ", `{"record":null}`)
	f.wl.on(`item {"repo":"o/web","ref":"o/web#5"`, `{"record":{"id":"web-5","state":"TODO","kind":"issue"}}`)

	out := f.mustRun()
	if n := len(f.calls.starting(event)); n != 1 {
		t.Errorf("%d events, want one:\n%s", n, f.calls)
	}
	f.calls.want(t, dispatched("web-5"))
	f.calls.lack(t, "bosun-preflight-plain")
	if strings.Contains(out, "held back work") {
		t.Errorf("want nothing held:\n%s", out)
	}
	wantOutput(t, out, "bosun: preflight warning: harness plain: a script\n")

	f.wl.on("read ", `{"records":[{"id":"bosun-review-preflight-plain","kind":"event","state":"TODO","title":"x"}]}`)
	for _, passing := range []string{
		`{"harnesses":[{"harness":"plain"},{"harness":"plain","review_only":true}]}`,
		`{"harnesses":[{"harness":"plain"}]}`,
	} {
		f.wl.on("preflight ", passing)
		f.calls.reset()
		f.mustRun()
		if n := len(f.calls.starting("worklog " + cleared)); n != 1 {
			t.Errorf("%s: closed %d times, want once:\n%s", passing, n, f.calls)
		}
	}
}

// TestTickPace fires the timer against a [pace] table with an injected clock: each step says
// which firing runs a full tick, and why.
func TestTickPace(t *testing.T) {
	t.Parallel()
	f := setup(t, "[pace]\nactive = \"60s\"\nidle = \"5m\"\nhold = \"15m\"\n"+mergeTOML("o/r"))
	f.repo("o/r", `[]`)
	const quiet, merged = `{"applied":[]}`, `{"applied":[{}]}`
	f.wl.on("reports", `{"reports":{}}`)
	f.wl.on("refresh ", quiet)
	wakeFile := filepath.Join(f.dir, pace.WakeFile)
	wake := func() {
		t.Helper()
		if err := os.WriteFile(wakeFile, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// fire moves the clock by after, fires the timer and checks the reason of the full tick, ""
	// for a firing that runs none.
	fire := func(step string, after time.Duration, want string) {
		t.Helper()
		f.now = f.now.Add(after)
		f.calls.reset()
		reason, due := New(f.cfg, f.clients, f.dir).Due(t.Context(), f.now)
		if reason != want || due != (want != "") {
			t.Errorf("%s: due = %v, reason %q, want %q", step, due, reason, want)
		}
		for _, c := range f.calls.all() {
			if c != "worklog reports" {
				t.Errorf("%s: want only the probe's call, got %q", step, c)
			}
		}
		if due {
			f.mustRun()
		}
	}

	fire("the first firing", 0, "idle")
	fire("idle, 30s on", 30*time.Second, "")
	fire("idle, 300s on", 270*time.Second, "idle")

	f.wl.on("refresh ", merged)
	fire("the tick that sees a merge", 5*time.Minute, "idle")
	f.wl.on("refresh ", quiet)
	fire("active, 30s on", 30*time.Second, "")
	fire("active, 60s on", 30*time.Second, "active")
	fire("still active", time.Minute, "active")
	fire("the hold is over", 14*time.Minute, "idle")
	fire("idle again", time.Minute, "")

	wake()
	f.calls.on = func(line string) { // a wake written while the tick runs
		if strings.HasPrefix(line, "worklog refresh ") {
			f.calls.on = nil
			wake()
		}
	}
	fire("a wake", time.Second, "wake")
	fire("a wake written during that tick", time.Second, "wake")
	if _, err := os.Stat(wakeFile); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the wake was not cleared: %v", err)
	}
	fire("the wake is served", time.Second, "")

	f.wl.on("reports", `{"reports":{"r-1":"h1"}}`)
	fire("a new report", time.Second, "report")
	fire("the same report", time.Second, "")

	f.rest.Set("rate_limit", "", low)
	wake()
	fire("a wake under a low budget", time.Second, "wake")
	fire("low budget, an active interval on", time.Minute, "")
	fire("low budget, the idle interval on", 4*time.Minute, "idle")
}

// With no [pace] table every firing is due, for no reason said, and nothing is asked.
func TestDueWithoutPace(t *testing.T) {
	t.Parallel()
	f := setup(t, mergeTOML("o/r"))
	if reason, due := New(f.cfg, f.clients, f.dir).Due(t.Context(), f.now); !due || reason != "" || len(f.calls.all()) != 0 {
		t.Errorf("due = %v, reason %q, calls:\n%s", due, reason, f.calls)
	}
}
