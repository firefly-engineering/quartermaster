package run

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
)

// The recommendations file is read with no symlink followed, under a cap; none is none.
func TestReadRecommendations(t *testing.T) {
	t.Parallel()
	const good = `{"items":[],"commits":["0123456789abcdef0123456789abcdef01234567"]}`
	state := t.TempDir()
	run := playpen(Deps{}, state).Collect(environment.Checkout{Repo: "o/r", Name: "issue-1"})
	file := filepath.Join(sandbox.ReviewDir(state, "o/r", "issue-1"), publish.RecommendationsFile)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if r, fault, err := readRecommendations(t.Context(), run); err != nil || r != nil || fault != "" {
		t.Errorf("no file: %+v, %q", r, fault)
	}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte(good), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, file); err != nil {
		t.Fatal(err)
	}
	if r, fault, err := readRecommendations(t.Context(), run); err != nil || r != nil || !strings.Contains(fault, "symlink") {
		t.Errorf("symlink: %+v, %q", r, fault)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(strings.Repeat("x", publish.MaxRecommendationsSize*2)), 0o644); err != nil {
		t.Fatal(err)
	}
	if r, fault, err := readRecommendations(t.Context(), run); err != nil || r != nil || !strings.Contains(fault, "bytes") {
		t.Errorf("oversized: %+v, %q", r, fault)
	}
	if err := os.WriteFile(file, []byte(good), 0o644); err != nil {
		t.Fatal(err)
	}
	if r, fault, err := readRecommendations(t.Context(), run); err != nil || r == nil || fault != "" {
		t.Errorf("good: %+v, %q", r, fault)
	}

	nowhere := playpen(Deps{}, "").Collect(environment.Checkout{Repo: "o/r", Name: "issue-1"})
	if _, _, err := readRecommendations(t.Context(), nowhere); err == nil {
		t.Error("read with nowhere for a reviewer")
	}
}

// An environment that cannot hand the file over is an error, to try again, and no fault of the file's.
func TestReadRecommendationsOfNoEnvironment(t *testing.T) {
	t.Parallel()
	run := environment.Set{}.Collect(environment.Placed{Checkout: environment.Checkout{Repo: "o/r", Name: "issue-1"}})
	if r, fault, err := readRecommendations(t.Context(), run); !errors.Is(err, environment.ErrNone) || r != nil || fault != "" {
		t.Errorf("%+v, %q, %v", r, fault, err)
	}
}
