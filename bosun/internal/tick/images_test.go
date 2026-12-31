package tick

import (
	"fmt"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

const (
	tend       = "worklog environment tend "
	raisedOf   = `worklog item {"id":"bosun-template-o-web"`
	notReady   = "exit 1: worklog: web-5: not dispatched: " + vocab.EnvironmentNotReady + ": run `worklog environment prepare far o/web`"
	theWork    = `"environment":"far","repo":"o/web"`
	retryLater = `"retry":"2026-12-19T12:10:00Z"`
)

// waiting is a tick whose one ready issue waits for its template, and whose upkeep answers tended.
func waiting(t *testing.T, tended string) *fixture {
	f := setup(t, webTOML(t))
	f.web()
	f.wl.fail("dispatch ", notReady)
	f.wl.on("environment tend ", tended)
	return f
}

// What work waits for is given to the upkeep, whose preparation the tick says in one line, and the event says how it
// stands, still naming the command.
func TestTickPreparesWhatWorkWaitsFor(t *testing.T) {
	t.Parallel()
	const base = `{"environment":"far","state":"`
	for name, tt := range map[string]struct{ tended, line, event string }{
		"started": {`{"images":[{` + theWork + `,"state":"started","since":"2026-12-19T12:00:00Z"}]}`,
			"bosun: images: started to prepare environment far for o/web\n", "it is being prepared since 2026-12-19 12:00 UTC"},
		"running": {`{"images":[{` + theWork + `,"state":"running","since":"2026-12-19T11:50:00Z"}]}`,
			"bosun: images: environment far for o/web is being prepared since 2026-12-19 11:50 UTC\n", "it is being prepared since 2026-12-19 11:50 UTC"},
		"the base first": {`{"images":[` + base + `running","since":"2026-12-19T11:50:00Z"},{` + theWork + `,"state":"queued","behind":"the base of environment far"}]}`,
			"bosun: images: the base of environment far is being prepared since 2026-12-19 11:50 UTC\n", "the base of environment far goes first, being prepared since 2026-12-19 11:50 UTC"},
		"the base failed": {`{"images":[` + base + `failed","failed":"no builder",` + retryLater + `},{` + theWork + `,"state":"queued","behind":"the base of environment far"}]}`,
			"", "bosun could not prepare the base of environment far: no builder; tried again after 2026-12-19 12:10 UTC, fix the cause, or run `worklog environment prepare far o/web` to try sooner"},
		"failed": {`{"images":[{` + theWork + `,"state":"failed","failed":"no such package\nmore",` + retryLater + `}]}`,
			"", "bosun could not prepare environment far for o/web: no such package; tried again after 2026-12-19 12:10 UTC"},
		"tried again": {`{"images":[{` + theWork + `,"state":"running","since":"2026-12-19T11:50:00Z","failed":"no such package\nmore",` + retryLater + `}]}`,
			"bosun: images: environment far for o/web is being prepared since 2026-12-19 11:50 UTC\n", "it is being prepared since 2026-12-19 11:50 UTC, again, as it failed before: no such package; nothing to do"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := waiting(t, tt.tended)
			out := f.mustRun()
			f.calls.want(t, tend+`{"demand":[{`+theWork+`}],"projects":["o/web"],"retry_base":300000000000,"retry_max":7200000000000}`)
			if tt.line == "" && strings.Contains(out, "bosun: images:") || !strings.Contains(out, tt.line) {
				t.Errorf("output %s, want %q", out, tt.line)
			}
			got := f.calls.starting(raisedOf)
			if len(got) != 1 || !strings.Contains(got[0], tt.event) || !strings.Contains(got[0], "work in o/web waits (o/web#5): ") || !strings.Contains(got[0], "`worklog environment prepare far o/web`") {
				t.Errorf("raised %q, want one of %q", got, tt.event)
			}
			if n := len(f.calls.starting(`worklog item {"id":"bosun-prepare-base-far"`)); (n == 1) != (name == "the base failed") {
				t.Errorf("the base's event raised %d times", n)
			}
		})
	}
}

