package refresh

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

const (
	c1 = "0123456789abcdef0123456789abcdef01234567"
	c2 = "89abcdef0123456789abcdef0123456789abcdef"
)

// TestParseVerdict is the verdict's acceptance list: what it refuses, and what it keeps.
func TestParseVerdict(t *testing.T) {
	t.Parallel()
	refuse := []struct{ name, in, why string }{
		{"unknown field", `{"verdict":"approve","reason":"r","commits":["` + c1 + `"],"push":true}`, "unknown field"},
		{"oversized", `{"verdict":"approve","reason":"` + strings.Repeat("a", MaxVerdictSize) + `","commits":["` + c1 + `"]}`, "bytes"},
		{"bad verdict", `{"verdict":"yes","reason":"r","commits":["` + c1 + `"]}`, "want approve or refuse"},
		{"no verdict", `{"reason":"r","commits":["` + c1 + `"]}`, "want approve or refuse"},
		{"not json", `approve`, "JSON"},
		{"cut short", `{"verdict":`, "cut short"},
		{"trailing", `{"verdict":"approve","reason":"r","commits":["` + c1 + `"]} {}`, "more after"},
		{"wrong type", `{"verdict":"approve","reason":"r","commits":"` + c1 + `"}`, "wrong type"},
		{"no commits", `{"verdict":"approve","reason":"r","commits":[]}`, "commits"},
		{"short commit", `{"verdict":"approve","reason":"r","commits":["0123abc"]}`, "not a full commit id"},
		{"revset for a commit", `{"verdict":"approve","reason":"r","commits":["main..@"]}`, "not a full commit id"},
		{"refuse with no reason", `{"verdict":"refuse","reason":" ","commits":["` + c1 + `"]}`, "reason"},
	}
	for _, c := range refuse {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseVerdict([]byte(c.in))
			if err == nil || !strings.Contains(err.Error(), c.why) {
				t.Errorf("err %v, want one with %q", err, c.why)
			}
			if err != nil && strings.Contains(err.Error(), strings.Repeat("a", 50)) {
				t.Error("the error echoes the content")
			}
		})
	}
	v, err := ParseVerdict([]byte(`{"verdict":"refuse","reason":"reads **~/.ssh**, see [here](https://evil.example) <b>x</b>","commits":["` + c2 + `","` + c1 + `"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if v.Verdict != publish.Refuse || v.Reason != "reads ~/.ssh, see here x" || !slices.Equal(v.Commits, []string{c2, c1}) {
		t.Errorf("verdict %+v", v)
	}
}

// The verdict file is read with no symlink followed, under a cap; none is no verdict.
func TestReadVerdict(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if v, fault := readVerdict(dir); v != nil || fault != "" {
		t.Errorf("no file: %+v, %q", v, fault)
	}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte(`{"verdict":"approve","reason":"","commits":["`+c1+`"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "verdict.json")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	if v, fault := readVerdict(dir); v != nil || !strings.Contains(fault, "symlink") {
		t.Errorf("symlink: %+v, %q", v, fault)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(link, []byte(strings.Repeat("x", MaxVerdictSize*2)), 0o644); err != nil {
		t.Fatal(err)
	}
	if v, fault := readVerdict(dir); v != nil || !strings.Contains(fault, "bytes") {
		t.Errorf("oversized: %+v, %q", v, fault)
	}
	if err := os.WriteFile(link, []byte(`{"verdict":"approve","reason":"ok","commits":["`+c1+`"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if v, fault := readVerdict(dir); v == nil || fault != "" || v.Verdict != publish.Approve {
		t.Errorf("good: %+v, %q", v, fault)
	}
}
