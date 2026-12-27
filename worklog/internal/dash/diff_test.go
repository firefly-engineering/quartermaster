package dash

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

const refusedFile = `---
state: WAITING
kind: issue
title: Changes the CI
repo: acme/web
summary: "publish refused: deny: ci.yml matches the deny glob ci*"
ws: /ws/web-1
phase: refused
gate: deny
refusal: {count: 1, paths: [{path: ci.yml, added: 6, removed: 0}], base: "12", head: "%HEAD%"}
---
`

// The detail of a refused run asks its question and shows the diff once it is read, again for
// another refusal; the menu and the confirmation ask the same.
func TestRefusedRunShowsItsDiff(t *testing.T) {
	t.Parallel()
	o, vault := fixture(t)
	write := func(head string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(vault, "items", "web-1.md"), []byte(strings.Replace(refusedFile, "%HEAD%", head, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("34")
	o.Width, o.Height = 300, 60
	o.Invocable = func() error { return nil }
	o.Diff = func(_ context.Context, r *record.Record) ([]string, error) {
		if r.Refusal.Head == "56" {
			return nil, errors.New("no\x1b[2J checkout")
		}
		return []string{"+a step of " + r.Refusal.Head}, nil
	}
	m := started(t, o)
	on(t, m, "web-1")
	const question = "This run changed 1 file agents may not change without you: ci.yml (+6 -0)."
	typed(m, "a")
	shows(t, m, question, "1 send back")
	typed(m, "2")
	shows(t, m, "publish anyway web-1?", question, "Publish anyway opens the PR", "past the deny, size, review gates")
	typed(m, "esc")

	cmd := typed(m, "enter")
	shows(t, m, "== It asks ==", question, "being read", "matches the deny glob")
	if cmd == nil {
		t.Fatal("no diff is read")
	}
	m.Update(cmd())
	shows(t, m, "+a step of 34")
	lacks(t, m, "being read")

	m.took(m.read(""))
	if m.readDiff() != nil {
		t.Error("the same refusal's diff is read again")
	}
	write("56")
	m.took(m.read(""))
	if cmd = m.readDiff(); cmd == nil {
		t.Fatal("another refusal's diff is not read")
	}
	m.Update(cmd())
	shows(t, m, "the diff cannot be shown: no\uFFFD[2J checkout")
	lacks(t, m, "+a step")

	if err := os.WriteFile(filepath.Join(vault, "items", "web-1.md"), []byte("---\nstate: IN_PROGRESS\nkind: issue\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.Update(m.read(""))
	lacks(t, m, "What it changed there")
}

// Quitting ends the read under way, and waits for it.
func TestQuittingEndsTheDiff(t *testing.T) {
	t.Parallel()
	o, vault := fixture(t)
	if err := os.WriteFile(filepath.Join(vault, "items", "web-1.md"), []byte(refusedFile), 0o600); err != nil {
		t.Fatal(err)
	}
	ended := false
	o.Diff = func(ctx context.Context, _ *record.Record) ([]string, error) {
		<-ctx.Done()
		ended = true
		return nil, ctx.Err()
	}
	m := started(t, o)
	on(t, m, "web-1")
	typed(m, "enter")
	m.stopDiffs()
	if !ended {
		t.Error("the read goes on")
	}
}
