package refresh

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
)

// A project with publish.review asks a reviewer agent whether a sandboxed run's changes should be
// pushed (spec §9.2). The reviewer runs sandboxed too, and writes its verdict in a file of its
// own directory, which refresh reads as hostile input, as it reads a worker's report: decoded
// strictly under a size cap, its verdict from a fixed set, its reason cut down to plain text with
// no link, and each commit a full commit id.

// MaxVerdictSize is the most bytes a verdict file may hold.
const MaxVerdictSize = 16 << 10

// ParseVerdict decodes and checks data, a verdict file's content. The reason is sanitised; an
// error says which check failed, phrased to follow "the reviewer's verdict", without echoing the
// content.
func ParseVerdict(data []byte) (publish.Verdict, error) {
	if len(data) > MaxVerdictSize {
		return publish.Verdict{}, fmt.Errorf("is over %d bytes", MaxVerdictSize)
	}
	var v struct {
		Verdict string   `json:"verdict"`
		Reason  string   `json:"reason"`
		Commits []string `json:"commits"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return publish.Verdict{}, fmt.Errorf("does not decode: %s", decodeReason(err))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return publish.Verdict{}, errors.New("has more after its one object")
	}
	switch v.Verdict {
	case publish.Approve, publish.Refuse:
	default:
		return publish.Verdict{}, fmt.Errorf("says %q: want %s or %s", clip(v.Verdict, 20), publish.Approve, publish.Refuse)
	}
	out := publish.Verdict{Verdict: v.Verdict, Reason: PlainText(v.Reason)}
	if out.Verdict == publish.Refuse && out.Reason == "" {
		return publish.Verdict{}, errors.New("refuses with no reason")
	}
	if len(v.Commits) == 0 || len(v.Commits) > MaxChanges {
		return publish.Verdict{}, fmt.Errorf("names %d commits: 1 to %d", len(v.Commits), MaxChanges)
	}
	for i, c := range v.Commits {
		if !commitID(c) {
			return publish.Verdict{}, fmt.Errorf("commit %d is not a full commit id", i+1)
		}
	}
	out.Commits = v.Commits
	return out, nil
}

// commitID reports whether s is a full commit id: 40 or 64 lowercase hex digits.
func commitID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

// readVerdict reads and checks the verdict in dir, a reviewer's directory (sandbox.ReviewDir): nil
// and "" when there is none yet, else the verdict or why its file failed a check. The file is a
// regular one, opened without following a symlink, and read to at most MaxVerdictSize+1 bytes.
func readVerdict(dir string) (*publish.Verdict, string) {
	f, err := os.OpenFile(filepath.Join(dir, sandbox.VerdictFile), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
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
	data, err := io.ReadAll(io.LimitReader(f, MaxVerdictSize+1))
	if err != nil {
		return nil, "could not be read: " + err.Error()
	}
	v, err := ParseVerdict(data)
	if err != nil {
		return nil, err.Error()
	}
	return &v, ""
}
