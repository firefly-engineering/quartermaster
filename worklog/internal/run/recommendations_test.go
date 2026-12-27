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
	file := filepath.Join(t.TempDir(), publish.RecommendationsFile)
	if r, fault := readRecommendations(file); r != nil || fault != "" {
		t.Errorf("no file: %+v, %q", r, fault)
	}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte(good), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, file); err != nil {
		t.Fatal(err)
	}
	if r, fault := readRecommendations(file); r != nil || !strings.Contains(fault, "symlink") {
		t.Errorf("symlink: %+v, %q", r, fault)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(strings.Repeat("x", publish.MaxRecommendationsSize*2)), 0o644); err != nil {
		t.Fatal(err)
	}
	if r, fault := readRecommendations(file); r != nil || !strings.Contains(fault, "bytes") {
		t.Errorf("oversized: %+v, %q", r, fault)
	}
	if err := os.WriteFile(file, []byte(good), 0o644); err != nil {
		t.Fatal(err)
	}
	if r, fault := readRecommendations(file); r == nil || fault != "" {
		t.Errorf("good: %+v, %q", r, fault)
	}
}
