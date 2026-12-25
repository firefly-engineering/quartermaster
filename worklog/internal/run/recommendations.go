package run

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// readRecommendations reads and checks the recommendations in dir, a reviewer's directory
// (sandbox.ReviewDir): nil and "" when there are none yet, else them or why their file failed a
// check. The file is a regular one, opened without following a symlink, and read to at most
// publish.MaxRecommendationsSize+1 bytes.
func readRecommendations(dir string) (*publish.Recommendations, string) {
	f, err := os.OpenFile(filepath.Join(dir, publish.RecommendationsFile), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, ""
	case errors.Is(err, syscall.ELOOP):
		return nil, "are in a symlink"
	case err != nil:
		return nil, "could not be opened: " + err.Error()
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, "are not in a regular file"
	}
	data, err := io.ReadAll(io.LimitReader(f, publish.MaxRecommendationsSize+1))
	if err != nil {
		return nil, "could not be read: " + err.Error()
	}
	r, err := publish.ParseRecommendations(data)
	if err != nil {
		return nil, err.Error()
	}
	return &r, ""
}
