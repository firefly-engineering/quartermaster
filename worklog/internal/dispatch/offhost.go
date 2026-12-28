package dispatch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/checkout"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// A run whose environment keeps its checkout itself (environment.Allows.OffHost) has one on the host all
// the same: the clone that its own was made from, which marks the run, is where its tab starts, and is
// brought to its commits for a reviewer. No agent writes in it, so git may run there.

// untouched refuses ws, when it is there, for a run of rec to be claimed in such an environment as claim,
// unless rec's run is there already: an agent may have written in it, and nothing in it says so.
func (d Dispatcher) untouched(rec *record.Record, ws, claim string) error {
	if _, err := os.Lstat(ws); err != nil || workedIn(rec, ws, claim) && checkout.IsClone(ws) {
		return nil
	}
	if _, err := os.Lstat(makingFile(ws)); err == nil {
		return nil // making removes it, or finds it in use
	}
	return fmt.Errorf("%s is there and was not made for environment %q, which cannot go on with it: remove it to start over, once nothing in it is needed", ws, claim)
}

// workedIn reports whether rec's run works in ws, claimed as claim.
func workedIn(rec *record.Record, ws, claim string) bool {
	return rec.WS == ws && rec.EnvironmentOf(ws) == claim
}

// makingFile is there from before a dispatch makes ws, for such an environment, until a record is claimed
// for it, and is locked by that dispatch. So a checkout found with it unlocked is what a killed dispatch
// left: no agent was given work in it, or in its guest.
func makingFile(ws string) string {
	return filepath.Join(filepath.Dir(ws), "."+filepath.Base(ws)+".making")
}

// making readies ws to be made for such an environment, and removes what a killed dispatch left there. The
// caller calls done once ws is claimed, or given up on: one that is still there then is the next dispatch's
// to remove, as a killed one's is.
func making(ctx context.Context, ws string) (done func(claimed bool), err error) {
	file := makingFile(ws)
	_, statErr := os.Lstat(file)
	left := statErr == nil
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	release, err := filelock.Lock(bounded, file)
	if err != nil {
		if ctx.Err() == nil && bounded.Err() != nil {
			err = errors.New("another dispatch is making it")
		}
		return nil, fmt.Errorf("%s: %w", ws, err)
	}
	// The one who had it may have claimed ws, and removed the file, while this one waited.
	if _, err := os.Lstat(file); err != nil {
		release()
		return nil, fmt.Errorf("%s: another dispatch made it meanwhile", ws)
	}
	if _, err := os.Lstat(ws); err == nil {
		if !left {
			release()
			return nil, errors.Join(fmt.Errorf("%s: another dispatch made it meanwhile", ws), os.Remove(file))
		}
		if err := os.RemoveAll(ws); err != nil {
			release()
			return nil, err
		}
	}
	return func(claimed bool) {
		if _, err := os.Lstat(ws); claimed || errors.Is(err, os.ErrNotExist) {
			_ = os.Remove(file)
		}
		release()
	}, nil
}

// filesOffHost adds to l.files what is otherwise done in the checkout on the host: the report of the run
// before goes, but one its publisher sends back (asideReport), and a bundle of origin's branches comes in.
func (d Dispatcher) filesOffHost(ctx context.Context, l *launch, project string, bundled, byPublisher bool) error {
	files := map[string][]byte{}
	maps.Copy(files, l.files)
	if !byPublisher {
		files[publish.ReportFile] = nil
	}
	if bundled {
		data, err := d.originBundleData(ctx, project)
		if err != nil {
			return err
		}
		files[OriginBundle] = data
	}
	l.files = files
	return nil
}

// bringBack fetches the branches of run, whose environment keeps its checkout itself, into the one on the
// host, for a run that goes on there in another environment. What was not committed on one stays behind,
// which there reports.
func (d Dispatcher) bringBack(ctx context.Context, run environment.Placed) (there bool, err error) {
	work := d.Environment.Collect(run)
	if store, err := work.Store(ctx); err != nil || store == environment.Gone {
		return false, err
	}
	restore, err := plainFiles(run.Path)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, restore()) }()
	git := func(args ...string) error {
		_, err := d.run(ctx, "git", d.Host.Git, "", append([]string{"-C", run.Path}, args...)...)
		return err
	}
	branch, err := d.run(ctx, "git", d.Host.Git, "", "-C", run.Path, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		branch = run.Name // a reviewer's checkout left it (takeCommit)
	}
	// git fetches into no branch that is checked out.
	if err := git("checkout", "--quiet", "--detach"); err != nil {
		return true, err
	}
	if err := work.Fetch(ctx, filepath.Join(run.Path, ".git"), "+refs/heads/*:refs/heads/*"); err != nil {
		return true, err
	}
	if IsJJ(run.Path) {
		return true, nil // its bookmarks are the branches
	}
	return true, git("checkout", "--quiet", strings.TrimSpace(branch), "--")
}

// plainFiles has git write the files of a commit in the checkout ws, on the host, as they are in the
// commit, until restore: a worker's .gitattributes picks no filter that the developer's git has, as
// git-lfs, which would ask a server the worker names, and leaves nothing out of an archive.
func plainFiles(ws string) (restore func() error, err error) {
	file := filepath.Join(ws, ".git", "info", "attributes") // which beats every other
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(file, []byte("* -filter -ident -export-ignore -export-subst\n"), 0o644); err != nil {
		return nil, err
	}
	return func() error { return os.Remove(file) }, nil
}
