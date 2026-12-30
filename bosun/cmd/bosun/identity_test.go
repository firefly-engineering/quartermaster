package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/identity/identitytest"
	"github.com/firefly-engineering/quartermaster/skills"
)

// TestTickIdentities: each owner's repos and issues are listed with the gh configuration directory of its
// identity, and with no token of the environment's; a project with none runs gh as it always did; and an
// identity with no login fails its own project, in an event that names it, gh never run for it. The rate-limit
// budget of each is read once, as itself.
func TestTickIdentities(t *testing.T) {
	t.Parallel()
	bin, home, root := t.TempDir(), t.TempDir(), t.TempDir()
	log := filepath.Join(bin, "calls")
	for _, repo := range []string{"acme/app", "beta/app"} {
		if err := os.MkdirAll(filepath.Join(root, repo), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	work, other := identitytest.LoggedIn(t, "work"), identitytest.LoggedIn(t, "other")
	gone := filepath.Join(home, "gone")

	paths := map[string]string{}
	script := func(name, body string) {
		paths[name] = filepath.Join(bin, name)
		if err := exectest.WriteScript(paths[name], body); err != nil {
			t.Fatal(err)
		}
	}
	script("gh", `if [ "$1 $2" = "api -i" ]; then shift 2; set -- api "$@"; printf 'HTTP/2.0 200 OK\r\n\r\n'; fi
if [ "$1 $2" = "auth token" ]; then echo gho_SECRET; exit; fi
echo "gh dir=$GH_CONFIG_DIR token=$GH_TOKEN $*" >> `+log+`
case "$*" in
  "api rate_limit") echo '{"resources":{"core":{"limit":5000,"remaining":4000,"reset":1800000000}}}' ;;
  "repo list acme "*) echo '[{"nameWithOwner":"acme/app"}]' ;;
  "repo list beta "*) echo '[{"nameWithOwner":"beta/app"}]' ;;
  "api --paginate search/issues?"*) echo '{"total_count":0,"items":[]}' ;;
  "issue list "*) echo '[]' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac`)
	who := func(name, dir string) string {
		return fmt.Sprintf(`"identity":{"name":%q,"gh_config_dir":%q}`, name, dir)
	}
	script("worklog", `echo "worklog $*" >> `+log+`
case "$*" in
  *" projects {}") echo '{"projects":[{"repo":"acme/*",`+who("work", work.GHConfigDir)+`},{"repo":"beta/*",`+who("other", other.GHConfigDir)+`},{"repo":"lost/app",`+who("lost", gone)+`}]}' ;;
  *) echo '{}' ;;
esac`)
	h := testHost(home)
	h.environ = []string{"PATH=/usr/bin:/bin", "GH_TOKEN=tok_SECRET"}
	h.isDir = isDir
	h.lookPath = func(name string) (string, error) {
		if p, ok := paths[name]; ok {
			return p, nil
		}
		return "", errors.New("not found: " + name)
	}
	tiers, err := skills.Tiers()
	if err != nil {
		t.Fatal(err)
	}
	toml := "[dispatch]\nmax = 4\n[projects]\nroot = \"" + root + "\"\n"
	for _, repo := range []string{"acme/*", "beta/*", "lost/app", "mine/app"} {
		toml += "[projects.\"" + repo + "\".dispatch]\ntier = \"" + tiers[0] + "\"\nmax = 1\n"
	}
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h)
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := string(b)
	if code == 0 || !strings.Contains(errb.String(), "identity lost") || strings.Contains(errb.String(), "acme") || strings.Contains(errb.String(), "beta") {
		t.Errorf("tick = %d, want lost/app's failure alone:\n%s", code, &errb)
	}
	for _, want := range []string{
		"gh dir=" + work.GHConfigDir + " token= repo list acme ",
		"gh dir=" + other.GHConfigDir + " token= repo list beta ",
		"gh dir= token=tok_SECRET issue list -R mine/app ",
		"gh dir=" + work.GHConfigDir + " token= api rate_limit\n",
		"gh dir=" + other.GHConfigDir + " token= api rate_limit\n",
		"gh dir= token=tok_SECRET api rate_limit\n",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
	if n := strings.Count(calls, "api rate_limit\n"); n != 3 {
		t.Errorf("%d budget reads, want one for each identity with a login:\n%s", n, calls)
	}
	event := false
	for line := range strings.Lines(calls) {
		if !strings.HasPrefix(line, "gh ") {
			event = event || strings.Contains(line, `"repo":"lost/app"`) && strings.Contains(line, "identity lost")
			continue
		}
		if strings.HasSuffix(line, " api rate_limit\n") {
			continue
		}
		dir := ""
		switch {
		case strings.Contains(line, "acme"):
			dir = work.GHConfigDir
		case strings.Contains(line, "beta"):
			dir = other.GHConfigDir
		case strings.Contains(line, "lost/"):
			t.Errorf("gh ran for a project whose identity has no login: %s", line)
		}
		if !strings.HasPrefix(line, "gh dir="+dir+" ") {
			t.Errorf("want gh's directory to be %q: %s", dir, line)
		}
	}
	if !event {
		t.Errorf("no event of lost/app names its identity:\n%s", calls)
	}
	for _, owner := range []string{"acme", "beta"} {
		if !strings.Contains(calls, "search/issues?") || !strings.Contains(calls, "user%3A"+owner) {
			t.Errorf("the issues of %s were not listed:\n%s", owner, calls)
		}
	}
	if strings.Contains(out.String()+errb.String(), "SECRET") {
		t.Errorf("a token was printed:\n%s%s", &out, &errb)
	}
}
