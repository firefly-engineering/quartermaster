package run

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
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
			e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "b"})
			fail := e.fakeSigner(c.behavior)
			e.write(fail, c.line+"\n")

			wantReason := "signing failed: " + c.line
			wantSummary := HeldPrefix + " " + wantReason
			wantHeld := []Skipped{{Item: "r-7", Reason: wantReason}}
			for i := range 2 {
				before := e.v.all()
				got := e.v.settle(e.rec)
				if !slices.Equal(got.held, wantHeld) {
					t.Fatalf("refresh %d: held %+v, want %+v", i+1, got.held, wantHeld)
				}
				if len(got.skipped) != 1 || !strings.Contains(got.skipped[0].Reason, wantSummary) {
					t.Fatalf("refresh %d: skipped %+v", i+1, got.skipped)
				}
				if i == 0 {
					if len(got.applied) != 1 || !got.changed {
						t.Fatalf("first refresh: applied %+v, changed %v", got.applied, got.changed)
					}
				} else {
					if len(got.applied) != 0 || got.changed || e.v.all() != before {
						t.Fatalf("second refresh: applied %+v, changed %v", got.applied, got.changed)
					}
				}
				r := e.v.get("r-7")
				if r.State != note.InProgress || r.Phase != record.PhaseAwaiting || r.Summary != wantSummary || len(r.Branches) != 0 {
					t.Fatalf("refresh %d: record %+v", i+1, r)
				}
				if e.originHas("feat") != "" || len(e.gh.prs) != 0 {
					t.Fatal("a held run was pushed")
				}
			}
			// `worklog publish` holds too.
			_, err := e.v.publish(e.rec, false)
			if err == nil || !strings.Contains(err.Error(), "publish held") {
				t.Fatalf("publish: %v", err)
			}

			if err := os.Remove(fail); err != nil {
				t.Fatal(err)
			}
			got := e.v.settle(e.rec)
			if len(got.held) != 0 {
				t.Fatalf("after unlock: held %+v", got.held)
			}
			if len(got.applied) != 1 || got.applied[0].To != "IN_REVIEW" {
				t.Fatalf("applied %+v\nskipped %+v", got.applied, got.skipped)
			}
			if r := e.v.get("r-7"); r.PR != prURL(1) || r.Summary != "in review: r#1" {
				t.Errorf("after publish: pr %q, summary %q", r.PR, r.Summary)
			}
			if got := e.originHas("feat"); got == "" || !e.signed(got) {
				t.Errorf("origin's feat %q is missing or unsigned", got)
			}
		})
	}
}

// A hold is kept on the record with why and since when, and becomes the developer's once it lasted longer
// than HeldAfter, in one write, and no longer is once HeldAfter is raised past it; a publish that signs ends it.
func TestPublishHeldTooLongWaitsOnTheDeveloper(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "b"})
	fail := e.fakeSigner("drop")
	e.write(fail, agentRefuses+"\n")
	e.rec.HeldAfter = 20 * time.Minute
	start := time.Date(2026, 12, 24, 10, 0, 0, 0, time.Local)
	const since = "2026-12-24 10:00:00"
	for _, step := range []struct {
		after          time.Duration
		line, why      string
		writes, onThem bool
	}{
		{0, agentRefuses, "the signing agent refused to sign", true, false},
		{10 * time.Minute, agentRefuses, "the signing agent refused to sign", false, false},
		{15 * time.Minute, agentLost, "the signing agent could not be reached", true, false}, // the same hold
		{20 * time.Minute, agentLost, "the signing agent could not be reached", false, false},
		{21 * time.Minute, agentLost, "the signing agent could not be reached", true, true},
		{90 * time.Minute, agentLost, "the signing agent could not be reached", false, true},
	} {
		e.v.store.Now = func() time.Time { return start.Add(step.after) }
		e.write(fail, step.line+"\n")
		got := e.v.settle(e.rec)
		r := e.v.get("r-7")
		if len(got.held) != 1 || got.changed != step.writes || r.HeldReason != step.why || r.HeldSince != since || r.State != note.InProgress ||
			r.HoldOverdue != step.onThem || r.WaitsOnDeveloper() != step.onThem || (r.WaitingSince == since) != step.onThem {
			t.Fatalf("after %s: changed %v, held %+v, record %+v", step.after, got.changed, got.held, r)
		}
	}
	for _, step := range []struct {
		held   time.Duration
		onThem bool
	}{{2 * time.Hour, false}, {20 * time.Minute, true}} {
		e.rec.HeldAfter = step.held
		got := e.v.settle(e.rec)
		if r := e.v.get("r-7"); !got.changed || r.HeldSince != since || r.HoldOverdue != step.onThem || (r.WaitingSince == since) != step.onThem {
			t.Fatalf("held_after changed to %s: changed %v, record %+v", step.held, got.changed, r)
		}
	}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	e.v.settle(e.rec)
	if r := e.v.get("r-7"); r.State != note.InReview || r.HeldReason != "" || r.HeldSince != "" || r.HoldOverdue || r.WaitingSince != "" {
		t.Errorf("once signed: %+v", r)
	}
}

