package ritual

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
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

const date = "2026-05-01"

// vault is a vault of records for Apply to write in one mutation each.
type vault struct {
	t     *testing.T
	store *record.Store
}

func newVault(t *testing.T) *vault {
	t.Helper()
	return &vault{t: t, store: &record.Store{Engine: &engine.Engine{Repo: t.TempDir()}}}
}

// apply runs Apply in one mutation.
func (v *vault) apply(rs []config.Ritual, states []State) []string {
	v.t.Helper()
	var ch []string
	_, err := v.store.Mutate(v.t.Context(), date, "rituals", func(tx *record.Tx) (string, error) {
		var err error
		ch, err = Apply(tx, date, rs, states, func(id string) string { return "obsidian://run?item=" + id })
		return "rituals", err
	})
	if err != nil {
		v.t.Fatal(err)
	}
	return ch
}

func (v *vault) get(id string) *record.Record {
	v.t.Helper()
	r, err := v.store.Get(id)
	if err != nil {
		v.t.Fatal(err)
	}
	return r
}

// file is record id's file, "" when it has none.
func (v *vault) file(id string) string {
	b, _ := os.ReadFile(v.store.Path(id))
	return string(b)
}

func TestApply(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	gcloud, claude := rit("gcloud", "project:acme/infra"), rit("claude", "harness:claude")
	claude.Action = config.RitualAction{Text: "Sign in with the browser."}
	rs := []config.Ritual{gcloud, claude}
	due := func(why string) []State {
		return []State{{Name: "gcloud", Scope: gcloud.Scope, Due: true, Why: why}, {Name: "claude", Scope: claude.Scope}}
	}

	// A fine ritual with no record writes nothing.
	if ch := v.apply(rs, []State{{Name: "gcloud", Scope: gcloud.Scope}, {Name: "claude", Scope: claude.Scope}}); len(ch) != 0 || v.file("ritual-gcloud") != "" {
		t.Fatalf("fine rituals wrote: %v", ch)
	}

	// Due: a TODO record of kind ritual, with a ▶ for an argv action.
	ch := v.apply(rs, due("check failed: expired"))
	r := v.get("ritual-gcloud")
	if r.Kind != record.KindRitual || r.State != note.Todo || r.Summary != "check failed: expired" || r.Created != date ||
		r.Title != "gcloud (project:acme/infra): `gcloud login`" || r.Run != "obsidian://run?item=ritual-gcloud" {
		t.Fatalf("record %+v", r)
	}
	if len(ch) != 1 || ch[0] != "ritual-gcloud due" {
		t.Errorf("changes = %v", ch)
	}

	// The same state again is idempotent.
	first := v.file("ritual-gcloud")
	if ch := v.apply(rs, due("check failed: expired")); v.file("ritual-gcloud") != first || len(ch) != 0 {
		t.Errorf("a second run changed the record: %v", ch)
	}

	// A new reason rewrites the summary, keeping the record open.
	v.apply(rs, due("check timed out after 1s"))
	if r := v.get("ritual-gcloud"); r.Summary != "check timed out after 1s" || r.State != note.Todo {
		t.Errorf("summary not rewritten: %+v", r)
	}

	// A second due ritual gets its own record, a sentence action having no ▶.
	both := []State{{Name: "gcloud", Scope: gcloud.Scope, Due: true, Why: "check failed"}, {Name: "claude", Scope: claude.Scope, Due: true, Why: "check failed"}}
	v.apply(rs, both)
	if c := v.get("ritual-claude"); c.Title != "claude (harness:claude): Sign in with the browser." || c.Run != "" || c.Kind != record.KindRitual {
		t.Errorf("claude = %+v", c)
	}

	// The check passes: the open record closes as DONE, the other stays.
	passes := []State{{Name: "gcloud", Scope: gcloud.Scope}, {Name: "claude", Scope: claude.Scope, Due: true, Why: "check failed"}}
	ch = v.apply(rs, passes)
	if g := v.get("ritual-gcloud"); g.State != note.Done || g.Summary != "check passed" || g.Closed != date {
		t.Errorf("gcloud = %+v", g)
	}
	if c := v.get("ritual-claude"); c.State != note.Todo {
		t.Errorf("claude = %+v", c)
	}
	if len(ch) != 1 || ch[0] != "ritual-gcloud done" {
		t.Errorf("changes = %v", ch)
	}
	// Fine again with a DONE record: nothing to write.
	done := v.file("ritual-gcloud")
	if ch := v.apply(rs, passes); v.file("ritual-gcloud") != done || len(ch) != 0 {
		t.Errorf("a settled record was rewritten: %v", ch)
	}
	// Due again after DONE: it reopens, in place.
	v.apply(rs, both)
	if g := v.get("ritual-gcloud"); g.State != note.Todo || g.Closed != "" {
		t.Errorf("not reopened: %+v", g)
	}
	// A DROPPED one is the developer's to reopen.
	if _, err := v.store.Update(t.Context(), date, "test", "ritual-gcloud", func(r *record.Record) error {
		return r.Move(note.Dropped, "not mine", date)
	}); err != nil {
		t.Fatal(err)
	}
	if ch := v.apply(rs, both); v.get("ritual-gcloud").State != note.Dropped || slices.ContainsFunc(ch, func(c string) bool { return strings.HasPrefix(c, "ritual-gcloud") }) {
		t.Errorf("a dropped record was reopened: %v", ch)
	}
}

func TestApplyKeepsStateOfAnOpenRecord(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	g := rit("gcloud", "global")
	v.apply([]config.Ritual{g}, []State{{Name: "gcloud", Scope: "global", Due: true, Why: "old"}})
	if _, err := v.store.Update(t.Context(), date, "test", "ritual-gcloud", func(r *record.Record) error {
		r.State, r.Summary = note.Waiting, "old"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	v.apply([]config.Ritual{g}, []State{{Name: "gcloud", Scope: "global", Due: true, Why: "new"}})
	if r := v.get("ritual-gcloud"); r.State != note.Waiting || r.Summary != "new" {
		t.Errorf("state or summary wrong: %+v", r)
	}
}

func TestApplyRefusesAnIdOfAnotherKind(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	if _, err := v.store.Create(t.Context(), date, "test", &record.Record{ID: "ritual-gcloud", Kind: record.KindAction, Title: "x"}); err != nil {
		t.Fatal(err)
	}
	_, err := v.store.Mutate(t.Context(), date, "rituals", func(tx *record.Tx) (string, error) {
		_, err := Apply(tx, date, []config.Ritual{rit("gcloud", "global")}, []State{{Name: "gcloud", Scope: "global", Due: true, Why: "w"}}, nil)
		return "rituals", err
	})
	if err == nil || !strings.Contains(err.Error(), "kind") {
		t.Errorf("err = %v", err)
	}
}

func TestApplyKeepsAnActionOnOneLine(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	g := rit("gcloud", "global")
	g.Action = config.RitualAction{Text: "open the page\n  then sign in"}
	v.apply([]config.Ritual{g}, []State{{Name: "gcloud", Scope: "global", Due: true, Why: "a — b"}})
	if r := v.get("ritual-gcloud"); r.Title != "gcloud (global): open the page then sign in" {
		t.Errorf("title %q", r.Title)
	}
}
