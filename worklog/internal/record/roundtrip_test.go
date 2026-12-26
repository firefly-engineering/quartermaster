package record

import (
	"embed"
	"io/fs"
	"slices"
	"strings"
	"testing"
)

// records holds a record of each shape as the worklog has written it. They are embedded, as a test
// that opens a file by a relative path is cached by checkout alone (AGENTS.md).
//
//go:embed testdata/records/*.md
var records embed.FS

// migrated is what the fixtures of a version before are rewritten as, where not as they were: the
// one key the worklog replaces.
var migrated = map[string]string{
	"old-publish-key": `---
state: WAITING
summary: "publish refused: deny: x"
kind: issue
phase: refused
gate: deny
---
`,
}

// notCanonical are the fixtures a new record would not be written as: with keys of the developer's,
// or of a version before.
var notCanonical = []string{"developers-own", "old-publish-key", "old-summary-phase"}

// A record on disk is rewritten byte for byte, but for a key replaced (migrated), and its fields alone, with nothing of the file they
// were read from, write the same keys in the same order.
func TestRecordsRoundTrip(t *testing.T) {
	t.Parallel()
	names, err := fs.Glob(records, "testdata/records/*.md")
	if err != nil || len(names) == 0 {
		t.Fatal(names, err)
	}
	for _, name := range names {
		src, err := records.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		id := strings.TrimSuffix(name[strings.LastIndex(name, "/")+1:], ".md")
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			r, err := Parse(id, src)
			if err != nil {
				t.Fatal(err)
			}
			fresh := r.Clone()
			fresh.doc, fresh.raw = nil, nil
			want := string(src)
			if m, ok := migrated[id]; ok {
				want = m
			}
			if b, err := r.Bytes(); err != nil || string(b) != want {
				t.Errorf("rewritten, %v:\n%s", err, b)
			}
			if slices.Contains(notCanonical, id) {
				return
			}
			if b, err := fresh.Bytes(); err != nil || string(b) != string(src) {
				t.Errorf("written anew, %v:\n%s", err, b)
			}
		})
	}
}