// A publish that fails before its signature leaves the hold; one that fails after it ends the hold, though
// it is not published yet.
func TestPublishPastTheSignatureEndsTheHold(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "b"})
	fail := e.fakeSigner("drop")
	e.write(fail, agentRefuses+"\n")
	e.rec.HeldAfter = time.Nanosecond
	e.v.settle(e.rec)
	e.v.store.Now = func() time.Time { return time.Now().Add(time.Hour) }
	e.v.settle(e.rec)
	if r := e.v.get("r-7"); !r.HoldOverdue {
		t.Fatalf("not overdue: %+v", r)
	}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}

	noGH := e.rec
	setGH(&noGH, nil)
	if got := e.v.settle(noGH); got.changed || !e.v.get("r-7").HoldOverdue {
		t.Fatalf("a failure before the signature: changed %v, %+v", got.changed, e.v.get("r-7"))
	}
	// Nor does a new report's: nothing was learned of the agent.
	was := e.v.get("r-7")
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a, again", Body: "b"})
	e.v.settle(noGH)
	if r := e.v.get("r-7"); r.Report == was.Report || r.HeldSince != was.HeldSince || r.HeldReason != was.HeldReason || !r.HoldOverdue || !r.WaitsOnDeveloper() {
		t.Fatalf("a new report that fails before the signature: %+v", r)
	}

	noPush := e.rec
	git := e.rec.as("o/r").Git
	setGit(&noPush, func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "push") {
			return nil, errors.New("no route to host")
		}
		return git(ctx, args...)
	})
	got := e.v.settle(noPush)
	r := e.v.get("r-7")
	if len(got.held) != 0 || !got.changed || r.HeldSince != "" || r.HoldOverdue || r.Gate != "" || r.Phase != record.PhaseAwaiting || r.Summary != releasedSummary {
		t.Fatalf("a push that fails: held %+v, record %+v", got.held, r)
	}
	// Next second, so re-signing the commits does not recreate ones that already exist, which jj refuses.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	if got := e.v.settle(noPush); got.changed {
		t.Errorf("the same failure wrote again: applied %+v, skipped %+v", got.applied, got.skipped)
	}
}

// One lost connection is tried again within the publish.
func TestPublishRetriesALostSigningAgent(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "b"})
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
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "b"})
	e.editJJConfig("key = \"", "key = \"/nonexistent")
	applied, _ := e.v.run(e.rec)
	if !slices.ContainsFunc(applied, func(a Applied) bool { return a.To == "WAITING" }) {
		t.Fatalf("applied %+v", applied)
	}
	if r := e.v.get("r-7"); r.Phase != record.PhaseRefused || !strings.HasPrefix(r.Summary, "publish refused: sign: ") {
		t.Errorf("record %+v", r)
	}
}

