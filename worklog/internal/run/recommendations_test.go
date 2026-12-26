package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// The recommendations file is read with no symlink followed, under a cap; none is none.
func TestReadRecommendations(t *testing.T) {
	t.Parallel()
	const good = `{"items":[],"commits":["0123456789abcdef0123456789abcdef01234567"]}`
	dir := t.TempDir()
	if r, fault := readRecommendations(dir); r != nil || fault != "" {
		t.Errorf("no file: %+v, %q", r, fault)
	}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte(good), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, publish.RecommendationsFile)
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	if r, fault := readRecommendations(dir); r != nil || !strings.Contains(fault, "symlink") {
		t.Errorf("symlink: %+v, %q", r, fault)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(link, []byte(strings.Repeat("x", publish.MaxRecommendationsSize*2)), 0o644); err != nil {
		t.Fatal(err)
	}
	if r, fault := readRecommendations(dir); r != nil || !strings.Contains(fault, "bytes") {
		t.Errorf("oversized: %+v, %q", r, fault)
	}
	if err := os.WriteFile(link, []byte(good), 0o644); err != nil {
		t.Fatal(err)
	}
	if r, fault := readRecommendations(dir); r == nil || fault != "" {
		t.Errorf("good: %+v, %q", r, fault)
	}
}