// With [prepare] auto off, the event of work that waits is what it was before bosun prepared anything: it names no issue or
// run, and of several waits the first.
func TestTickWaitsWithPrepareOff(t *testing.T) {
	t.Parallel()
	const title = `"title":"work in o/web waits: %s is not prepared for it; run ` + "`worklog environment prepare %s o/web`" + `, the next tick retries"`
	for name, tt := range map[string]struct{ waits, what, args string }{
		"a dispatch":       {"", "environment far", "far"},
		"a run and it":     {`{"item":"web-2","repo":"o/web","environment":"far"}`, "environment far", "far"},
		"a run on another": {`{"item":"web-2","repo":"o/web","environment":"+sandbox","machine":"shirka"}`, "machine shirka", "--machine shirka"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := waiting(t, `{"off":true}`)
			f.wl.on("refresh ", `{"applied":[],"waits":[`+tt.waits+`]}`)
			if out := f.mustRun(); strings.Contains(out, "bosun: images:") {
				t.Errorf("output %s", out)
			}
			want := fmt.Sprintf(title, tt.what, tt.args)
			if got := f.calls.starting(raisedOf); len(got) != 1 || !strings.Contains(got[0], want) {
				t.Errorf("raised %q, want one of %q", got, want)
			}
		})
	}
}

// The event of each project that waits says so on the tick that starts a preparation and on every tick while it runs, and
// names the issues and runs that wait. So does that of a project whose work this tick holds back for another reason, and it
// closes once its image is there.
func TestTickEventsWhilePreparing(t *testing.T) {
	t.Parallel()
	const api = `"environment":"far","repo":"o/api"`
	f := setup(t, webTOML(t)+dispatchTOML("o/api", tiers(t)[0], 2))
	f.web()
	f.issues("o/api", `[]`)
	f.wl.fail("dispatch ", notReady)
	f.wl.on("refresh ", `{"applied":[],"waits":[{"item":"api-3","repo":"o/api","environment":"far"},{"item":"web-2","repo":"o/web","environment":"far"}]}`)
	const both = tend + `{"demand":[{` + api + `},{` + theWork + `}],"projects":["o/api","o/web"]`
	titles := func(web, api string) (records string) {
		t.Helper()
		f.calls.reset()
		f.mustRun()
		f.calls.want(t, both)
		var out []string
		for _, w := range [][2]string{{"api", api}, {"web", web}} {
			id, want := w[0], w[1]
			got := f.calls.starting(`worklog item {"id":"bosun-template-o-` + id + `"`)
			if len(got) != 1 || !strings.Contains(got[0], want) {
				t.Fatalf("raised %q, want one of %q", got, want)
			}
			out = append(out, `{"id":"bosun-template-o-`+id+`","kind":"event","repo":"o/`+id+`","state":"TODO","title":"`+want+" `worklog environment prepare far o/"+id+"`\"}")
		}
		return `{"records":[` + strings.Join(out, ",") + `]}`
	}
	const waitWeb, waitAPI = "work in o/web waits (^web-2, o/web#5): environment far is not prepared for it, ", "work in o/api waits (^api-3): environment far is not prepared for it, "
	answer := func(state string) string {
		return `{"images":[{` + api + `,"state":"` + state + `","since":"2026-12-19T12:00:00Z"},{` + theWork + `,"state":"queued","behind":"environment far for o/api"}]}`
	}
	for _, state := range []string{"started", "running", "running"} {
		f.wl.on("environment tend ", answer(state))
		titles(waitWeb+"environment far for o/api goes first, being prepared since 2026-12-19 12:00 UTC", waitAPI+"it is being prepared since 2026-12-19 12:00 UTC")
	}
	// Nothing new is started: no pass asks for o/web's image, but its event is open, and names what waits.
	open := titles(waitWeb, waitAPI)
	f.wl.on("read ", open)
	f.wl.on("refresh ", `{"applied":[]}`)
	f.wl.on("profile ", `{"profile":"off","projects":[]}`)
	f.wl.on("environment tend ", `{"images":[{`+theWork+`,"state":"started","since":"2026-12-19T12:30:00Z"}],"ready":[{`+api+`}]}`)
	f.calls.reset()
	f.mustRun()
	f.calls.want(t, both, waitWeb+"it is being prepared since 2026-12-19 12:30 UTC", `worklog transition {"item":"bosun-template-o-api"`)
	f.calls.lack(t, `worklog transition {"item":"bosun-template-o-web"`)
}

