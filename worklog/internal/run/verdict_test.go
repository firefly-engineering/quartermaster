package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

const c1 = "0123456789abcdef0123456789abcdef01234567"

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
	link := filepath.Join(dir, publish.VerdictFile)
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	if v, fault := readVerdict(dir); v != nil || !strings.Contains(fault, "symlink") {
		t.Errorf("symlink: %+v, %q", v, fault)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(link, []byte(strings.Repeat("x", publish.MaxVerdictSize*2)), 0o644); err != nil {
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
