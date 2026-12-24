package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// activeAnswer is the shell of the fake worklog's answer: the list, or a failure for "".
func activeAnswer(inactive string) string {
	if inactive == "" {
		return "echo 'no Projects.md' >&2; exit 1"
	}
	return `echo '{"inactive":` + inactive + `,"added":[]}'`
}

// activeHost runs a tick over two projects that both have a merge policy and a dispatch table,
// with a fake worklog that says inactive (a JSON list) from `worklog note active`, a fake gh
// that logs every call, and no real GitHub, vault or agent. It returns what the passes did.
func activeHost(t *testing.T, inactive string) (calls, stdout string, code int) {
	t.Helper()
	bin, home := t.TempDir(), t.TempDir()
	log := filepath.Join(bin, "calls")
	gh := script(t, bin, "gh", `echo "gh $*" >> `+log+`
case "$*" in
  "api repos/o/"*) echo '{"default_branch":"main"}' ;;
  "api --paginate repos/o/"*) echo '[]' ;;
  "issue list -R o/"*) echo '[]' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	wl := script(t, bin, "worklog", `echo "worklog $*" >> `+log+`
case "$*" in
  "note --no-wake --config /w/worklog.toml active "*) `+activeAnswer(inactive)+` ;;
  "note --no-wake --config /w/worklog.toml read {}") echo '{"note":{"objectives":[],"projects":[]}}' ;;
  "note --no-wake --config /w/worklog.toml projects {}") echo '{"projects":[]}' ;;
  *) echo '{}' ;;
esac
`)
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\nconfig = \"/w/worklog.toml\"\n[dispatch]\nmax = 4\n"
	for _, repo := range []string{"o/on", "o/off"} {
		toml += "[projects.\"" + repo + "\".auto_merge]\nmax_files = 3\nmax_lines = 50\n" +
			"[projects.\"" + repo + "\".dispatch]\ntier = \"" + firstTier(t) + "\"\nmax = 2\n"
	}
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHost(home)
	h.lookPath = func(name string) (string, error) {
		if name == "gh" {
			return gh, nil
		}
		if filepath.IsAbs(name) {
			return name, nil
		}
		return "", errors.New("not found: " + name)
	}
	var out, errb bytes.Buffer
	code = run([]string{"tick", "--config", cfgFile}, &out, &errb, h)
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("no calls (tick = %d): %s", code, out.String()+errb.String())
	}
	return string(b), out.String() + errb.String(), code
}

// An inactive project gets no merge, unblock or dispatch work: gh is never asked about it,
// and it is said once. The active one is served as before.
func TestTickSkipsAnInactiveProject(t *testing.T) {
	t.Parallel()
	calls, out, code := activeHost(t, `["o/off"]`)
	if code != 0 {
		t.Fatalf("tick = %d: %s", code, out)
	}
	if strings.Contains(strings.ReplaceAll(calls, `"o/off"`, ""), "o/off") {
		t.Errorf("the inactive project was touched:\n%s", calls)
	}
	for _, want := range []string{"api repos/o/on", "issue list -R o/on"} {
		if !strings.Contains(calls, want) {
			t.Errorf("the active project was not served (%q):\n%s", want, calls)
		}
	}
	if n := strings.Count(out, "o/off is inactive in Projects.md: skipped"); n != 1 {
		t.Errorf("%d notices, want one:\n%s", n, out)
	}
	if !strings.Contains(calls, `active {"known":["o/off","o/on"]}`) {
		t.Errorf("bosun did not tell the worklog its projects:\n%s", calls)
	}
}

func TestTickServesEveryProjectWhenNoneIsInactive(t *testing.T) {
	t.Parallel()
	calls, out, code := activeHost(t, `[]`)
	if code != 0 {
		t.Fatalf("tick = %d: %s", code, out)
	}
	for _, want := range []string{"api repos/o/on", "api repos/o/off", "issue list -R o/on", "issue list -R o/off"} {
		if !strings.Contains(calls, want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
	if strings.Contains(out, "inactive") {
		t.Errorf("output:\n%s", out)
	}
}

// The checkbox only narrows: a name the config does not declare is not a project.
func TestTickIgnoresAnInactiveNameTheConfigDoesNotDeclare(t *testing.T) {
	t.Parallel()
	calls, out, code := activeHost(t, `["o/other"]`)
	if code != 0 || strings.Contains(out, "skipped") || !strings.Contains(calls, "api repos/o/off") {
		t.Errorf("tick = %d:\n%s\n%s", code, out, calls)
	}
}

// A worklog that cannot say which projects are off fails the tick before any pass: running them
// would dispatch for a project the developer switched off.
func TestTickFailsClosedWhenProjectsCannotBeRead(t *testing.T) {
	t.Parallel()
	calls, out, code := activeHost(t, "")
	if code != 1 || !strings.Contains(out, "projects:") || strings.Contains(calls, "gh ") {
		t.Errorf("tick = %d:\n%s\n%s", code, out, calls)
	}
}