// With no work that waits, nothing is asked for, the events of a failure close, whatever is learned of the images, and
// what was removed is said.
func TestTickNothingWaits(t *testing.T) {
	t.Parallel()
	const open = "{\"id\":\"bosun-template-o-web\",\"kind\":\"event\",\"repo\":\"o/web\",\"state\":\"TODO\",\"title\":\"work in o/web waits (o/web#5): bosun could not prepare environment far for o/web: x `worklog environment prepare far o/web`\"}," +
		`{"id":"bosun-prepare-base-far","kind":"event","state":"TODO","title":"x"}`
	for name, tt := range map[string]struct {
		tended string
		closed int
	}{
		"known":   {`{"removed":["removed qm-vm-base-0: 2.0 GB freed"]}`, 2},
		"unknown": {`{"unknown":[{"environment":"far"}],"warnings":["the base of environment far: boom"]}`, 1},
		"fails":   {"", 1},
		"off":     {`{"off":true}`, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setup(t, webTOML(t))
			f.issues("o/web", `[]`)
			f.wl.on("read ", `{"records":[`+open+`]}`)
			f.wl.on("environment tend ", tt.tended)
			out, err := f.run()
			if (err != nil) != (name == "fails") {
				t.Error(err)
			}
			f.calls.lack(t, `"demand"`)
			if got := f.calls.starting("worklog transition "); len(got) != tt.closed {
				t.Errorf("closed %q, want %d", got, tt.closed)
			}
			if name == "known" && !strings.Contains(out, "bosun: images: removed qm-vm-base-0: 2.0 GB freed\n") {
				t.Errorf("output %s", out)
			}
		})
	}
}

// An upkeep that fails fails the tick, whose other steps are done.
func TestTickTendFails(t *testing.T) {
	t.Parallel()
	f := waiting(t, "")
	f.wl.fail("environment tend ", "boom")
	if _, err := f.run(); err == nil || !strings.Contains(err.Error(), "worklog environment tend: boom") {
		t.Errorf("err %v", err)
	}
	f.calls.want(t, raisedOf, "worklog pulse ")
}

// With an auto_merge table alone, the refresh still starts the later stages of runs: what one waits for is prepared.
func TestTickPreparesWithMergePassAlone(t *testing.T) {
	t.Parallel()
	f := setup(t, mergeTOML("o/web"))
	f.repo("o/web", `[]`)
	f.wl.on("refresh ", `{"applied":[],"waits":[{"item":"web-2","repo":"o/web","environment":"far"}]}`)
	f.wl.on("environment tend ", `{"images":[{`+theWork+`,"state":"started","since":"2026-12-19T12:00:00Z"}]}`)
	f.mustRun()
	f.calls.want(t, tend+`{"demand":[{`+theWork+`}],"projects":["o/web"]`, "work in o/web waits (^web-2): environment far is not prepared for it, it is being prepared since 2026-12-19 12:00 UTC")
}

