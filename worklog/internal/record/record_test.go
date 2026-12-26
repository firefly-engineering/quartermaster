package record

import (
	"errors"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// obsidian is a record as the developer left it after editing in Obsidian: keys reordered,
// strings quoted and not, a property of their own, a comment, a block list, a date.
const obsidian = `---
title: "Fix: the thing"
state: IN_PROGRESS
cssclasses:
  - wide
repo: o/r
# why this is next
next: 2
labels:
  - bug
  - 'p1'
ref: o/r#7
created: 2026-12-19
rating: 4.50
status-emoji: "🔧"
summary: 'it''s quoted'
---

Notes the developer wrote.
`

func TestRoundTripUntouchedIsByteIdentical(t *testing.T) {
	t.Parallel()
	r, err := Parse("r-7", []byte(obsidian))
	if err != nil {
		t.Fatal(err)
	}
	if r.State != note.InProgress || r.Title != "Fix: the thing" || r.Next != 2 || r.Summary != "it's quoted" ||
		len(r.Labels) != 2 || r.Labels[1] != "p1" || r.Ref.N != 7 || r.Created != "2026-12-19" {
		t.Fatalf("%+v", r)
	}
	got, err := r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != obsidian {
		t.Errorf("round trip changed the file:\n%s", got)
	}
}

func TestEditKeepsUnknownKeysOrderAndComments(t *testing.T) {
	t.Parallel()
	r, err := Parse("r-7", []byte(obsidian))
	if err != nil {
		t.Fatal(err)
	}
	r.State = note.InReview
	r.PR = "https://github.com/o/r/pull/9"
	r.Next = 0
	r.Closed = "2026-12-20"
	got, err := r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	want := `---
title: "Fix: the thing"
state: IN_REVIEW
cssclasses:
  - wide
repo: o/r
labels:
  - bug
  - 'p1'
ref: o/r#7
created: 2026-12-19
rating: 4.50
status-emoji: "\U0001F527"
summary: 'it''s quoted'
pr: https://github.com/o/r/pull/9
closed: 2026-12-20
---

Notes the developer wrote.
`
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	back, err := Parse("r-7", got)
	if err != nil || back.State != note.InReview || back.Next != 0 || back.Closed != "2026-12-20" {
		t.Errorf("%+v %v", back, err)
	}
}

func TestNewRecordWritesKeysInOrderAndReadsBack(t *testing.T) {
	t.Parallel()
	r := &Record{ID: "r-7", State: note.Todo, Kind: KindIssue, Title: "123", Repo: "o/r", Ref: ref(t, "o/r#7"), Labels: []string{"a", "true"},
		Next: 1, Created: "2026-12-19", Summary: "yes", Done: true, Body: "hello\n"}
	got, err := r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	want := `---
state: TODO
kind: issue
title: "123"
repo: o/r
ref: o/r#7
labels:
  - a
  - "true"
summary: yes
next: 1
created: 2026-12-19
done: true
---
hello
`
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	back, err := Parse("r-7", got)
	if err != nil {
		t.Fatal(err)
	}
	if back.Title != "123" || back.Summary != "yes" || back.Labels[1] != "true" || !back.Done || back.Kind != KindIssue || back.Created != "2026-12-19" {
		t.Errorf("%+v", back)
	}
}

func TestParseRefusals(t *testing.T) {
	t.Parallel()
	for name, src := range map[string]string{
		"no frontmatter":  "just text\n",
		"never closes":    "---\nstate: TODO\n",
		"no state":        "---\ntitle: x\n---\n",
		"bad state":       "---\nstate: NOPE\n---\n",
		"bad ref":         "---\nstate: TODO\nref: nonsense\n---\n",
		"bad next":        "---\nstate: TODO\nnext: soon\n---\n",
		"zero next":       "---\nstate: TODO\nnext: 0\n---\n",
		"bad kind":        "---\nstate: TODO\nkind: chore\n---\n",
		"bad done":        "---\nstate: TODO\ndone: maybe\n---\n",
		"not a mapping":   "---\n- a\n---\n",
		"labels nonlist":  "---\nstate: TODO\nlabels:\n  - [a]\n---\n",
		"unparseable yml": "---\nstate: [\n---\n",
	} {
		if _, err := Parse("x", []byte(src)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	if _, err := Parse("X", []byte("---\nstate: TODO\n---\n")); !errors.Is(err, ErrBadID) {
		t.Errorf("bad id: %v", err)
	}
}

func TestCRLFKeepsItsLineEnds(t *testing.T) {
	t.Parallel()
	src := "---\r\nstate: TODO\r\n---\r\nbody\r\n"
	r, err := Parse("x", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := r.Bytes(); string(got) != src {
		t.Errorf("untouched: %q", got)
	}
	r.State = note.Done
	got, _ := r.Bytes()
	if string(got) != "---\r\nstate: DONE\r\n---\r\nbody\r\n" {
		t.Errorf("%q", got)
	}
}

func TestPromptBlock(t *testing.T) {
	t.Parallel()
	r, err := Parse("r-7", []byte("---\nstate: TODO\n---\nfree notes\n"))
	if err != nil {
		t.Fatal(err)
	}
	if p, err := r.Prompt(); p != nil || err != nil {
		t.Fatalf("%v %v", p, err)
	}
	if err := r.SetPrompt("o/r", "do the thing"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(r.Body, "free notes\n\n> [!prompt]- Prompt sent to o/r\n> ```qm-prompt id=r-7 to=o/r\n> do the thing\n> ```\n") {
		t.Errorf("body:\n%s", r.Body)
	}
	if err := r.SetPrompt("o/other", "again"); err != nil {
		t.Fatal(err)
	}
	p, err := r.Prompt()
	if err != nil || p.To != "o/other" || p.Body != "again\n" || !strings.HasPrefix(r.Body, "free notes\n\n") || strings.Count(r.Body, "qm-prompt") != 1 {
		t.Errorf("%+v %v\n%s", p, err, r.Body)
	}
	r.Body += "\ntrailing notes\n"
	if ok, err := r.DropPrompt(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if r.Body != "free notes\n\ntrailing notes\n" {
		t.Errorf("after drop: %q", r.Body)
	}
	if ok, _ := r.DropPrompt(); ok {
		t.Error("dropped twice")
	}
}

// Every kind round-trips; a record read without one has none, and keeps the file as it was.
func TestKindRoundTrips(t *testing.T) {
	t.Parallel()
	for _, k := range vocab.Kinds() {
		src := "---\nstate: TODO\nkind: " + string(k) + "\n---\n"
		r, err := Parse("x", []byte(src))
		if err != nil || r.Kind != k {
			t.Fatalf("%s: %+v, %v", k, r, err)
		}
		if got, _ := r.Bytes(); string(got) != src {
			t.Errorf("%s: round trip:\n%s", k, got)
		}
	}
	r, err := Parse("x", []byte("---\nstate: TODO\n---\n"))
	if err != nil || r.Kind != "" {
		t.Fatalf("%+v, %v", r, err)
	}
	r.Kind = KindAction
	if got, _ := r.Bytes(); string(got) != "---\nstate: TODO\nkind: action\n---\n" {
		t.Errorf("set kind:\n%s", got)
	}
	r.Kind = "bogus"
	if _, err := r.Bytes(); err == nil {
		t.Error("an unknown kind was written")
	}
}

// TestCheckbox: a manual action writes its done key even when unticked, and reads back as one.
func TestCheckbox(t *testing.T) {
	t.Parallel()
	r := &Record{ID: "call-bank", State: note.Todo, Kind: KindAction, Title: "Call", Checkbox: true}
	b, err := r.Bytes()
	if err != nil || !strings.Contains(string(b), "done: false\n") {
		t.Fatalf("%v\n%s", err, b)
	}
	back, err := Parse("call-bank", b)
	if err != nil || !back.Checkbox || back.Done {
		t.Fatalf("%v %+v", err, back)
	}
	plain, err := Parse("x", []byte("---\nstate: TODO\n---\n"))
	if err != nil || plain.Checkbox {
		t.Fatalf("%v %+v", err, plain)
	}
	if out, err := plain.Bytes(); err != nil || strings.Contains(string(out), "done") {
		t.Fatalf("%v %s", err, out)
	}
}

// TestSetProperty writes a key outside the schema after the known ones, keeps it on a re-read
// and refuses a known key.
func TestSetProperty(t *testing.T) {
	t.Parallel()
	r := &Record{ID: "web-14", State: note.Todo, Kind: KindDecision, Title: "which store?"}
	if err := r.SetProperty("was", "session-store"); err != nil {
		t.Fatal(err)
	}
	if err := r.SetProperty(KeyState, "DONE"); err == nil {
		t.Error("a known key was accepted")
	}
	b, err := r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if want := "---\nstate: TODO\nkind: decision\ntitle: which store?\nwas: session-store\n---\n"; string(b) != want {
		t.Errorf("got %q, want %q", b, want)
	}
	back, err := Parse("web-14", b)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := back.Bytes(); string(again) != string(b) {
		t.Errorf("the property did not round-trip: %q", again)
	}
}

func TestSlug(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"bosun-x--2": "bosun-x-2", " Hello, World! ": "hello-world", "***": "", "a" + strings.Repeat("b-", 80): strings.TrimRight(("a" + strings.Repeat("b-", 80))[:100], "-")} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestBytesTwice: a second call writes what the first did, not the frontmatter as read.
func TestBytesTwice(t *testing.T) {
	t.Parallel()
	r, err := Parse("a", []byte("---\nstate: TODO\nkind: send\n---\nbody\n"))
	if err != nil {
		t.Fatal(err)
	}
	r.Summary = "changed"
	first, err := r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.Bytes()
	if err != nil || string(first) != string(second) || !strings.Contains(string(second), "summary: changed") {
		t.Errorf("first %q, second %q, err %v", first, second, err)
	}
}

// TestForcedKey: forced round-trips as a list, is refused by SetProperty, stays across Claim,
// and clears when the record closes (DONE or DROPPED).
func TestForcedKey(t *testing.T) {
	t.Parallel()
	r := &Record{ID: "r-7", State: note.InReview, Kind: KindIssue, AgentRun: AgentRun{Forced: []string{"deny", "size"}}}
	if err := r.SetProperty(KeyForced, "deny"); err == nil {
		t.Error("SetProperty accepted known key forced")
	}
	b, err := r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "forced:\n  - deny\n  - size\n") {
		t.Fatalf("bytes:\n%s", b)
	}
	back, err := Parse("r-7", b)
	if err != nil || len(back.Forced) != 2 || back.Forced[0] != "deny" || back.Forced[1] != "size" {
		t.Fatalf("parsed %+v, %v", back, err)
	}
	if err := back.Claim("unblock", "2026-12-24"); err != nil {
		t.Fatal(err)
	}
	if len(back.Forced) != 2 {
		t.Errorf("Claim cleared forced: %v", back.Forced)
	}
	for _, to := range []note.State{note.Done, note.Dropped} {
		c := back.Clone()
		if err := c.Move(to, "closed", "2026-12-24"); err != nil {
			t.Fatalf("Move(%s): %v", to, err)
		}
		if len(c.Forced) != 0 {
			t.Errorf("Move(%s) kept forced: %v", to, c.Forced)
		}
		out, err := c.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out), "forced:") {
			t.Errorf("Move(%s) left forced key in bytes:\n%s", to, out)
		}
	}
}
