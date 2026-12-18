package ritual

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

const token = "ya29.SECRET-TOKEN"

func rit(name, scope string) config.Ritual {
	return config.Ritual{
		Name: name, Scope: scope, Check: []string{name, "check"},
		Action: config.RitualAction{Argv: []string{name, "login"}}, Timeout: config.Duration(time.Second),
	}
}

func TestCheck(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		run     Runner
		due     bool
		why     string
		whyHas  []string
		whyLack []string
	}{
		{name: "exit 0", run: func(context.Context, []string) error { return nil }},
		{
			name: "non-zero exit keeps stderr's first line, never stdout", due: true,
			run: func(context.Context, []string) error {
				return fmt.Errorf("run: %w", &command.ExitError{
					Stdout: []byte(token + "\n"), Stderr: []byte("\n  ERROR:   token   expired \nsecond line\n"),
				})
			},
			why: "check failed: ERROR: token expired", whyLack: []string{token, "second"},
		},
		{
			name: "non-zero exit with no stderr never falls back to stdout", due: true,
			run: func(context.Context, []string) error {
				return &command.ExitError{Stdout: []byte(token)}
			},
			why: "check failed",
		},
		{
			name: "long stderr is cut", due: true,
			run: func(context.Context, []string) error {
				return &command.ExitError{Stderr: []byte(strings.Repeat("x", 500))}
			},
			whyHas: []string{"check failed: xxx", "…"},
		},
		{
			name: "timeout", due: true,
			run: func(ctx context.Context, _ []string) error {
				<-ctx.Done()
				return &command.ExitError{Stderr: []byte("signal: killed"), Stdout: []byte(token)}
			},
			why: "check timed out after 50ms", whyLack: []string{token, "killed"},
		},
		{
			name: "missing binary", due: true,
			run: func(context.Context, []string) error {
				_, err := exec.LookPath("qm-no-such-binary")
				return err
			},
			whyHas: []string{"check did not start: ", "qm-no-such-binary"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := rit("gcloud", "global")
			r.Timeout = config.Duration(50 * time.Millisecond)
			got := Check(context.Background(), tt.run, r)
			if got.Due != tt.due || got.Name != "gcloud" || got.Scope != "global" {
				t.Fatalf("Check = %+v, want due %v", got, tt.due)
			}
			if tt.why != "" && got.Why != tt.why {
				t.Errorf("why = %q, want %q", got.Why, tt.why)
			}
			if tt.due && got.Why == "" || !tt.due && got.Why != "" {
				t.Errorf("why = %q for due %v", got.Why, tt.due)
			}
			for _, s := range tt.whyHas {
				if !strings.Contains(got.Why, s) {
					t.Errorf("why = %q, want it to hold %q", got.Why, s)
				}
			}
			for _, s := range tt.whyLack {
				if strings.Contains(got.Why, s) {
					t.Errorf("why = %q must not hold %q", got.Why, s)
				}
			}
		})
	}
}

func TestCheckAllKeepsOrderAndRunsEach(t *testing.T) {
	t.Parallel()
	rs := []config.Ritual{rit("a", "global"), rit("b", "global"), rit("c", "global")}
	run := func(_ context.Context, argv []string) error {
		if argv[0] == "b" {
			return errors.New("boom")
		}
		return nil
	}
	got := CheckAll(context.Background(), run, rs)
	if len(got) != 3 || got[0].Due || !got[1].Due || got[2].Due || got[1].Name != "b" {
		t.Errorf("states = %+v", got)
	}
	if st := CheckAll(context.Background(), nil, rs[:1]); !st[0].Due {
		t.Errorf("no runner = %+v, want due", st)
	}
}

const base = `---
date: 2026-05-01
---

# Worklog — 2026-05-01

**09:00 UTC:** go

## Objectives

| Objective | Done when | Progress |
|---|---|---|
| a (o/r) | b | ⬜ |

## Next

1. nothing

## ⬜ o/r

### ⬜ What remains

#### ⬜ Waiting

- —

## Process

- —
`

func apply(t *testing.T, src string, rs []config.Ritual, states []State) (string, []string) {
	t.Helper()
	out, ch, err := Apply([]byte(src), note.Renderer{}, rs, states)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := note.Parse(out); err != nil {
		t.Fatalf("the result does not parse: %v\n%s", err, out)
	}
	return string(out), ch
}

