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
			if len(got) != 1 || !strings.Contains(got[0], tt.event) || !strings.Contains(got[0], "`worklog environment prepare far o/web`") {
				t.Errorf("raised %q, want one of %q", got, tt.event)
			}
			if n := len(f.calls.starting(`worklog item {"id":"bosun-prepare-base-far"`)); (n == 1) != (name == "the base failed") {
				t.Errorf("the base's event raised %d times", n)
			}
		})
	}
}

// With no work, a failure ahead of it still raises its project's event, a full disk its own, and each closes once
// that is over.
func TestTickImageEvents(t *testing.T) {
	t.Parallel()
	const (
		failed = "{\"id\":\"bosun-template-o-web\",\"kind\":\"event\",\"repo\":\"o/web\",\"state\":\"TODO\",\"title\":\"bosun could not prepare environment far for o/web: x `worklog environment prepare far o/web`\"}"
		base   = `{"id":"bosun-prepare-base-far","kind":"event","state":"TODO","title":"x"}`
		disk   = `{"id":"bosun-disk","kind":"event","state":"TODO","title":"x"}`
	)
	run := func(read, tended string) *fixture {
		f := setup(t, webTOML(t))
		f.issues("o/web", `[]`)
		f.wl.on("read ", `{"records":[`+read+`]}`)
		f.wl.on("environment tend ", tended)
		out := f.mustRun()
		if strings.Contains(tended, "removed") && !strings.Contains(out, "bosun: images: removed qm-vm-base-0: 2.0 GB freed\n") {
			t.Errorf("output %s", out)
		}
		return f
	}
	f := run("", `{"images":[{`+theWork+`,"state":"failed","failed":"boom",`+retryLater+`}],"disk":"3 GB of disk are free, prepare.min_free_gb is 50"}`)
	f.calls.want(t, raisedOf, "bosun could not prepare environment far for o/web: boom", `worklog item {"id":"bosun-disk"`, "3 GB of disk are free")

	f = run(failed+","+base+","+disk, `{"ready":[{`+theWork+`}],"removed":["removed qm-vm-base-0: 2.0 GB freed"]}`)
	for _, id := range []string{"template-o-web", "prepare-base-far", "disk"} {
		f.calls.want(t, `worklog transition {"item":"bosun-`+id+`"`)
	}
}

// A tick that learns nothing of the images leaves their events open, and one with the upkeep off closes them.
func TestTickImagesUnknown(t *testing.T) {
	t.Parallel()
	const open = "{\"id\":\"bosun-template-o-web\",\"kind\":\"event\",\"repo\":\"o/web\",\"state\":\"TODO\",\"title\":\"bosun could not prepare environment far for o/web: x `worklog environment prepare far o/web`\"}," +
		`{"id":"bosun-prepare-base-far","kind":"event","state":"TODO","title":"x"},{"id":"bosun-disk","kind":"event","state":"TODO","title":"x"}`
	for name, tt := range map[string]struct {
		tended string
		closed int
	}{
		"unknown": {`{"unknown":[{"environment":"far"}],"warnings":["the base of environment far: boom"]}`, 0},
		"fails":   {"", 0},
		"off":     {`{"off":true}`, 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setup(t, webTOML(t))
			f.web() // its dispatch gets past the check, which closes the template's event
			f.wl.on("read ", `{"records":[`+open+`]}`)
			f.wl.on("environment tend ", tt.tended)
			if _, err := f.run(); (err != nil) != (name == "fails") {
				t.Error(err)
			}
			if got := f.calls.starting("worklog transition "); len(got) != tt.closed {
				t.Errorf("closed %q, want %d", got, tt.closed)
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
	// A config that dispatches nothing has nothing prepared.
	f = setup(t, mergeTOML("o/m"))
	f.repo("o/m", `[]`)
	f.mustRun()
	f.calls.lack(t, tend)
}
