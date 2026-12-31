package tick

import (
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
			"", "the base of environment far goes first, and could not be prepared"},
		"failed": {`{"images":[{` + theWork + `,"state":"failed","failed":"no such package\nmore",` + retryLater + `}]}`,
			"", "bosun could not prepare environment far for o/web: no such package; tried again after 2026-12-19 12:10 UTC"},
		"tried again": {`{"images":[{` + theWork + `,"state":"running","since":"2026-12-19T11:50:00Z","failed":"no such package\nmore",` + retryLater + `}]}`,
			"bosun: images: environment far for o/web is being prepared since 2026-12-19 11:50 UTC\n", "it is being prepared since 2026-12-19 11:50 UTC, again, as it failed before: no such package; nothing to do"},
		"off": {`{"off":true}`, "", "environment far is not prepared for it; run `worklog environment prepare far o/web`"},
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