func TestApply(t *testing.T) {
	t.Parallel()
	src := base
	if _, err := note.Parse([]byte(src)); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	gcloud, claude := rit("gcloud", "project:acme/infra"), rit("claude", "harness:claude")
	claude.Action = config.RitualAction{Text: "Sign in with the browser."}
	rs := []config.Ritual{gcloud, claude}
	due := func(why string) []State {
		return []State{{Name: "gcloud", Scope: gcloud.Scope, Due: true, Why: why}, {Name: "claude", Scope: claude.Scope}}
	}

	// A fine ritual with no item writes nothing.
	out, ch := apply(t, src, rs, []State{{Name: "gcloud", Scope: gcloud.Scope}, {Name: "claude", Scope: claude.Scope}})
	if out != src || len(ch) != 0 {
		t.Fatalf("fine rituals changed the note: %v\n%s", ch, out)
	}

	// Due: the section is added after Next, with the item.
	out, ch = apply(t, src, rs, due("check failed: expired"))
	n, _ := note.Parse([]byte(out))
	it := n.Item("ritual-gcloud")
	if it == nil || n.Rituals == nil || len(n.Rituals.Items) != 1 || it.Icon != note.Todo.Icon() {
		t.Fatalf("no TODO ritual item:\n%s", out)
	}
	if n.Rituals.Start < n.Next.End || n.Projects[0].Start < n.Rituals.End {
		t.Errorf("Rituals is not between Next and the projects:\n%s", out)
	}
	for _, want := range []string{"gcloud (project:acme/infra): `gcloud login`", "check failed: expired", "^ritual-gcloud"} {
		if !strings.Contains(out, want) {
			t.Errorf("note lacks %q:\n%s", want, out)
		}
	}
	if len(ch) != 1 || ch[0] != "^ritual-gcloud due" {
		t.Errorf("changes = %v", ch)
	}

	// The same state again is idempotent.
	if again, ch := apply(t, out, rs, due("check failed: expired")); again != out || len(ch) != 0 {
		t.Errorf("a second run changed the note: %v\n%s", ch, again)
	}

	// A new reason rewrites the summary, keeping the item open.
	out2, _ := apply(t, out, rs, due("check timed out after 1s"))
	if !strings.Contains(out2, "check timed out after 1s") || strings.Contains(out2, "expired") {
		t.Errorf("summary not rewritten:\n%s", out2)
	}

	// A second due ritual joins the list, with a sentence action.
	both := []State{{Name: "gcloud", Scope: gcloud.Scope, Due: true, Why: "check failed"}, {Name: "claude", Scope: claude.Scope, Due: true, Why: "check failed"}}
	out3, _ := apply(t, out, rs, both)
	n, _ = note.Parse([]byte(out3))
	if len(n.Rituals.Items) != 2 || !strings.Contains(out3, "claude (harness:claude): Sign in with the browser.") {
		t.Errorf("want two items:\n%s", out3)
	}

	// The check passes: the open item closes as DONE, the other stays.
	passes := []State{{Name: "gcloud", Scope: gcloud.Scope}, {Name: "claude", Scope: claude.Scope, Due: true, Why: "check failed"}}
	out4, ch := apply(t, out3, rs, passes)
	n, _ = note.Parse([]byte(out4))
	if g := n.Item("ritual-gcloud"); g.Icon != note.Done.Icon() || !strings.Contains(g.Title, "check passed") {
		t.Errorf("gcloud = %+v:\n%s", g, out4)
	}
	if c := n.Item("ritual-claude"); c.Icon != note.Todo.Icon() {
		t.Errorf("claude = %+v", c)
	}
	if len(ch) != 1 || ch[0] != "^ritual-gcloud done" {
		t.Errorf("changes = %v", ch)
	}
	// Fine again with a DONE item: nothing to write.
	if again, ch := apply(t, out4, rs, passes); again != out4 || len(ch) != 0 {
		t.Errorf("a settled item was rewritten: %v", ch)
	}
	// Due again after DONE: it reopens.
	out5, _ := apply(t, out4, rs, both)
	n, _ = note.Parse([]byte(out5))
	if n.Item("ritual-gcloud").Icon != note.Todo.Icon() || len(n.Rituals.Items) != 2 {
		t.Errorf("not reopened in place:\n%s", out5)
	}
}

func TestApplyKeepsStateOfAnOpenItem(t *testing.T) {
	t.Parallel()
	src := base
	src = strings.Replace(src, "## ⬜ o/r", "## Rituals\n\n- ⏳ gcloud (global): `gcloud login` — old ^ritual-gcloud\n\n## ⬜ o/r", 1)
	g := rit("gcloud", "global")
	out, _ := apply(t, src, []config.Ritual{g}, []State{{Name: "gcloud", Scope: "global", Due: true, Why: "new"}})
	if !strings.Contains(out, "- ⏳ gcloud (global): `gcloud login` — new ^ritual-gcloud") {
		t.Errorf("state or summary wrong:\n%s", out)
	}
}

func TestApplyRefusesAnIdOutsideRituals(t *testing.T) {
	t.Parallel()
	src := strings.Replace(base, "- —\n\n## Process", "- ⬜ x ^ritual-gcloud\n\n## Process", 1)
	_, _, err := Apply([]byte(src), note.Renderer{}, []config.Ritual{rit("gcloud", "global")}, []State{{Name: "gcloud", Scope: "global", Due: true, Why: "w"}})
	if err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("err = %v", err)
	}
}

func TestApplyKeepsAnActionFromBreakingTheLine(t *testing.T) {
	t.Parallel()
	src := base
	g := rit("gcloud", "global")
	g.Action = config.RitualAction{Text: "open the page — then sign in · twice"}
	out, _ := apply(t, src, []config.Ritual{g}, []State{{Name: "gcloud", Scope: "global", Due: true, Why: "a — b"}})
	n, _ := note.Parse([]byte(out))
	if n.Item("ritual-gcloud") == nil {
		t.Errorf("item lost:\n%s", out)
	}
}