// A run and a dispatch of one project may wait for different things: both are asked for, and the event names one, that which
// asks something of the developer when one does.
func TestTickPreparesEveryWaitOfAProject(t *testing.T) {
	t.Parallel()
	const there = `"machine":"shirka","repo":"o/web"`
	const running, failed = `,"state":"running","since":"2026-12-19T11:50:00Z"}`, `,"state":"failed","failed":"no such package",` + retryLater + `}`
	const run, issue = "work in o/web waits (^web-2): ", "work in o/web waits (o/web#5): "
	for name, tt := range map[string]struct{ shirka, far, event string }{
		"both run":   {running, running, run + "machine shirka is not prepared for it, it is being prepared"},
		"one failed": {failed, running, run + "bosun could not prepare machine shirka for o/web"},
		"the other":  {running, failed, issue + "bosun could not prepare environment far for o/web"},
		"base failed": {running, `,"state":"queued","behind":"the base of environment far"},{"environment":"far"` + failed,
			issue + "bosun could not prepare the base of environment far: no such package"},
		"one ready": {"", running, issue + "environment far is not prepared for it, it is being prepared"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			images, ready := `{`+theWork+tt.far, `{`+there+`}`
			if tt.shirka != "" {
				images, ready = `{`+there+tt.shirka+`,`+images, ""
			}
			f := waiting(t, `{"images":[`+images+`],"ready":[`+ready+`]}`)
			f.wl.on("refresh ", `{"applied":[],"waits":[{"item":"web-2","repo":"o/web","environment":"+sandbox","machine":"shirka"}]}`)
			f.mustRun()
			f.calls.want(t, tend+`{"demand":[{`+there+`},{`+theWork+`}]`)
			if got := f.calls.starting(raisedOf); len(got) != 1 || !strings.Contains(got[0], tt.event) {
				t.Errorf("raised %q, want one of %q", got, tt.event)
			}
		})
	}
}

// A template that is there and lacks the harness's program is not one to prepare: the event says what to do first, whoever
// found it, and stays on a tick that holds the work back before asking. It gives way once the template is deleted.
func TestTickTemplateThatWillNotDo(t *testing.T) {
	t.Parallel()
	const (
		first = "environment \"far\" has guests with no \"agy\": add it, run `tart delete x`, then run `worklog environment prepare far o/web`"
		text  = vocab.EnvironmentNotReady + ": " + first + ", which takes minutes"
		ready = `{"ready":[{` + theWork + `}]}`
		title = "work in o/web waits (o/web#5): " + first
	)
	quoted := strings.ReplaceAll(title, `"`, `\"`)
	open := `{"records":[{"id":"bosun-template-o-web","kind":"event","repo":"o/web","state":"TODO","title":"` + quoted + `"}]}`
	f := waiting(t, ready)
	f.wl.fail("dispatch ", "exit 1: worklog: web-5: not dispatched: "+text)
	f.mustRun()
	f.calls.want(t, raisedOf, quoted+`"`)

	run := waiting(t, ready)
	run.issues("o/web", `[]`)
	run.wl.on("refresh ", `{"applied":[],"waits":[{"item":"web-2","repo":"o/web","environment":"far","reason":"`+strings.ReplaceAll(text, `"`, `\"`)+`"}]}`)
	run.mustRun()
	run.calls.want(t, raisedOf, "work in o/web waits (^web-2): "+strings.ReplaceAll(first, `"`, `\"`)+`"`)

	held := setup(t, webTOML(t))
	held.wl.on("read ", open)
	held.wl.on("profile ", `{"profile":"off","projects":[]}`)
	held.wl.on("environment tend ", ready)
	held.mustRun()
	held.calls.want(t, tend+`{"demand":[{`+theWork+`}]`)
	held.calls.lack(t, "worklog transition ")
	held.calls.lack(t, "worklog item ")
	held.wl.on("environment tend ", `{"images":[{`+theWork+`,"state":"started","since":"2026-12-19T12:30:00Z"}]}`)
	held.mustRun()
	held.calls.want(t, "work in o/web waits (o/web#5): environment far is not prepared for it, it is being prepared since 2026-12-19 12:30 UTC")
}