// An already-awaiting record gets its summary updated once when held, updated again if the hold
// reason changes, left untouched on a repeat with the same reason, and replaced on refusal.
func TestPublishHeldUpdatesSummaryOncePerReason(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "b"})

	// Apply the report first with no publisher configured so the record is already awaiting with
	// the worker's summary ("done").
	noPub := e.rec
	noPub.Publish = nil
	if applied, _ := e.v.run(noPub); len(applied) != 1 || e.v.get("r-7").Summary != "done" {
		t.Fatalf("seed awaiting: applied %+v, record %+v", applied, e.v.get("r-7"))
	}

	fail := e.fakeSigner("drop")
	e.write(fail, agentRefuses+"\n")

	// First held refresh: writes the hold summary.
	got := e.v.settle(e.rec)
	if want := []Skipped{{Item: "r-7", Reason: "signing failed: " + agentRefuses}}; !slices.Equal(got.held, want) {
		t.Fatalf("held %+v, want %+v", got.held, want)
	}
	if len(got.applied) != 1 || got.applied[0].Publish != "held" || !got.changed {
		t.Fatalf("first hold: applied %+v, changed %v", got.applied, got.changed)
	}
	if got, want := e.v.get("r-7").Summary, HeldPrefix+" signing failed: "+agentRefuses; got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}

	// Second held refresh with the same reason: nothing changes in the vault, still reported held.
	before := e.v.all()
	got = e.v.settle(e.rec)
	if len(got.held) != 1 {
		t.Fatalf("second hold: held %+v", got.held)
	}
	if len(got.applied) != 0 || got.changed || e.v.all() != before {
		t.Fatalf("second hold: applied %+v, changed %v", got.applied, got.changed)
	}

	// Reworded by hand, it stays so while the reason does.
	if _, err := e.v.store.Update(t.Context(), date, "test", "r-7", func(r *record.Record) error {
		r.SetSummary("unlock the screen")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got = e.v.settle(e.rec); len(got.held) != 1 || len(got.applied) != 0 || e.v.get("r-7").Summary != "unlock the screen" {
		t.Fatalf("reworded: held %+v, applied %+v, summary %q", got.held, got.applied, e.v.get("r-7").Summary)
	}

	// A publish that fails for another cause in between, written by `worklog publish`, leaves it too.
	broken := e.rec
	setGH(&broken, nil)
	if applied, err := e.v.publish(broken, false); err == nil || len(applied) != 1 || applied[0].Publish != PublishAwaiting {
		t.Fatalf("failed publish: applied %+v, %v", applied, err)
	}
	if got = e.v.settle(e.rec); len(got.held) != 1 || len(got.applied) != 0 || e.v.get("r-7").Summary != "unlock the screen" {
		t.Fatalf("held after a failed publish: held %+v, applied %+v, summary %q", got.held, got.applied, e.v.get("r-7").Summary)
	}

	// Different signing failure reason: summary updates once, repeat writes nothing.
	e.write(fail, agentLost+"\n")
	got = e.v.settle(e.rec)
	if len(got.applied) != 1 || !got.changed {
		t.Fatalf("new reason: applied %+v, changed %v", got.applied, got.changed)
	}
	if got, want := e.v.get("r-7").Summary, HeldPrefix+" signing failed: "+agentLost; got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
	got = e.v.settle(e.rec)
	if len(got.applied) != 0 || got.changed {
		t.Fatalf("repeat new reason: applied %+v, changed %v", got.applied, got.changed)
	}

	// Refusal replaces the held summary and clears Held.
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	e.editJJConfig("key = \"", "key = \"/nonexistent")
	got = e.v.settle(e.rec)
	if len(got.held) != 0 {
		t.Fatalf("after refusal: held %+v", got.held)
	}
	if len(got.applied) != 1 || got.applied[0].To != "WAITING" {
		t.Fatalf("refusal: applied %+v", got.applied)
	}
	if r := e.v.get("r-7"); r.Phase != record.PhaseRefused || !strings.HasPrefix(r.Summary, RefusedPrefix+" sign: ") {
		t.Errorf("record after refusal %+v", r)
	}
}

// None of the jj commands that make a published commit carry signing.behavior=drop, as those on the
// copies that look for conflicts do (conflict.go): the publisher keeps the developer's
// signing config for every step, including publisher repo creation, formatting, rewriting, and
// signing.
func TestPublishNeverDropsSigning(t *testing.T) {
	t.Parallel()
	for _, jjProject := range []bool{true, false} {
		name := map[bool]string{true: "jj", false: "git"}[jjProject]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnvOf(t, jjProject)
			e.pol.Format = []string{"true"}
			if jjProject {
				e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
			} else {
				e.gitCommit("main", "feat", map[string]string{"a.txt": "a\n"})
			}
			e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "b"})

			origJJ := e.rec.as("o/r").JJ
			calls := 0
			setJJ(&e.rec, func(ctx context.Context, args ...string) ([]byte, error) {
				calls++
				for _, a := range args {
					if strings.Contains(a, "signing.behavior") {
						t.Errorf("publisher jj command overrides signing.behavior: %q", args)
					}
				}
				return origJJ(ctx, args...)
			})

			applied, skipped := e.v.run(e.rec)
			if len(applied) != 1 || applied[0].To != "IN_REVIEW" || len(skipped) != 0 {
				t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
			}
			if calls == 0 {
				t.Fatal("expected publisher to run jj")
			}
			if got := e.originHas("feat"); got == "" || !e.signed(got) {
				t.Errorf("origin's feat %q is missing or unsigned", got)
			}
		})
	}
}

// A held run whose next step needs no signature is held no longer, and is not said to be signed when that
// step fails.
func TestHoldEndsWithAStepThatNeedsNoSignature(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "b"})
	e.write(e.fakeSigner("drop"), agentRefuses+"\n")
	e.v.settle(e.rec)
	if r := e.v.get("r-7"); r.HeldSince == "" {
		t.Fatalf("not held: %+v", r)
	}
	reviewed := e.rec // its reviewer cannot be dispatched
	reviewed.Stages = func(string) config.Stages { return config.Stages{Review: &config.ReviewStage{}} }
	reviewed.Review = func(context.Context, dispatch.ReviewRun) (string, error) { return "", errors.New("no slot") }
	e.v.settle(reviewed)
	if r := e.v.get("r-7"); r.HeldSince != "" || r.Summary != unheldSummary {
		t.Errorf("record %+v", r)
	}
}
