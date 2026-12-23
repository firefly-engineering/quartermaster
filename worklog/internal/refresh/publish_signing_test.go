package refresh

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

const (
	agentRefuses = "Couldn't sign message (signer): agent refused operation"
	agentLost    = "Couldn't sign message (signer): communication with agent failed"
)

// fakeSigner makes jj sign with a program that fails with what the returned file holds, and
// is ssh-keygen while there is no such file. A file starting "once " fails one signature.
// behavior is signing.behavior: "own" has every commit jj makes signed. It is set after the
// worker's commits, which share the config.
func (e *pubEnv) fakeSigner(behavior string) (fail string) {
	e.t.Helper()
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		e.t.Fatal(err)
	}
	dir := e.t.TempDir()
	fail = filepath.Join(dir, "fail")
	signer := filepath.Join(dir, "signer")
	script := `#!/bin/sh
if [ -e '` + fail + `' ]; then
	read -r how line < '` + fail + `'
	if [ "$how" = once ]; then /bin/rm '` + fail + `'; else line="$how $line"; fi
	echo "$line" >&2
	exit 255
fi
exec '` + keygen + `' "$@"
`
	if err := exectest.WriteExecutable(signer, []byte(script)); err != nil {
		e.t.Fatal(err)
	}
	e.editJJConfig("[signing]\n", "[signing]\nbehavior = \""+behavior+"\"\nbackends.ssh.program = \""+signer+"\"\n")
	return fail
}

// editJJConfig replaces old with repl in the jj config the publisher runs with.
func (e *pubEnv) editJJConfig(old, repl string) {
	e.t.Helper()
	for _, kv := range e.env {
		if p, ok := strings.CutPrefix(kv, "JJ_CONFIG="); ok {
			cfg, err := os.ReadFile(p)
			if err != nil {
				e.t.Fatal(err)
			}
			if !strings.Contains(string(cfg), old) {
				e.t.Fatalf("no %q in the jj config", old)
			}
			e.write(p, strings.Replace(string(cfg), old, repl, 1))
		}
	}
}

// A publish the agent would not sign is held, whether at `jj sign` or at an earlier step that
// makes a commit: the record stays awaiting, nothing is pushed, and it is published once the
// agent signs.
func TestPublishHeldUntilTheAgentSigns(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		behavior, message, line string
	}{
		"sign":                {"drop", "feat", agentRefuses},
		"sign, lost":          {"drop", "feat", agentLost},
		"the message rewrite": {"own", "feat\n\nfixes #9", agentRefuses},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnv(t)
			e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
			e.do(e.jj, "", "-R", e.ws, "describe", "-r", "feat", "-m", c.message)
			e.report(Change{Bookmark: "feat", Title: "feat: a", Body: "b"})
			fail := e.fakeSigner(c.behavior)
			e.write(fail, c.line+"\n")

			for range 2 {
				_, skipped := e.v.run(e.rec)
				if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "publish held: signing failed: "+c.line) {
					t.Fatalf("skipped %+v", skipped)
				}
				r := e.v.get("r-7")
				if r.State != note.InProgress || r.Publish != record.PublishAwaiting || len(r.Branches) != 0 {
					t.Fatalf("record %+v", r)
				}
				if e.originHas("feat") != "" || len(e.gh.prs) != 0 {
					t.Fatal("a held run was pushed")
				}
			}
			// `worklog publish` holds too.
			if _, err := e.rec.PublishOne(t.Context(), e.v.get("r-7"), nil, false); err == nil || !strings.Contains(err.Error(), "publish held") {
				t.Fatalf("publish: %v", err)
			}

			if err := os.Remove(fail); err != nil {
				t.Fatal(err)
			}
			applied, skipped := e.v.run(e.rec)
			if len(applied) != 1 || applied[0].To != "IN_REVIEW" {
				t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
			}
			if got := e.originHas("feat"); got == "" || !e.signed(got) {
				t.Errorf("origin's feat %q is missing or unsigned", got)
			}
		})
	}
}

// One lost connection is tried again within the publish.
func TestPublishRetriesALostSigningAgent(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(Change{Bookmark: "feat", Title: "feat: a", Body: "b"})
	fail := e.fakeSigner("drop")
	e.write(fail, "once "+agentLost+"\n")
	applied, skipped := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].To != "IN_REVIEW" || len(skipped) != 0 {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	if _, err := os.Stat(fail); !os.IsNotExist(err) {
		t.Errorf("the signer never failed: %v", err)
	}
}

// A signature that fails for a missing key is refused, not held.
func TestPublishRefusesAMissingKey(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(Change{Bookmark: "feat", Title: "feat: a", Body: "b"})
	e.editJJConfig("key = \"", "key = \"/nonexistent")
	applied, _ := e.v.run(e.rec)
	if !slices.ContainsFunc(applied, func(a Applied) bool { return a.To == "WAITING" }) {
		t.Fatalf("applied %+v", applied)
	}
	if r := e.v.get("r-7"); r.Publish != record.PublishRefused || !strings.HasPrefix(r.Summary, "publish refused: sign: ") {
		t.Errorf("record %+v", r)
	}
}
