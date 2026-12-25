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

// readVerdict reads and checks the verdict in dir, a reviewer's directory (sandbox.ReviewDir): nil
// and "" when there is none yet, else the verdict or why its file failed a check. The file is a
// regular one, opened without following a symlink, and read to at most publish.MaxVerdictSize+1
// bytes.
func readVerdict(dir string) (*publish.Verdict, string) {
	f, err := os.OpenFile(filepath.Join(dir, publish.VerdictFile), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, ""
	case errors.Is(err, syscall.ELOOP):
		return nil, "is a symlink"
	case err != nil:
		return nil, "could not be opened: " + err.Error()
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, "is not a regular file"
	}
	data, err := io.ReadAll(io.LimitReader(f, publish.MaxVerdictSize+1))
	if err != nil {
		return nil, "could not be read: " + err.Error()
	}
	v, err := publish.ParseVerdict(data)
	if err != nil {
		return nil, err.Error()
	}
	return &v, ""
}
